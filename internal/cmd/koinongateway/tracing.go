// SPDX-License-Identifier: Apache-2.0

package koinongateway

// The gateway's own traces (issue #1838, ADR 0132 note of 2026-12-14): one span per model call and one per MCP
// tool call, exported over OTLP/HTTP to the operator's own receiver in the cluster, the one endpoint the operator
// names; never to a third party. Export is off by default: without
// --trace-endpoint the process makes no span and installs no tracer provider. With it, a parent-based ratio
// sampler keeps --trace-sample-rate of the calls. Every span goes through the credential scrub of the process.
//
// The gateway sets no global tracer provider and no propagator. It reads no trace context from an agent's request
// and writes none to a provider or an MCP server: passing traceparent through the gateway is a later decision.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/spf13/pflag"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/project"
	"github.com/stateracloud/koinon/internal/tracing/semconv"
)

// defaultTraceSampleRate is the share of calls whose span is kept when export is on.
const defaultTraceSampleRate = 0.1

// traceExportTimeout bounds one export, retries included. traceFlushLimit bounds the last flush at shutdown: it
// runs after the usage flush (usageFlushLimit), and both fit in the 30 seconds of the grace period after the drain.
const (
	traceExportTimeout = 5 * time.Second
	traceFlushLimit    = 5 * time.Second
)

// tracingConfig is the trace export of the process. An empty endpoint turns it off.
type tracingConfig struct {
	endpoint   string
	sampleRate float64
	// clusterDomain is the cluster's DNS domain: an endpoint host may end in it after .svc, and in nothing else.
	clusterDomain string
}

func (t *tracingConfig) flags(fs *pflag.FlagSet) {
	fs.StringVar(&t.endpoint, "trace-endpoint", "",
		"base URL of the operator's own OTLP/HTTP trace receiver in the cluster, never a third party: plain http and a Service name (for example http://otel-collector.observability.svc:4318); the gateway sends its spans to <url>/v1/traces and nowhere else. "+
			"Empty (the default): the gateway exports no trace")
	fs.Float64Var(&t.sampleRate, "trace-sample-rate", defaultTraceSampleRate,
		"the share of model calls and MCP tool calls whose span is exported, above 0 and at most 1; used only with --trace-endpoint")
	fs.StringVar(&t.clusterDomain, "trace-cluster-domain", catalog.DefaultClusterDomain,
		"the cluster's DNS domain (chart value clusterDomain): the host of --trace-endpoint is <service>.<namespace>.svc, or that name followed by this domain")
}

// validate checks the trace flags. The sample rate is checked also when export is off, so a wrong value is found
// before an operator turns export on.
func (t *tracingConfig) validate() error {
	if math.IsNaN(t.sampleRate) || t.sampleRate <= 0 || t.sampleRate > 1 {
		return fmt.Errorf("--trace-sample-rate must be above 0 and at most 1 (got %v)", t.sampleRate)
	}
	if t.endpoint == "" {
		return nil
	}
	u, err := url.Parse(t.endpoint)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("--trace-endpoint must be an http URL with a host, and no user, query or fragment: the in-cluster receiver takes plain http, and the gateway has no CA option for https")
	}
	if err := catalog.ValidateClusterDomain(t.clusterDomain); err != nil || t.clusterDomain == "" {
		return fmt.Errorf("--trace-cluster-domain must be a DNS domain such as cluster.local (got %q)", t.clusterDomain)
	}
	if !serviceHost(t.clusterDomain).MatchString(u.Hostname()) {
		return errors.New("--trace-endpoint must name a Service in the cluster (<service>.<namespace>.svc, or <service>.<namespace>.svc.<cluster-domain>): the gateway sends its traces only to the platform's own receiver")
	}
	return nil
}

// serviceHost matches the DNS name of a Service in the cluster: <service>.<namespace>.svc, with or without the
// cluster domain, and nothing else after .svc. The chart also binds the namespace to its values
// (gateway.tracing.receiver).
func serviceHost(clusterDomain string) *regexp.Regexp {
	return regexp.MustCompile(`^` + dnsLabel + `\.` + dnsLabel + `\.svc(\.` + regexp.QuoteMeta(clusterDomain) + `)?$`)
}

const dnsLabel = `[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?`

// gatewayTracing is the trace export of a running gateway.
type gatewayTracing struct {
	// tp is nil when export is off.
	tp *sdktrace.TracerProvider
	// tracer starts every span of the process, through the credential scrub. Nil when export is off: the model and
	// MCP paths then make no span.
	tracer trace.Tracer
}

// newGatewayTracing builds the trace export of cfg. exp replaces the OTLP exporter (tests); nil uses OTLP/HTTP to
// cfg.endpoint. With export off it builds nothing, and exp is not used.
func newGatewayTracing(cfg tracingConfig, scrub *mcpgateway.CredentialScrub, exp sdktrace.SpanExporter) (*gatewayTracing, error) {
	if cfg.endpoint == "" {
		return &gatewayTracing{}, nil
	}
	if exp == nil {
		var err error
		exp, err = otlptracehttp.New(context.Background(),
			// The endpoint, its scheme and its path come from the flag only, never from an OTEL_ variable.
			otlptracehttp.WithEndpointURL(joinTracesPath(cfg.endpoint)),
			// The connection goes to that endpoint only: no proxy, no redirect.
			otlptracehttp.WithHTTPClient(traceHTTPClient()),
			otlptracehttp.WithTimeout(traceExportTimeout),
			otlptracehttp.WithCompression(otlptracehttp.GzipCompression),
			otlptracehttp.WithRetry(otlptracehttp.RetryConfig{
				Enabled: true, InitialInterval: 500 * time.Millisecond, MaxInterval: 2 * time.Second, MaxElapsedTime: traceExportTimeout,
			}),
		)
		if err != nil {
			return nil, fmt.Errorf("the OTLP trace exporter: %w", err)
		}
	}
	// The resource names the service and its version only: no host, no pod and no OTEL_RESOURCE_ATTRIBUTES.
	res := resource.NewWithAttributes(semconv.SchemaURL,
		attribute.String("service.name", semconv.GatewayServiceName),
		attribute.String("service.version", project.Version))
	tp := sdktrace.NewTracerProvider(
		// The batcher drops spans when its queue is full: export never holds a call.
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.sampleRate))),
	)
	return &gatewayTracing{
		tp:     tp,
		tracer: scrub.Tracer(tp.Tracer(semconv.GatewayServiceName, trace.WithSchemaURL(semconv.SchemaURL))),
	}, nil
}

// shutdown exports the spans still queued, within traceFlushLimit, and stops the export.
func (t *gatewayTracing) shutdown(ctx context.Context) error {
	if t.tp == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), traceFlushLimit)
	defer cancel()
	return t.tp.Shutdown(ctx)
}

// joinTracesPath appends the OTLP trace path to the base URL of the receiver.
func joinTracesPath(base string) string {
	u, _ := url.Parse(base) // validate parsed it
	return u.JoinPath("v1", "traces").String()
}

// traceHTTPClient is the HTTP client of the OTLP exporter. It dials the endpoint of the flag directly: it uses no
// proxy from the environment and follows no redirect, so the spans go to the receiver that the flag names and to no
// other host (as the run trace export does, internal/tracing/export).
func traceHTTPClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return &http.Client{
		Transport:     t,
		Timeout:       traceExportTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

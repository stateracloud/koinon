// SPDX-License-Identifier: Apache-2.0

package koinongateway

// The opt-in trace export of koinon-gateway (issue #1838, ADR 0132 amendment of 2026-12-14). It is off by
// default. An operator turns it on with --trace-endpoint, the OTLP/HTTP receiver of the platform's own collector:
// only that flag names the endpoint, never a setting of an org. The gateway samples each call at
// --trace-sample-ratio and reads no trace context from a caller, so each call is the root of its own trace.
// Export never blocks a call: the batch processor drops a span when its queue is full.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/stateracloud/koinon/internal/project"
	"github.com/stateracloud/koinon/internal/tracing/semconv"
)

const (
	// defaultTraceSampleRatio is the share of calls traced when the export is on.
	defaultTraceSampleRatio = 0.1
	// traceServiceName is the service.name of the gateway's spans.
	traceServiceName = "koinon-gateway"
	// traceQueueSize bounds the spans that wait for export; a full queue drops.
	traceQueueSize = 2048
	// traceExportTimeout bounds one export.
	traceExportTimeout = 10 * time.Second
)

// validateTraces checks the trace flags: an http(s) URL with a host, no user and no query, and a ratio in (0, 1].
func (c *config) validateTraces() error {
	if c.traceEndpoint == "" {
		return nil
	}
	u, err := url.Parse(c.traceEndpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("--trace-endpoint must be an http(s) URL with a host, no user and no query: the base URL of the platform's OTLP/HTTP receiver")
	}
	if !(c.traceSampleRatio > 0 && c.traceSampleRatio <= 1) {
		return fmt.Errorf("--trace-sample-ratio must be above 0 and at most 1 (got %v)", c.traceSampleRatio)
	}
	return nil
}

// newTracer returns the gateway's tracer and the shutdown that exports the spans still queued. With the export
// off it returns a nil tracer, so the paths make no span at all.
func newTracer(ctx context.Context, c config) (trace.Tracer, func(context.Context) error, error) {
	exp := c.traceExporter
	if exp == nil && c.traceEndpoint == "" {
		return nil, func(context.Context) error { return nil }, nil
	}
	if exp == nil {
		var err error
		// The exporter appends /v1/traces to the base URL. It sends no header of its own: the platform's
		// collector is reached on the cluster network, and the gateway holds no credential for it. The empty
		// header set replaces the headers of the OTEL_EXPORTER_OTLP_*HEADERS variables.
		exp, err = otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(joinTracesPath(c.traceEndpoint)),
			otlptracehttp.WithHeaders(map[string]string{}), otlptracehttp.WithTimeout(traceExportTimeout))
		if err != nil {
			return nil, nil, fmt.Errorf("trace exporter: %w", err)
		}
	}
	res := resource.NewWithAttributes(semconv.SchemaURL,
		attribute.String("service.name", traceServiceName),
		attribute.String("service.version", project.Version))
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp, sdktrace.WithMaxQueueSize(traceQueueSize), sdktrace.WithExportTimeout(traceExportTimeout)),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(c.traceSampleRatio))))
	return tp.Tracer(semconv.ScopeName, trace.WithSchemaURL(semconv.SchemaURL)), tp.Shutdown, nil
}

// joinTracesPath is the URL of the traces path under the receiver's base URL.
func joinTracesPath(base string) string {
	u, _ := url.Parse(base) // validateTraces parsed it
	return u.JoinPath("v1", "traces").String()
}

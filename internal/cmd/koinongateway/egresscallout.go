// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/stateracloud/koinon/internal/gateway/egresscallout"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/metrics"
	"github.com/stateracloud/koinon/internal/safego"
)

// The egress callout mode (ADR 0139 decision 5, slice 1): koinon-gateway answers Agent Substrate about each request
// of an actor. It runs in a Deployment of its own (the chart's gateway.egressCallout), with no State stream, no
// database and no route to the internet: its decision needs only its flags.

// calloutConfig is the configuration of the egress callout mode.
type calloutConfig struct {
	listenAddr, healthAddr, metricsAddr string
	// listeners are the Koinon gateway listeners (host:port) that the callout permits.
	listeners []string
	// credentialBundle, clientCA and clientIDs are the TLS files and the SPIFFE IDs of atenet-egress.
	credentialBundle, clientCA string
	clientIDs                  []string
	// drainDelay is how long a copy that got SIGTERM still answers while it reports not ready, so atenet-egress
	// moves its new requests to another copy first. drainTimeout bounds the end of the streams after it.
	drainDelay, drainTimeout time.Duration
	// decisionLimit is how long one decision may take before the copy reports NOT_SERVING and not ready.
	decisionLimit time.Duration
}

func (c *calloutConfig) flags(fs *pflag.FlagSet) {
	fs.StringVar(&c.listenAddr, "listen-addr", ":9443", "address of the ext_proc listener (gRPC over mTLS) that atenet-egress calls")
	fs.StringVar(&c.healthAddr, "health-addr", ":15021", "address of the health listener (/healthz, /readyz); empty disables it")
	fs.StringVar(&c.metricsAddr, "metrics-addr", ":15020", "address of the Prometheus listener (/metrics); empty disables it")
	fs.StringSliceVar(&c.listeners, "gateway-listener", nil,
		"a Koinon gateway listener that actors call, as host:port (repeatable; the model, MCP and egress listeners). The callout permits a request to one of them and refuses all else")
	fs.StringVar(&c.credentialBundle, "credential-bundle", "", "PEM file with the private key and the chain of the serving certificate (a podCertificate of the servicedns signer)")
	fs.StringVar(&c.clientCA, "client-ca", "", "PEM file of the CA that verifies the client certificate of atenet-egress (the ClusterTrustBundle of the podidentity signer)")
	fs.StringSliceVar(&c.clientIDs, "client-id", nil, "SPIFFE ID of atenet-egress (repeatable); a client with any other identity is refused at the handshake")
	fs.DurationVar(&c.drainDelay, "drain-delay", 15*time.Second,
		"on SIGTERM the callout reports not ready and NOT_SERVING but answers for this long, so atenet-egress sends new requests to another copy")
	fs.DurationVar(&c.decisionLimit, "decision-limit", egresscallout.DefaultDecisionLimit,
		"a decision that has not ended after this long makes the callout report NOT_SERVING and not ready until it ends, so atenet-egress sends new requests to another copy")
	fs.DurationVar(&c.drainTimeout, "drain-timeout", 5*time.Second, "after the drain delay, how long the streams in flight may take before the listener closes")
}

func (c *calloutConfig) validate() error {
	if len(c.listeners) == 0 {
		return errors.New("--gateway-listener is required: the callout permits only Koinon's gateway listeners")
	}
	if _, err := c.gatewayListeners(); err != nil {
		return err
	}
	if c.credentialBundle == "" || c.clientCA == "" {
		return errors.New("--credential-bundle and --client-ca are required: the callout serves mTLS only")
	}
	if len(c.clientIDs) == 0 {
		return errors.New("--client-id is required: the callout admits atenet-egress only")
	}
	for _, id := range c.clientIDs {
		if !strings.HasPrefix(id, "spiffe://") {
			return fmt.Errorf("--client-id %q must be a SPIFFE ID", id)
		}
	}
	if c.listenAddr == "" {
		return errors.New("--listen-addr must not be empty")
	}
	if c.drainDelay < 0 || c.drainTimeout <= 0 {
		return errors.New("--drain-delay must not be negative and --drain-timeout must be positive")
	}
	// Substrate waits 2 s for an answer: a limit at or over that never acts before Substrate refuses.
	if c.decisionLimit <= 0 || c.decisionLimit >= 2*time.Second {
		return errors.New("--decision-limit must be positive and less than 2s, the limit of Substrate")
	}
	return nil
}

// gatewayListeners parses --gateway-listener.
func (c *calloutConfig) gatewayListeners() ([]route.Listener, error) {
	out := make([]route.Listener, 0, len(c.listeners))
	for _, raw := range c.listeners {
		host, ps, err := net.SplitHostPort(raw)
		if err != nil {
			return nil, fmt.Errorf("--gateway-listener %q: want host:port", raw)
		}
		port, err := strconv.Atoi(ps)
		if err != nil {
			return nil, fmt.Errorf("--gateway-listener %q: want host:port", raw)
		}
		out = append(out, route.Listener{Host: host, Port: port})
	}
	if _, err := route.NewCallout(out); err != nil {
		return nil, fmt.Errorf("--gateway-listener: %w", err)
	}
	return out, nil
}

// newEgressCalloutCommand returns "koinon-gateway egress-callout".
func newEgressCalloutCommand() *cobra.Command {
	c := &calloutConfig{}
	cmd := &cobra.Command{
		Use:   "egress-callout",
		Short: "Answer Agent Substrate about each egress request of an actor (ADR 0139)",
		Long: "egress-callout serves the Envoy ext_proc API over mTLS to Substrate's egress gateway (atenet-egress). For each request of an actor, " +
			"Substrate asks before it connects; no answer, a late answer and an error are a refusal. This slice permits only Koinon's gateway listeners " +
			"(--gateway-listener) and passes such a request unchanged; it refuses every other request with a fixed reason. It takes the actor only from the " +
			"identity that Substrate verified, admits atenet-egress only (--client-id) and logs each decision with no header value.",
		Args:    cobra.NoArgs,
		PreRunE: func(*cobra.Command, []string) error { return c.validate() },
		RunE:    func(cmd *cobra.Command, _ []string) error { return runCallout(cmd.Context(), *c) },
	}
	c.flags(cmd.Flags())
	return cmd
}

// runCallout serves until ctx ends (SIGTERM), then drains.
func runCallout(ctx context.Context, c calloutConfig) error {
	log := slog.Default().With("component", "egress-callout")
	ls, err := c.gatewayListeners()
	if err != nil {
		return err
	}
	callout, err := route.NewCallout(ls)
	if err != nil {
		return err
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	srv, err := egresscallout.New(egresscallout.Config{Callout: callout, Log: log, Registerer: reg, DecisionLimit: c.decisionLimit})
	if err != nil {
		return err
	}
	tc, err := srv.ServerTLS(egresscallout.TLSFiles{CredentialBundle: c.credentialBundle, ClientCA: c.clientCA, ClientIDs: c.clientIDs})
	if err != nil {
		return err
	}
	// life outlives the signal: the listeners serve through the drain.
	life, end := context.WithCancel(context.WithoutCancel(ctx))
	defer end()
	if err := metrics.Serve(life, c.metricsAddr, reg, log); err != nil {
		return err
	}
	lis, err := (&net.ListenConfig{}).Listen(life, "tcp", c.listenAddr)
	if err != nil {
		return fmt.Errorf("ext_proc listener: %w", err)
	}
	l := srv.NewListener(tc)
	served := make(chan error, 1)
	safego.Go(life, log, "egress-callout-listener", func(context.Context) { served <- l.GRPC.Serve(lis) })
	// Ready while the health service reports SERVING: not while a decision is over its limit, and not while it drains.
	// Live until decisions stay over their limit for 30 s without a pause: then the kubelet restarts the copy.
	if err := serveHealth(life, ctx, c.healthAddr, nil, srv.Serving, srv.Live, log); err != nil {
		l.GRPC.Stop()
		return err
	}
	log.Info("egress callout serving", "addr", c.listenAddr, "listeners", len(ls))
	select {
	case err := <-served:
		return fmt.Errorf("ext_proc listener stopped: %w", err)
	case <-ctx.Done():
	}
	// Drain: report NOT_SERVING (the health check of atenet-egress) and not ready (the Service), answer for the
	// delay, then let the streams in flight end. The delay covers the time from NOT_SERVING to the next health check
	// of each atenet-egress copy (1 s), so no new request comes to this copy when it closes.
	l.Drain()
	log.Info("egress callout draining", "delay", c.drainDelay)
	select {
	case err := <-served:
		return fmt.Errorf("ext_proc listener stopped while draining: %w", err)
	case <-time.After(c.drainDelay):
	}
	done := make(chan struct{})
	go func() { l.GRPC.GracefulStop(); close(done) }()
	select {
	case <-done:
	case <-time.After(c.drainTimeout):
		l.GRPC.Stop()
	}
	log.Info("egress callout stopped")
	return nil
}

// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/gateway/route"
)

// ReasonReached: the probe got an HTTP answer from the host. Every status is an answer: the probe sends no
// credential, so 401, 403 and 404 are normal.
const ReasonReached route.Reason = "reached"

// ProbeTimeout bounds one probe: the dial (5 s in the binary), the TLS handshake and the wait for the status
// line.
const ProbeTimeout = 20 * time.Second

// probeUserAgent is the User-Agent of a probe. It is a fixed value: a probe sends no header of a guest.
const probeUserAgent = "koinon-gateway-probe"

// ProbeTarget is the host that a probe tests: an exact route host, a port (0 is 443) and the CA bundle of
// the code-host connection ("" for none).
type ProbeTarget struct {
	Host     string
	Port     int
	CABundle string
}

// ProbeResult is the result of a probe. Reason is a fixed reason: ReasonReached, one of the upstream
// reasons (UpstreamReason), ReasonCABundle, route.ReasonBadRequest, ReasonHeld or ReasonDraining.
type ProbeResult struct {
	Reason route.Reason
	// Status is the HTTP status of the answer when Reason is ReasonReached, else 0.
	Status int
	// Internal says that the dialer refused, or could not connect to, an address in a range that the URL
	// policy denies unless the platform allows it (catalog.DialError.Internal). A connect failure to such an
	// address can come from a NetworkPolicy of the gateway pod.
	Internal bool
}

// Probe tests the upstream leg of an exact route to t, as an agent's request uses it (issue #1787). It
// sends one GET / to https://<host>[:<port>]/ through the dialer of the exact routes (Options.Dial, so the
// URL policy and the allowed internal hosts apply), with the platform roots plus the CA bundle of t, from
// the network of the gateway pod.
//
// What it guarantees:
//
//   - It sends no credential, no actor token and no header of a guest. It follows no redirect.
//   - It reads the status line and the headers only, and closes the body unread. It never returns or
//     logs the body.
//   - Its transport is made for the one probe and keeps no connection, so a pooled connection never hides
//     the result.
//   - A held install and a draining gateway refuse it, as they refuse every egress request.
//   - The result is a fixed reason, a status and one flag: never an address, a header or an error text.
//     The cause goes to the gateway log only.
func (g *Gateway) Probe(ctx context.Context, t ProbeTarget) ProbeResult {
	switch {
	case g.opts.Held:
		return g.probeDone(t, ProbeResult{Reason: ReasonHeld}, nil)
	case g.draining.Load():
		return g.probeDone(t, ProbeResult{Reason: ReasonDraining}, nil)
	}
	if err := ValidProbeTarget(t); err != nil {
		return g.probeDone(ProbeTarget{}, ProbeResult{Reason: route.ReasonBadRequest}, err)
	}
	roots := g.opts.RootCAs
	if t.CABundle != "" {
		var err error
		if roots, err = g.caRoots(t.CABundle); err != nil {
			return g.probeDone(t, ProbeResult{Reason: ReasonCABundle}, err)
		}
	}
	tr := g.newTransport(g.opts.Dial, roots)
	tr.DisableKeepAlives = true
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	port := t.Port
	if port == 0 {
		port = 443
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+canonicalAuthority(t.Host, port)+"/", http.NoBody)
	if err != nil {
		return g.probeDone(t, ProbeResult{Reason: route.ReasonBadRequest}, err)
	}
	req.Header.Set("User-Agent", probeUserAgent)
	// RoundTrip, not a Client: a transport never follows a redirect.
	resp, err := tr.RoundTrip(req)
	if err != nil {
		res := ProbeResult{Reason: UpstreamReason(err)}
		var de *catalog.DialError
		if errors.As(err, &de) {
			res.Internal = de.Internal
		}
		return g.probeDone(t, res, err)
	}
	// The body is never read: the status line is the answer.
	_ = resp.Body.Close()
	return g.probeDone(t, ProbeResult{Reason: ReasonReached, Status: resp.StatusCode}, nil)
}

// ValidProbeTarget checks the host and port of t: an exact route host (route.ValidHost: no pattern, port,
// path or IP literal) and a port from 1 to 65535, or 0 for 443.
func ValidProbeTarget(t ProbeTarget) error {
	if err := route.ValidHost(t.Host); err != nil {
		return err
	}
	if t.Port < 0 || t.Port > 65535 {
		return fmt.Errorf("port %d is not from 1 to 65535", t.Port)
	}
	return nil
}

// probeDone logs one line for the probe and returns res. The line names the host and the result; err, the
// cause, never holds a credential: the probe sends none.
func (g *Gateway) probeDone(t ProbeTarget, res ProbeResult, err error) ProbeResult {
	attrs := []any{"result", string(res.Reason), "host", t.Host, "port", t.Port, "status", res.Status, "internal", res.Internal, "ca_bundle", t.CABundle != ""}
	if err != nil {
		attrs = append(attrs, "err", err.Error())
	}
	g.opts.Log.Info("egress probe", attrs...)
	return res
}

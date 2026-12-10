// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/stateracloud/koinon/connectors"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/connections"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/proberoute"
	"github.com/stateracloud/koinon/internal/gateway/route"
)

// GatewayProber asks koinon-gateway to test a code host on the upstream leg of the egress routes, as an
// agent reaches it (proberoute.Client, issue #1787). Every error means that the gateway did not run the
// probe.
type GatewayProber interface {
	Probe(ctx context.Context, req proberoute.Request) (proberoute.Response, error)
}

// GatewayCheck is the name of the connection check that tests the code host through koinon-gateway. It
// validates no setup-guide step, so it has no step.
const GatewayCheck = "gateway"

// The two settings that the gateway check names. egress.allowedInternalHosts allows an internal host by
// name in the URL policy of koinon-api and koinon-gateway; networkPolicy.gatewayEgressTo lets the gateway
// pod reach an internal address range.
const (
	settingAllowedHosts  = "egress.allowedInternalHosts"
	settingGatewayEgress = "networkPolicy.gatewayEgressTo"
)

// hostLookupTimeout bounds the DNS lookup that koinon-api makes for the text of a warning.
const hostLookupTimeout = 3 * time.Second

// gatewayCheck tests the web and git host of the connection through koinon-gateway (issue #1787). The
// provider's checks run in koinon-api, whose network can differ from the gateway pod's: the gateway has its
// own NetworkPolicy and URL policy. A failure on the gateway path fails the check, so the connection is
// failing, as git fails for an agent. A gateway that does not run the probe gives a warning, not a failure.
// The second result is false when the connection names no host (the provider's checks report that).
func (s *Server) gatewayCheck(ctx context.Context, p codehost.Provider, t *connectors.Type, row store.Connection) (connections.CheckResult, bool) {
	d, err := p.Describe(row.Config)
	if err != nil {
		return connections.CheckResult{}, false
	}
	loc, err := d.Site.Location(t)
	if err != nil {
		return connections.CheckResult{}, false
	}
	host, port := loc.Web.Host, loc.Web.Port
	r := connections.CheckResult{Check: GatewayCheck}
	if s.gatewayProbe == nil {
		r.OK, r.Warning = true, true
		r.Message = fmt.Sprintf("Koinon did not test %s through koinon-gateway, as agents reach it: koinon-api has no probe URL for the gateway. "+
			"The checks above ran from koinon-api, whose network can differ from the gateway's.", host) + s.internalHint(ctx, host)
		return r, true
	}
	if _, err := netip.ParseAddr(host); err == nil {
		// Every egress route of an agent names a host, never an IP address (route.Compile), so git fails for
		// every agent of this connection that goes through the gateway. That is a failure, and the gateway is not
		// asked. Without a probe URL the install may have no gateway path, so the warning above stays.
		r.Message = fmt.Sprintf("Agents cannot reach %s through koinon-gateway: their egress routes take a host name, not an IP address. "+
			"Set the base URL of the connection to the host name of the code host.", host)
		return r, true
	}
	reqPort := port
	if reqPort == 443 {
		reqPort = 0
	}
	res, err := s.gatewayProbe.Probe(ctx, proberoute.Request{Host: host, Port: reqPort, CABundle: d.Site.CABundle})
	if err != nil {
		why := "koinon-gateway did not answer"
		var ue *proberoute.UnavailableError
		if errors.As(err, &ue) {
			why = ue.Why
		}
		s.log.Warn("connection test: koinon-gateway did not run the probe", "org", row.OrgID.String(), "connection", row.ID.String(), "err", err)
		r.OK, r.Warning = true, true
		r.Message = fmt.Sprintf("Koinon could not test %s through koinon-gateway, as agents reach it (%s). "+
			"The checks above ran from koinon-api, whose network can differ from the gateway's.", host, why) + s.internalHint(ctx, host)
		return r, true
	}
	s.log.Info("connection test: gateway probe", "org", row.OrgID.String(), "connection", row.ID.String(), "result", res.Reason, "status", res.Status, "internal", res.Internal)
	r.OK, r.Warning, r.Message = gatewayResult(host, port, d.Site.CABundle != "", res)
	return r, true
}

// gatewayResult turns the answer of the probe into the result of the check. Every upstream failure fails
// the check and names what to change. A DNS lookup that did not answer is a warning: a retry can pass. An
// answer with a reason that this build does not know is a warning, never a pass.
func gatewayResult(host string, port int, hasBundle bool, res proberoute.Response) (ok, warning bool, msg string) {
	authority := host
	if port != 443 {
		authority = net.JoinHostPort(host, strconv.Itoa(port))
	}
	switch route.Reason(res.Reason) {
	case egress.ReasonReached:
		return true, false, fmt.Sprintf("koinon-gateway reached %s (HTTP %d), as agents reach it.", authority, res.Status)
	case egress.ReasonUpstreamPolicy:
		if res.Internal {
			return false, false, fmt.Sprintf("koinon-gateway refuses %s: it resolves to an internal address, which the egress policy denies. "+
				"Add the host to %s.", host, settingAllowedHosts)
		}
		return false, false, fmt.Sprintf("koinon-gateway refuses the name %s: the egress policy does not allow it. "+
			"Write the fully qualified name of the host; a Service in Koinon's own namespace is never allowed. "+
			"If the host is internal, add it to %s.", host, settingAllowedHosts)
	case egress.ReasonUpstreamConnectTimeout:
		if res.Internal {
			return false, false, fmt.Sprintf("koinon-gateway could not connect to %s: the connection to its internal address timed out. "+
				"The NetworkPolicy of koinon-gateway likely blocks it: add the address range to %s.", authority, settingGatewayEgress)
		}
		return false, false, fmt.Sprintf("koinon-gateway could not connect to %s: the connection timed out. "+
			"Make sure that the host is up and that the network of the gateway pod can reach it.", authority)
	case egress.ReasonUpstreamRefused:
		if res.Internal {
			return false, false, fmt.Sprintf("koinon-gateway could not connect to %s: the connection to its internal address was refused. "+
				"Make sure that the host is up and listens on port %d. Some network plugins refuse a connection that a NetworkPolicy blocks: "+
				"if the host is up, add the address range to %s.", authority, port, settingGatewayEgress)
		}
		return false, false, fmt.Sprintf("koinon-gateway could not connect to %s: the host refused the connection. "+
			"Make sure that the host is up and listens on port %d.", authority, port)
	case egress.ReasonUpstreamTLS:
		if hasBundle {
			return false, false, fmt.Sprintf("koinon-gateway could not verify the TLS certificate of %s with the connection's CA bundle. "+
				"Make sure that the bundle holds the CA that signs the host's certificate.", authority)
		}
		return false, false, fmt.Sprintf("koinon-gateway could not verify the TLS certificate of %s. "+
			"If a private CA signs it, set the connection's CA bundle.", authority)
	case egress.ReasonCABundle:
		return false, false, "koinon-gateway cannot read the connection's CA bundle. Set it again with the PEM certificates of the CA."
	case egress.ReasonUpstreamDNS:
		return false, false, fmt.Sprintf("koinon-gateway could not find %s: the host does not resolve as an absolute name. "+
			"Write the fully qualified name of the host, and make sure that the DNS of the gateway pod resolves it.", host)
	case egress.ReasonUpstreamDNSTemporary:
		return true, true, fmt.Sprintf("koinon-gateway could not check %s: the DNS lookup of the absolute name failed (a timeout or a server failure). "+
			"Test the connection again later.", host)
	case egress.ReasonUpstream:
		return false, false, fmt.Sprintf("koinon-gateway could not reach %s. The gateway log names the cause.", authority)
	}
	return true, true, fmt.Sprintf("koinon-gateway tested %s and gave a result that this version of Koinon does not know (%q).", authority, res.Reason)
}

// internalHint is the sentence that a gateway warning adds when host resolves, from koinon-api, to an
// internal address: agents then fail unless both settings allow it. It names the class of the address, as
// the URL policy does, never the address. It is "" for any other host, and when the lookup fails.
func (s *Server) internalHint(ctx context.Context, host string) string {
	class := s.internalAddrClass(ctx, host)
	if class == "" {
		return ""
	}
	return fmt.Sprintf(" %s resolves to %s. Agents likely fail unless %s names the host and %s allows the address range.",
		host, class, settingAllowedHosts, settingGatewayEgress)
}

// internalAddrClass returns the class of the first internal address that host resolves to from
// koinon-api, or "".
func (s *Server) internalAddrClass(ctx context.Context, host string) string {
	ctx, cancel := context.WithTimeout(ctx, hostLookupTimeout)
	defer cancel()
	resolve := s.resolveHost
	if resolve == nil {
		resolve = func(ctx context.Context, h string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
		}
	}
	addrs, err := resolve(ctx, host)
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if class := catalog.InternalAddrClass(a); class != "" {
			return class
		}
	}
	return ""
}

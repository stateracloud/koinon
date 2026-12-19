// SPDX-License-Identifier: Apache-2.0

package substrateinstall

// The egress callout (ADR 0139 decisions 2 and 5, slice 1). Agent Substrate's egress gateway (atenet-egress, Envoy)
// has two marker lines for an additional external processor: #ATE_MITM_EXTPROC_FILTER in the MITM and in the
// clear-text request chains, below the policy filter, and #ATE_MITM_EXTPROC_CLUSTER in the cluster list
// (manifests/ate-install/atenet-egress.yaml at v1.1.0). ate-setup's
// --experimental-additional-egress-extproc-service fills them (cmd/ate-setup/internal/steps/overlay.go,
// patchAtenetEgressManifest). Koinon fills them itself, before ate-setup reads the tree, and does not pass that
// flag. The filter is the one of ate-setup, with the same settings: request headers only, the actor identity
// attribute, a limit of 2 s, closed on failure (failure_mode_allow false). Koinon adds the retry policy below and the
// forward rules: the callout gets only the request headers that it reads (:scheme and :authority). The cluster is the
// one of ate-setup, with the same mTLS (the podidentity client certificate of atenet-egress, TLS 1.3, the servicedns
// CA and the exact DNS name of the Service), and three additions that ate-setup does not make:
//
//   - A gRPC health check of each copy (1 s interval, 0.5 s timeout, 2 failures). A copy that is stuck (its process
//     does not answer, its TCP connection stays open) leaves the set of hosts in about 2 s. Without it, Envoy keeps
//     the HTTP/2 connection to that copy and refuses each request that it sends there, for as long as it stays stuck.
//     The copy reports NOT_SERVING while it drains and while a decision runs longer than its limit; Envoy takes a
//     NOT_SERVING answer out at once (no threshold), so a rollout and a held decision path move the requests.
//   - Outlier detection on local-origin errors (a refused or reset connection): a killed copy is ejected at its first
//     failed connection, not after the next DNS answer.
//   - A retry of the ext_proc stream on another copy when the connection fails or is reset before an answer
//     (GrpcService.retry_policy, previous_hosts). A refusal or a late answer is not retried: it stays a refusal.
//
// The Service is headless, so the cluster (STRICT_DNS) has one host for each ready copy.
//
// Exit condition: none while Substrate's emitted cluster has no health check and no outlier detection. When a
// Substrate release takes these settings, Koinon passes the ate-setup flag instead of this correction.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The step of the callout (the chart's gateway.egressCallout.mode and the installer's --egress-callout).
const (
	// CalloutOff: Substrate asks no one. This is the default.
	CalloutOff = "off"
	// CalloutOn: Substrate asks the callout about each request of an actor.
	CalloutOn = "callout"
)

// EgressCallout names the callout Service that atenet-egress asks. The zero value is off.
type EgressCallout struct {
	// Namespace and Service name the headless Service of the callout copies, Port its port.
	Namespace string
	Service   string
	Port      int
	// ClusterDomain is the DNS domain of the cluster (default cluster.local).
	ClusterDomain string
}

// On says whether the callout is set.
func (c EgressCallout) On() bool { return c.Service != "" }

// validate checks the names: a DNS label each, and a port in 1-65535.
func (c EgressCallout) validate() error {
	if !c.On() {
		return nil
	}
	for what, v := range map[string]string{"namespace": c.Namespace, "service": c.Service} {
		if !dnsLabel(v) {
			return fmt.Errorf("substrate profile: the egress callout %s %q is not a DNS label", what, v)
		}
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("substrate profile: the egress callout port %d is not in 1-65535", c.Port)
	}
	if c.ClusterDomain != "" {
		for _, l := range strings.Split(c.ClusterDomain, ".") {
			if !dnsLabel(l) {
				return fmt.Errorf("substrate profile: the cluster domain %q is not a DNS name", c.ClusterDomain)
			}
		}
	}
	return nil
}

func dnsLabel(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// ParseEgressCallout parses the installer's --egress-callout value: "off" (or empty) or "callout". "on" is refused
// until slice 2 of ADR 0139.
func ParseEgressCallout(mode string) (bool, error) {
	switch mode {
	case "", CalloutOff:
		return false, nil
	case CalloutOn:
		return true, nil
	case "on":
		return false, errors.New(`--egress-callout on is not built yet (ADR 0139 slice 2); use "callout" or "off"`)
	}
	return false, fmt.Errorf(`--egress-callout %q: want "off" or "callout"`, mode)
}

// The marker lines (trimmed), as ate-setup finds them.
const (
	calloutFilterMarker  = "#ATE_MITM_EXTPROC_FILTER"
	calloutClusterMarker = "#ATE_MITM_EXTPROC_CLUSTER"
	// calloutCluster is the cluster name of ate-setup's emission.
	calloutCluster = "additional_egress_ext_proc"
)

// calloutFilter is the HTTP filter: ate-setup's emitAdditionalEgressExtprocFilter of v1.1.0, plus the retry policy
// and the forward rules. The forward rules send the callout only the request headers that its decision reads
// (egresscallout.DecisionHeaders): no other header leaves atenet-egress for it. Envoy v1.40.0, which atenet-egress
// runs at Substrate v1.1.0 (cmd/dataplane/envoy/Dockerfile), matches a pseudo-header in allowed_headers as any other
// header (source/extensions/filters/http/ext_proc/mutation_utils.cc, headersToProto and headerCanBeForwarded).
const calloutFilter = `# Koinon: the egress callout (ADR 0139). See internal/substrateinstall/egresscallout.go.
- name: envoy.filters.http.ext_proc
  typed_config:
    "@type": type.googleapis.com/envoy.extensions.filters.http.ext_proc.v3.ExternalProcessor
    grpc_service:
      envoy_grpc:
        cluster_name: ` + calloutCluster + `
      timeout: 2s
      retry_policy:
        retry_on: connect-failure,refused-stream,reset
        num_retries: 2
        retry_back_off:
          base_interval: 0.025s
          max_interval: 0.1s
        retry_host_predicate:
        - name: envoy.retry_host_predicates.previous_hosts
          typed_config:
            "@type": type.googleapis.com/envoy.extensions.retry.host.previous_hosts.v3.PreviousHostsPredicate
        host_selection_retry_max_attempts: 3
    failure_mode_allow: false
    message_timeout: 2s
    request_attributes:
    - filter_state['dev.ate.actor.identity']
    forward_rules:
      allowed_headers:
        patterns:
        - exact: ":scheme"
        - exact: ":authority"
    processing_mode:
      request_header_mode: SEND
      response_header_mode: SKIP
      request_body_mode: NONE
      response_body_mode: NONE
      request_trailer_mode: SKIP
      response_trailer_mode: SKIP
    mutation_rules:
      disallow_system: true
      disallow_is_error: true`

// calloutClusterBlock is the cluster: ate-setup's emitAdditionalEgressExtprocCluster of v1.1.0, plus the health
// check, the outlier detection, a faster DNS refresh, ALPN h2 and a panic threshold of 0. ALPN: Substrate's cluster
// offers none, and grpc-go (v1.67 and later) refuses a TLS client that negotiates no ALPN, so without it each
// connection and each health check fails and every request is refused. With the default threshold (50 %)
// Envoy sends to every copy when too few are healthy, also to a stuck or a draining one; with 0 it sends to no
// unhealthy copy, and with no healthy copy the call fails, which is a refusal. The arguments are the address, the
// port and the server name.
//
// The edit takes effect on a running atenet-egress because ate-setup restarts it when a credential provider is set
// (applyAtenetEgress of v1.1.0), and the installer always sets one (egressProviderFlag).
const calloutClusterBlock = `# Koinon: the egress callout (ADR 0139). See internal/substrateinstall/egresscallout.go.
- name: ` + calloutCluster + `
  type: STRICT_DNS
  lb_policy: ROUND_ROBIN
  connect_timeout: 1s
  dns_refresh_rate: 2s
  common_lb_config:
    healthy_panic_threshold:
      value: 0
  typed_extension_protocol_options:
    envoy.extensions.upstreams.http.v3.HttpProtocolOptions:
      "@type": type.googleapis.com/envoy.extensions.upstreams.http.v3.HttpProtocolOptions
      explicit_http_config:
        http2_protocol_options: {}
  health_checks:
  - timeout: 0.5s
    interval: 1s
    no_traffic_interval: 1s
    unhealthy_threshold: 2
    healthy_threshold: 1
    grpc_health_check:
      service_name: envoy.service.ext_proc.v3.ExternalProcessor
      authority: %[3]s
  outlier_detection:
    split_external_local_origin_errors: true
    consecutive_local_origin_failure: 1
    enforcing_consecutive_local_origin_failure: 100
    interval: 1s
    base_ejection_time: 5s
    max_ejection_percent: 50
  transport_socket:
    name: envoy.transport_sockets.tls
    typed_config:
      "@type": type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.UpstreamTlsContext
      sni: %[3]s
      common_tls_context:
        alpn_protocols: ["h2"]
        tls_params:
          tls_minimum_protocol_version: TLSv1_3
          tls_maximum_protocol_version: TLSv1_3
        tls_certificate_sds_secret_configs:
        - name: podidentity_client_cert
          sds_config:
            resource_api_version: V3
            path_config_source:
              path: /etc/envoy/sds-podidentity-cert.yaml
        combined_validation_context:
          default_validation_context:
            match_typed_subject_alt_names:
            - san_type: DNS
              matcher:
                exact: %[3]s
          validation_context_sds_secret_config:
            name: servicedns_validation_context
            sds_config:
              resource_api_version: V3
              path_config_source:
                path: /etc/envoy/sds-servicedns-validation.yaml
  load_assignment:
    cluster_name: ` + calloutCluster + `
    endpoints:
    - lb_endpoints:
      - endpoint:
          address:
            socket_address:
              address: %[1]s
              port_value: %[2]d`

// ServerName is the name that atenet-egress sends as SNI and expects in the callout's certificate:
// <service>.<namespace>.svc, a name that the servicedns signer puts in the certificate of a pod of the Service.
func (c EgressCallout) ServerName() string { return c.Service + "." + c.Namespace + ".svc" }

// address is the DNS name that atenet-egress resolves: the headless Service, one address for each ready copy.
func (c EgressCallout) address() string {
	domain := c.ClusterDomain
	if domain == "" {
		domain = "cluster.local"
	}
	return c.ServerName() + "." + domain
}

// applyEgressCallout fills the two filter markers and the cluster marker of the egress manifest at path. It fails
// when the pinned tree does not hold exactly two filter markers and one cluster marker.
func (c EgressCallout) applyEgressCallout(path string) error {
	raw, err := os.ReadFile(path) //nolint:gosec // inside the exported tree the installer made
	if err != nil {
		return fmt.Errorf("%w: %w", ErrEgress, err)
	}
	out, err := c.fill(string(raw))
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrEgress, filepath.Base(path), err)
	}
	return os.WriteFile(path, []byte(out), 0o600)
}

// fill replaces each marker line with its block, at the indent of the marker, as ate-setup does.
func (c EgressCallout) fill(manifest string) (string, error) {
	cluster := fmt.Sprintf(calloutClusterBlock, c.address(), c.Port, c.ServerName())
	lines := strings.Split(manifest, "\n")
	out := make([]string, 0, len(lines)+120)
	filters, clusters := 0, 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		var block string
		switch {
		case strings.HasPrefix(trimmed, calloutFilterMarker):
			block = calloutFilter
			filters++
		case strings.HasPrefix(trimmed, calloutClusterMarker):
			block = cluster
			clusters++
		default:
			out = append(out, line)
			continue
		}
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		for _, b := range strings.Split(block, "\n") {
			out = append(out, indent+b)
		}
	}
	if filters != 2 || clusters != 1 {
		return "", fmt.Errorf("want 2 lines %s and 1 line %s, found %s and %s: the pinned tree changed and Koinon's egress callout no longer fits",
			calloutFilterMarker, calloutClusterMarker, strconv.Itoa(filters), strconv.Itoa(clusters))
	}
	return strings.Join(out, "\n"), nil
}

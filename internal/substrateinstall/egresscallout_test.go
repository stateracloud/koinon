// SPDX-License-Identifier: Apache-2.0

package substrateinstall_test

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	_ "github.com/envoyproxy/go-control-plane/envoy/extensions/retry/host/previous_hosts/v3" // the Any type of the retry predicate
	_ "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"     // the Any type of the TLS socket
	_ "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"            // the Any type of the protocol options
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/anypb"
	"sigs.k8s.io/yaml"

	"github.com/stateracloud/koinon/internal/gateway/egresscallout"
	"github.com/stateracloud/koinon/internal/substrateinstall"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

var testCallout = substrateinstall.EgressCallout{Namespace: "koinon", Service: "koinon-gateway-callout", Port: 9443}

// calloutFixture has the three marker lines of the pinned atenet-egress.yaml, at their indents.
const calloutFixture = `data:
  envoy.yaml: |
    static_resources:
      listeners:
      - filter_chains:
        - filters:
          - typed_config:
              http_filters:
              - name: envoy.filters.http.ext_proc
                typed_config:
                  stat_prefix: egress_policy_mitm
              #ATE_MITM_EXTPROC_FILTER -- see the mitm_listener comment above.
              - name: envoy.filters.http.router
        - filters:
          - typed_config:
              http_filters:
              - name: envoy.filters.http.ext_proc
                typed_config:
                  stat_prefix: egress_policy_cleartext
              #ATE_MITM_EXTPROC_FILTER -- Don't modify this line.
              - name: envoy.filters.http.router
      clusters:
      - name: egress_forward_proxy_cleartext

      #ATE_MITM_EXTPROC_CLUSTER -- Don't modify this line.
`

// envoyConfig returns the envoy.yaml of the egress manifest as a generic tree.
func envoyConfig(g Gomega, manifest string) map[string]any {
	var envoy string
	for _, doc := range strings.Split(manifest, "\n---\n") {
		var d struct {
			Data map[string]string `json:"data"`
		}
		if yaml.Unmarshal([]byte(doc), &d) == nil && d.Data["envoy.yaml"] != "" {
			envoy = d.Data["envoy.yaml"]
		}
	}
	g.Expect(envoy).NotTo(BeEmpty())
	var cfg map[string]any
	g.Expect(yaml.Unmarshal([]byte(envoy), &cfg)).To(Succeed())
	return cfg
}

// calloutFilters finds each HTTP filter list that holds the callout filter, and returns the callout filter and the
// filters before it.
func calloutFilters(node any, found *[][2]map[string]any) {
	switch n := node.(type) {
	case map[string]any:
		for _, v := range n {
			calloutFilters(v, found)
		}
	case []any:
		for i, e := range n {
			m, ok := e.(map[string]any)
			if ok && m["name"] == "envoy.filters.http.ext_proc" && strings.Contains(mustJSON(m), `"additional_egress_ext_proc"`) {
				// The filters before it, in the same chain.
				*found = append(*found, [2]map[string]any{m, {"before": n[:i]}})
				continue
			}
			calloutFilters(e, found)
		}
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// checkCallout checks the filled manifest: two callout filters, each right after the policy filter, valid as an
// ExternalProcessor with Substrate's settings, and one valid cluster to the headless Service.
func checkCallout(g Gomega, manifest string) {
	g.Expect(manifest).NotTo(MatchRegexp(`(?m)^\s*#ATE_MITM_EXTPROC_(FILTER|CLUSTER)`), "every marker is filled")
	cfg := envoyConfig(g, manifest)
	var found [][2]map[string]any
	calloutFilters(cfg["static_resources"].(map[string]any)["listeners"], &found)
	g.Expect(found).To(HaveLen(2), "the MITM and the clear-text chain")
	for _, f := range found {
		g.Expect(mustJSON(f[1])).To(ContainSubstring(`"stat_prefix":"egress_policy_`), "the callout sees only what the policy allowed")
		var anyCfg anypb.Any
		g.Expect(protojson.Unmarshal([]byte(mustJSON(f[0]["typed_config"])), &anyCfg)).To(Succeed())
		var ep extprocv3.ExternalProcessor
		g.Expect(anyCfg.UnmarshalTo(&ep)).To(Succeed())
		g.Expect(ep.ValidateAll()).To(Succeed())
		// Substrate's settings (ADR 0139 decision 2): 2 s, closed on failure, request headers only.
		g.Expect(ep.GetFailureModeAllow()).To(BeFalse())
		g.Expect(ep.GetMessageTimeout().AsDuration().Seconds()).To(Equal(2.0))
		g.Expect(ep.GetGrpcService().GetTimeout().AsDuration().Seconds()).To(Equal(2.0))
		g.Expect(ep.GetRequestAttributes()).To(Equal([]string{"filter_state['dev.ate.actor.identity']"}))
		g.Expect(ep.GetProcessingMode().GetRequestHeaderMode().String()).To(Equal("SEND"))
		g.Expect(ep.GetProcessingMode().GetRequestBodyMode().String()).To(Equal("NONE"))
		g.Expect(ep.GetMutationRules().GetDisallowSystem().GetValue()).To(BeTrue())
		g.Expect(ep.GetGrpcService().GetRetryPolicy().GetRetryOn()).NotTo(ContainSubstring("5xx"), "a refusal is never retried")
	}
	var cluster map[string]any
	for _, c := range cfg["static_resources"].(map[string]any)["clusters"].([]any) {
		if m, ok := c.(map[string]any); ok && m["name"] == "additional_egress_ext_proc" {
			g.Expect(cluster).To(BeNil(), "one callout cluster")
			cluster = m
		}
	}
	g.Expect(cluster).NotTo(BeNil())
	var cl clusterv3.Cluster
	g.Expect(protojson.Unmarshal([]byte(mustJSON(cluster)), &cl)).To(Succeed())
	g.Expect(cl.ValidateAll()).To(Succeed())
	g.Expect(cl.GetType().String()).To(Equal("STRICT_DNS"))
	g.Expect(cl.GetHealthChecks()).To(HaveLen(1))
	g.Expect(cl.GetHealthChecks()[0].GetGrpcHealthCheck().GetAuthority()).To(Equal("koinon-gateway-callout.koinon.svc"))
	g.Expect(cl.GetOutlierDetection().GetConsecutiveLocalOriginFailure().GetValue()).To(BeEquivalentTo(1))
	g.Expect(cl.GetCommonLbConfig().GetHealthyPanicThreshold()).NotTo(BeNil(), "a stuck or draining copy never gets a call in panic mode")
	g.Expect(cl.GetCommonLbConfig().GetHealthyPanicThreshold().GetValue()).To(BeZero())
	addr := cl.GetLoadAssignment().GetEndpoints()[0].GetLbEndpoints()[0].GetEndpoint().GetAddress().GetSocketAddress()
	g.Expect(addr.GetAddress()).To(Equal("koinon-gateway-callout.koinon.svc.cluster.local"))
	g.Expect(addr.GetPortValue()).To(BeEquivalentTo(9443))
	ts := mustJSON(cluster["transport_socket"])
	g.Expect(ts).To(ContainSubstring(`"sni":"koinon-gateway-callout.koinon.svc"`))
	g.Expect(ts).To(ContainSubstring(`"alpn_protocols":["h2"]`), "grpc-go refuses a TLS client that negotiates no ALPN")
	g.Expect(ts).To(ContainSubstring(`"exact":"koinon-gateway-callout.koinon.svc"`))
	g.Expect(ts).To(ContainSubstring(`"tls_minimum_protocol_version":"TLSv1_3"`))
	g.Expect(ts).To(ContainSubstring("/etc/envoy/sds-podidentity-cert.yaml"))
}

// TestEgressCalloutForwardsOnlyTheHeadersItReads: atenet-egress sends the callout only the request headers that the
// decision reads (forward_rules.allowed_headers), each as an exact match, and none other.
func TestEgressCalloutForwardsOnlyTheHeadersItReads(t *testing.T) {
	g := NewWithT(t)
	dir := writeTree(t, map[string]string{egressPath: calloutFixture})
	g.Expect(substrateinstall.Profile{EgressCallout: testCallout}.ApplyEgressCalloutForTest(dir)).To(Succeed())
	cfg := envoyConfig(g, readFile(t, dir, egressPath))
	var found [][2]map[string]any
	calloutFilters(cfg["static_resources"].(map[string]any)["listeners"], &found)
	g.Expect(found).To(HaveLen(2))
	for _, f := range found {
		var anyCfg anypb.Any
		g.Expect(protojson.Unmarshal([]byte(mustJSON(f[0]["typed_config"])), &anyCfg)).To(Succeed())
		var ep extprocv3.ExternalProcessor
		g.Expect(anyCfg.UnmarshalTo(&ep)).To(Succeed())
		rules := ep.GetForwardRules()
		g.Expect(rules.GetDisallowedHeaders()).To(BeNil(), "only an allow list: a header that is not listed is not sent")
		var exact []string
		for _, m := range rules.GetAllowedHeaders().GetPatterns() {
			g.Expect(m.GetIgnoreCase()).To(BeFalse(), "Envoy keys are lower case")
			g.Expect(m.GetExact()).NotTo(BeEmpty(), "each allowed header is an exact name: %v", m)
			exact = append(exact, m.GetExact())
		}
		g.Expect(exact).To(ConsistOf(egresscallout.DecisionHeaders))
	}
}

func TestEgressCalloutFillsTheMarkers(t *testing.T) {
	g := NewWithT(t)
	dir := writeTree(t, map[string]string{egressPath: calloutFixture})
	g.Expect(substrateinstall.Profile{EgressCallout: testCallout}.ApplyEgressCalloutForTest(dir)).To(Succeed())
	checkCallout(g, readFile(t, dir, egressPath))
}

func TestEgressCalloutOffLeavesTheMarkers(t *testing.T) {
	g := NewWithT(t)
	dir := writeTree(t, map[string]string{egressPath: calloutFixture})
	g.Expect(substrateinstall.Profile{}.ApplyEgressCalloutForTest(dir)).To(Succeed())
	g.Expect(readFile(t, dir, egressPath)).To(Equal(calloutFixture))
}

func TestEgressCalloutRefusesATreeThatChanged(t *testing.T) {
	g := NewWithT(t)
	dir := writeTree(t, map[string]string{egressPath: strings.Replace(calloutFixture, "#ATE_MITM_EXTPROC_CLUSTER", "# moved", 1)})
	g.Expect(substrateinstall.Profile{EgressCallout: testCallout}.ApplyEgressCalloutForTest(dir)).To(MatchError(ContainSubstring("found 2 and 0")))
}

func TestEgressCalloutValidatesTheNames(t *testing.T) {
	g := NewWithT(t)
	for _, c := range []substrateinstall.EgressCallout{
		{Namespace: "Koinon", Service: "x", Port: 9443},
		{Namespace: "koinon", Service: "x.y", Port: 9443},
		{Namespace: "koinon", Service: "x", Port: 0},
		{Namespace: "koinon", Service: "x", Port: 9443, ClusterDomain: "a..b"},
	} {
		g.Expect(substrateinstall.Profile{StorageBucket: "b", EgressCallout: c}.Validate()).To(HaveOccurred(), "%+v", c)
	}
	g.Expect(substrateinstall.Profile{StorageBucket: "b", EgressCallout: testCallout}.Validate()).To(Succeed())
}

func TestEgressCalloutStep(t *testing.T) {
	g := NewWithT(t)
	for mode, want := range map[string]bool{"": false, "off": false, "callout": true} {
		on, err := substrateinstall.ParseEgressCallout(mode)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(on).To(Equal(want), mode)
	}
	_, err := substrateinstall.ParseEgressCallout("on")
	g.Expect(err).To(MatchError(ContainSubstring("slice 2")))
	_, err = substrateinstall.ParseEgressCallout("yes")
	g.Expect(err).To(HaveOccurred())
}

// TestEgressCalloutFitsThePinnedTree fills the markers of the real pinned manifest, with every other correction.
func TestEgressCalloutFitsThePinnedTree(t *testing.T) {
	testenv.RequireT(t, substrateSource, gitBinary)
	g := NewWithT(t)
	inst := &substrateinstall.Installer{Runner: execRunner{}, SourceRepo: os.Getenv("KOINON_SUBSTRATE_SOURCE"), Out: io.Discard}
	dir := filepath.Join(t.TempDir(), "src")
	g.Expect(inst.ExportPin(t.Context(), t.TempDir(), dir)).To(Succeed())
	g.Expect(substrateinstall.Profile{EgressCallout: testCallout}.ApplyEgressCorrections(dir)).To(Succeed())
	out := readFile(t, dir, egressPath)
	checkCallout(g, out)
	checkEgressTLSCache(g, envoyClusters(g, out))
}

// TestEgressCalloutRestartsAtenetEgress: the callout edit changes envoy.yaml, which a running atenet-egress reads
// only at start. ate-setup v1.1.0 restarts it only when a credential provider is set (applyAtenetEgress), so the
// installer must always set one, also with the callout on, or a change of the step takes effect only at a later
// restart.
func TestEgressCalloutRestartsAtenetEgress(t *testing.T) {
	g := NewWithT(t)
	p := substrateinstall.Profile{EgressCallout: testCallout}
	g.Expect(p.SetupArgs("ate-system")).To(ContainElement(HavePrefix("--credential-provider=")))
	g.Expect(substrateinstall.Profile{}.SetupArgs("ate-system")).To(ContainElement(HavePrefix("--credential-provider=")))
}

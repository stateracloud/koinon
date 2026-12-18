// SPDX-License-Identifier: Apache-2.0

package staterev_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/internal/thinking"
)

func TestStaterev(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Staterev Suite")
}

var (
	agentA = gateway.AgentRef{Org: "acme", Name: "alpha"}
	agentB = gateway.AgentRef{Org: "acme", Name: "beta"}
	agentC = gateway.AgentRef{Org: "zeta", Name: "gamma"}
)

// richState has something in every field of State.
// testOrgID is the org of the sealed credentials of richState, and testEnvelope the bytes that both name.
const testOrgID = "0b9f1a2c-1111-4c2d-8e3f-0000000000a1"

var testEnvelope = fakeEnvelope(testKeyID, "test")

func richState() gateway.State {
	var s gateway.State
	// Fixed keys, so two calls build equal States.
	s.AddKey(gateway.Key{ID: "k-0a", Agent: agentA, Hash: gateway.HashKey("koinon_test_not-a-real-token-a"), OrgID: testOrgID})
	s.AddKey(gateway.Key{ID: "k-0b", Agent: agentB, Hash: gateway.HashKey("koinon_test_not-a-real-token-b")})
	s.AddKey(gateway.Key{ID: "k-0c", Agent: agentC, Hash: gateway.HashKey("koinon_test_not-a-real-token-c")})
	s.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("1.5"), Window: 24 * time.Hour, Generation: "g1"})
	s.SetLimit(agentC, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("0.25")})
	s.Providers = []gateway.Provider{
		{Org: "zeta", Name: "p2", Type: "ollama", BaseURL: "http://ollama/v1", Models: []gateway.Model{
			{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "0", Output: "0"}},
		}},
		{Org: "acme", Name: "p1", Type: "anthropic", BaseURL: "http://a/v1", APIKeyFile: "/keys/acme-p1", AnthropicWorkspaceID: "wrkspc_01AbC", Models: []gateway.Model{
			{
				Name: "b", Format: modelformat.Anthropic, Guard: true,
				Thinking: thinking.Capability{Thinks: thinking.Optional, Betas: []string{"y", "x"}, Display: thinking.DisplaySummarized},
				Price: &gateway.Price{
					Input: "3", Output: "15", CacheRead: "0.3", CacheWrite: "3.75", Reasoning: "15",
					Tiers: []gateway.PriceTier{{ContextOver: 200000, Input: "6", Output: "22.5"}},
				},
			},
			{Name: "a", Format: modelformat.OpenAI},
		}},
	}
	s.RestrictModels(agentA, "b", "a")
	s.MCP = []gateway.MCPTarget{
		{Name: "wiki", URL: "http://wiki/mcp", Org: "acme", CredentialHeader: "Authorization", CredentialPrefix: "Bearer ", CredentialFile: "/creds/wiki", CAFile: "/creds/wiki-ca", InsecureSkipVerify: true, Passport: true},
		{Name: "docs", URL: "http://docs/sse", SSE: true},
		{Name: "wiki-ask", URL: "http://koinon-api/mcp-ask/wiki", Org: "acme", Ask: true},
	}
	s.GrantTools(agentA, gateway.ToolGrant{Target: "wiki", Tools: []string{"search", "read"}}, gateway.ToolGrant{Target: "docs", All: true})
	s.EgressRoutes = []route.Route{
		{
			Name: "org/acme/agent/alpha/forge-0-0", Class: route.ClassForge, Org: "acme", Agent: "alpha", Host: "github.com", Port: 443,
			Methods: []string{"GET"}, Paths: []string{"/acme/app.git/info/refs", "/acme/app/info/refs"},
			QueryValues: map[string]string{"service": "git-upload-pack"}, AnyQuery: true, Credential: "org/acme/agent/alpha/codehost",
			CABundle: testCABundle,
		},
		{
			Name: "org/acme/agent/alpha/forge-0-1", Class: route.ClassForge, Org: "acme", Agent: "alpha", Host: "github.com",
			Methods: []string{"POST"}, Paths: []string{"/**/git-receive-pack"}, Deny: true,
		},
		{
			Name: "org/zeta/shared", Class: route.ClassRegistry, Org: "zeta", Host: "registry.npmjs.org",
			Methods: []string{"HEAD", "GET"}, PathPrefixes: []string{"/b", "/a"}, QueryKeys: []string{"z", "y"},
			CABundle: testCABundle,
		},
	}
	s.EgressCredentials = []route.Credential{
		{Name: "org/zeta/agent/gamma/codehost", Org: "zeta", Agent: "gamma", OrgID: testOrgID, ID: "forge-gamma", Hash: forgecredfile.Hash(testEnvelope), Scheme: route.SchemeBearer},
		{Name: "org/acme/agent/alpha/codehost", Org: "acme", Agent: "alpha", OrgID: testOrgID, ID: "forge-alpha", Hash: forgecredfile.Hash(testEnvelope), Scheme: route.SchemeBasic, User: "x-access-token"},
	}
	s.EgressActors = []gateway.EgressActor{
		{Atespace: "ws-zeta", Name: "ka-zeta-0a1b2c3d", UID: "uid-z", Org: "zeta", Agent: "gamma"},
		{Atespace: "ws-acme", Name: "ka-acme-4e5f6a7b", UID: "uid-a", Org: "acme", Agent: "alpha", Run: "run-1", OrgID: testOrgID},
	}
	return s
}

// testCABundle is the CA bundle of a connection on two routes of richState. Snapshot does not parse it.
const testCABundle = "-----BEGIN CERTIFICATE-----\nkoinon-test-not-a-real-cert\n-----END CERTIFICATE-----\n"

var _ = Describe("Snapshot", func() {
	It("round-trips every field of a State", func() {
		s := richState()
		u := staterev.Snapshot(s)
		back := staterev.FromProto(u)
		// A snapshot sorts its sets, so compare against the sorted State.
		again := staterev.Snapshot(back)
		Expect(proto.Equal(u, again)).To(BeTrue(), "snapshot of the decoded state differs")
		Expect(back.Limits).To(Equal(s.Limits))
		Expect(back.Keys).To(ConsistOf(s.Keys))
		Expect(back.MCP).To(ConsistOf(s.MCP))
		Expect(back.Providers).To(HaveLen(2))
		Expect(back.Providers[0].Models[1].Price.Tiers).To(Equal(s.Providers[1].Models[0].Price.Tiers))
		Expect(back.EgressRoutes).To(HaveLen(3))
		Expect(back.EgressRoutes[0]).To(Equal(s.EgressRoutes[0]))
		Expect(back.EgressRoutes[1]).To(Equal(s.EgressRoutes[1]))
		Expect(back.EgressRoutes[2].Methods).To(Equal([]string{"GET", "HEAD"}))
		// Sorted by name.
		Expect(back.EgressCredentials).To(Equal([]route.Credential{s.EgressCredentials[1], s.EgressCredentials[0]}))
		// Sorted by workspace, name and UID.
		Expect(back.EgressActors).To(Equal([]gateway.EgressActor{s.EgressActors[1], s.EgressActors[0]}))
	})

	It("sends a CA bundle that two routes carry one time, and gives it back on each route (issue #1786)", func() {
		u := staterev.Snapshot(richState())
		bundles := u.GetEgress().GetCaBundles()
		Expect(bundles).To(HaveLen(1))
		Expect(bundles[0].GetPem()).To(Equal(testCABundle))
		Expect(bundles[0].GetHash()).To(MatchRegexp(`^sha256:[0-9a-f]{64}$`))
		var named []string
		for _, r := range u.GetEgress().GetRoutes() {
			if h := r.GetCaBundleHash(); h != "" {
				Expect(h).To(Equal(bundles[0].GetHash()))
				named = append(named, r.GetName())
			}
		}
		Expect(named).To(ConsistOf("org/acme/agent/alpha/forge-0-0", "org/zeta/shared"))
		back := staterev.FromProto(u)
		for _, r := range back.EgressRoutes {
			if slices.Contains(named, r.Name) {
				Expect(r.CABundle).To(Equal(testCABundle), r.Name)
			} else {
				Expect(r.CABundle).To(BeEmpty(), r.Name)
			}
		}
	})

	DescribeTable("keeps a route whose CA bundle the message does not hold, closed with a bundle that does not parse, and says so; the rest of the State stays",
		func(edit func(u *gwv1.StateUpdate)) {
			u := staterev.Snapshot(richState())
			edit(u)
			back, err := staterev.Decode(u)
			Expect(err).To(MatchError(ContainSubstring(`egress route "org/acme/agent/alpha/forge-0-0" names the CA bundle sha256:`)))
			Expect(err).To(MatchError(ContainSubstring(`egress route "org/zeta/shared"`)))
			// The route stays in the State, so it still settles its host against a host pattern (ADR 0129
			// decision 3), and the gateway closes it with ca_bundle_unavailable.
			var names []string
			for _, r := range back.EgressRoutes {
				names = append(names, r.Name)
				if r.Name == "org/acme/agent/alpha/forge-0-1" {
					Expect(r.CABundle).To(BeEmpty())
					continue
				}
				Expect(r.CABundle).NotTo(BeEmpty(), r.Name)
				_, perr := codehost.ParseCABundle(r.CABundle)
				Expect(perr).To(HaveOccurred(), r.Name)
			}
			Expect(names).To(ConsistOf("org/acme/agent/alpha/forge-0-0", "org/acme/agent/alpha/forge-0-1", "org/zeta/shared"))
			Expect(back.EgressCredentials).To(HaveLen(2))
			Expect(back.Keys).NotTo(BeEmpty())
		},
		Entry("no bundle with the hash", func(u *gwv1.StateUpdate) { u.Egress.CaBundles = nil }),
		Entry("a bundle that does not have its hash", func(u *gwv1.StateUpdate) {
			u.Egress.CaBundles[0].Pem = strings.Replace(u.Egress.CaBundles[0].GetPem(), "koinon-test", "koinon-edit", 1)
		}),
	)

	It("decodes a message that Snapshot made with no error", func() {
		_, err := staterev.Decode(staterev.Snapshot(richState()))
		Expect(err).NotTo(HaveOccurred())
	})

	It("carries the egress actors without routes or credentials, and differs when an actor UID changes", func() {
		s := richState()
		s.EgressRoutes, s.EgressCredentials = nil, nil
		u := staterev.Snapshot(s)
		Expect(u.GetEgress().GetActors()).To(HaveLen(2))
		Expect(staterev.FromProto(u).EgressActors).To(HaveLen(2))
		b := richState()
		b.EgressRoutes, b.EgressCredentials = nil, nil
		b.EgressActors[0].UID = "uid-z2"
		Expect(proto.Equal(u, staterev.Snapshot(b))).To(BeFalse())
	})

	It("carries no egress half for a State without egress routes", func() {
		s := richState()
		s.EgressRoutes = nil
		s.EgressCredentials = nil
		s.EgressActors = nil
		u := staterev.Snapshot(s)
		Expect(u.GetEgress()).To(BeNil())
		Expect(staterev.FromProto(u).EgressRoutes).To(BeEmpty())
	})

	It("carries the egress credentials without routes", func() {
		s := richState()
		s.EgressRoutes = nil
		u := staterev.Snapshot(s)
		Expect(u.GetEgress().GetCredentials()).To(HaveLen(2))
		Expect(staterev.FromProto(u).EgressCredentials).To(HaveLen(2))
	})

	It("differs when an egress credential changes", func() {
		a := richState()
		b := richState()
		b.EgressCredentials[1].Hash = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		Expect(proto.Equal(staterev.Snapshot(a), staterev.Snapshot(b))).To(BeFalse())
	})

	It("sorts the egress routes, so their order never makes a new revision", func() {
		a := richState()
		b := richState()
		slices.Reverse(b.EgressRoutes)
		b.EgressRoutes[0].Methods = []string{"GET", "HEAD"}
		b.EgressRoutes[0].PathPrefixes = []string{"/a", "/b"}
		b.EgressRoutes[0].QueryKeys = []string{"y", "z"}
		ba, err := proto.MarshalOptions{Deterministic: true}.Marshal(staterev.Snapshot(a))
		Expect(err).NotTo(HaveOccurred())
		bb, err := proto.MarshalOptions{Deterministic: true}.Marshal(staterev.Snapshot(b))
		Expect(err).NotTo(HaveOccurred())
		Expect(bb).To(Equal(ba))
	})

	It("differs when an egress route changes", func() {
		a := richState()
		b := richState()
		b.EgressRoutes[1].Deny = false
		Expect(proto.Equal(staterev.Snapshot(a), staterev.Snapshot(b))).To(BeFalse())
	})

	It("is the same for the same State built in another order", func() {
		a := richState()
		b := richState()
		slices.Reverse(b.Keys)
		slices.Reverse(b.Providers)
		slices.Reverse(b.MCP)
		slices.Reverse(b.Providers[1].Models)
		b.Tools[agentA] = []gateway.ToolGrant{b.Tools[agentA][1], b.Tools[agentA][0]}
		Expect(proto.Equal(staterev.Snapshot(a), staterev.Snapshot(b))).To(BeTrue())
	})

	It("gives identical bytes for the same State with every input slice permuted", func() {
		a := richState()
		b := richState()
		b.Tools[agentA] = append(b.Tools[agentA], gateway.ToolGrant{Target: "wiki", Tools: []string{"zz", "aa"}})
		a.Tools[agentA] = append(a.Tools[agentA], gateway.ToolGrant{Target: "wiki", Tools: []string{"aa", "zz"}})
		a.Tools[agentA] = append([]gateway.ToolGrant{a.Tools[agentA][2]}, a.Tools[agentA][:2]...)
		a.Providers[1].Models[0].Price.Tiers = append(a.Providers[1].Models[0].Price.Tiers, gateway.PriceTier{ContextOver: 100000, Input: "4"})
		b.Providers[1].Models[0].Price.Tiers = []gateway.PriceTier{{ContextOver: 100000, Input: "4"}, b.Providers[1].Models[0].Price.Tiers[0]}
		slices.Reverse(b.Keys)
		slices.Reverse(b.Providers)
		b.Providers[0].Models[0], b.Providers[0].Models[1] = b.Providers[0].Models[1], b.Providers[0].Models[0]
		ba, err := proto.MarshalOptions{Deterministic: true}.Marshal(staterev.Snapshot(a))
		Expect(err).NotTo(HaveOccurred())
		bb, err := proto.MarshalOptions{Deterministic: true}.Marshal(staterev.Snapshot(b))
		Expect(err).NotTo(HaveOccurred())
		Expect(bb).To(Equal(ba))
	})

	It("differs when a limit or a grant changes", func() {
		a := richState()
		b := richState()
		b.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("1.6"), Window: 24 * time.Hour, Generation: "g1"})
		Expect(proto.Equal(staterev.Snapshot(a), staterev.Snapshot(b))).To(BeFalse())
	})
})

// The hard rule (#279 slice 2): a stored revision and a StateUpdate carry no secret material.
var _ = Describe("secret material", func() {
	// reviewedLeaves is every string, number and bool a State carries, reviewed as not secret on
	// 2026-11-12. Adding a field to State fails the first spec below until a person adds it here
	// (and to Snapshot, or consciously leaves it off the wire). The path-valued fields name where a
	// credential is mounted in the gateway, not the credential.
	reviewedLeaves := []string{
		"Keys[].Agent.Name", "Keys[].Agent.Org", "Keys[].Hash", "Keys[].ID",
		// The run of a per-run key (ADR 0073 decision 7, #1737), reviewed 2026-12-08: a run ID, never key material.
		"Keys[].Run",
		// The org UUID of a key's agent (ADR 0073 amendment 2026-12-14, #1747), reviewed 2026-12-14: an ID, never
		// key material.
		"Keys[].OrgID", "RunKeys[].OrgID", "EgressActors[].OrgID",
		// The passport setting of an org's server (ADR 0073 amendment 2026-12-14, D2), reviewed 2026-12-14: a flag.
		"MCP[].Passport",
		// The per-run keys of the model half (#1737), reviewed 2026-12-09: like Keys, an id, an owner, a
		// hash and a run, never key material.
		"RunKeys[].Agent.Name", "RunKeys[].Agent.Org", "RunKeys[].Hash", "RunKeys[].ID", "RunKeys[].Run",
		"Limits{}.Amount", "Limits{}.Generation", "Limits{}.Unit", "Limits{}.Window", "Limits{}~Name", "Limits{}~Org",
		"MCP[].Builtin", "MCP[].HandleKeyFile",
		// The ask target flag (#1315), reviewed 2026-11-25: it says the target is Koinon's mcpask proxy.
		"MCP[].Ask",
		// The IDs of an org's server (#1800), reviewed 2026-12-14: two UUIDs that name the server's sign-in row,
		// never a token.
		"MCP[].OrgID", "MCP[].ServerID",
		"MCP[].RemoteAgents[].Agents[]", "MCP[].RemoteAgents[].CAFile", "MCP[].RemoteAgents[].CardHash", "MCP[].RemoteAgents[].CardURL",
		"MCP[].RemoteAgents[].CredentialFile", "MCP[].RemoteAgents[].CredentialHeader", "MCP[].RemoteAgents[].CredentialPrefix",
		"MCP[].RemoteAgents[].ID", "MCP[].RemoteAgents[].InsecureSkipVerify", "MCP[].RemoteAgents[].Name",
		"MCP[].CAFile", "MCP[].CredentialFile", "MCP[].CredentialHeader", "MCP[].CredentialPrefix", "MCP[].InsecureSkipVerify", "MCP[].Name", "MCP[].Org", "MCP[].SSE", "MCP[].URL",
		"Models{}[]", "Models{}~Name", "Models{}~Org",
		"Providers[].AnthropicWorkspaceID", "Providers[].APIKeyFile", "Providers[].BaseURL",
		"Providers[].Models[].Format", "Providers[].Models[].Guard", "Providers[].Models[].Name",
		"Providers[].Models[].Price.CacheRead", "Providers[].Models[].Price.CacheWrite", "Providers[].Models[].Price.Input",
		"Providers[].Models[].Price.Output", "Providers[].Models[].Price.Reasoning",
		"Providers[].Models[].Price.Tiers[].CacheRead", "Providers[].Models[].Price.Tiers[].CacheWrite",
		"Providers[].Models[].Price.Tiers[].ContextOver", "Providers[].Models[].Price.Tiers[].Input",
		"Providers[].Models[].Price.Tiers[].Output", "Providers[].Models[].Price.Tiers[].Reasoning",
		"Providers[].Models[].Thinking.Betas[]", "Providers[].Models[].Thinking.Display", "Providers[].Models[].Thinking.Off",
		"Providers[].Models[].Thinking.On", "Providers[].Models[].Thinking.Thinks", "Providers[].Models[].Thinking.UsageSplit",
		"Providers[].Name", "Providers[].Org", "Providers[].Type",
		"Tools{}[].All", "Tools{}[].Target", "Tools{}[].Tools[]", "Tools{}~Name", "Tools{}~Org",
		// The agents with a progressive tool surface (#1920), reviewed 2026-12-14: an org and an agent name.
		"Progressive{}", "Progressive{}~Name", "Progressive{}~Org",
		// The org egress routes (#1086 part B), reviewed 2026-11-24. Credential is the name of the
		// credential the gateway attaches (#1086 part C resolves it), never its value.
		"EgressRoutes[].Agent", "EgressRoutes[].AnyQuery", "EgressRoutes[].Block", "EgressRoutes[].Class", "EgressRoutes[].Credential",
		"EgressRoutes[].Deny", "EgressRoutes[].Host", "EgressRoutes[].HostPattern", "EgressRoutes[].Methods[]", "EgressRoutes[].Name",
		"EgressRoutes[].Org", "EgressRoutes[].PathPrefixes[]", "EgressRoutes[].Paths[]", "EgressRoutes[].Port",
		"EgressRoutes[].QueryKeys[]", "EgressRoutes[].QueryValues{}", "EgressRoutes[].QueryValues{}~key",
		// The CA bundle of a connection on an exact route (issue #1786), reviewed 2026-12-09: PEM
		// certificates, public data. The wire holds it one time per bundle, named by its sha256.
		"EgressRoutes[].CABundle",
		// The egress credentials (#1086 part C), reviewed 2026-11-24. The credential is a sealed
		// envelope that only the gateway key opens, named by ID and hash; the other fields scope it.
		"EgressCredentials[].Agent", "EgressCredentials[].Name",
		"EgressCredentials[].Org", "EgressCredentials[].Scheme", "EgressCredentials[].User",
		// The ID and the hash of the sealed credential (#1610 slice 1c), reviewed 2026-12-02: the name that a
		// fault of the acknowledgement uses, and "sha256:<hex>" of the envelope bytes. Never a value.
		"EgressCredentials[].ID", "EgressCredentials[].Hash",
		// The org ID of the sealed credential (slice 1d of #1610), reviewed 2026-12-03: a UUID, never a value.
		"EgressCredentials[].OrgID",
		// The kind of the sealed credential and the registry connections (ADR 0139 decision 9, #2005), reviewed
		// 2026-12-17. The kind is "forge" or "registry". A connection holds the host, port, paths, formats, hosts
		// and placeholder names, and the name of its credential: never the login, which only the sealed envelope
		// carries.
		"EgressCredentials[].Kind",
		"EgressRegistryConnections[].Agent", "EgressRegistryConnections[].Credential",
		"EgressRegistryConnections[].DownloadHosts[]", "EgressRegistryConnections[].Formats[]",
		"EgressRegistryConnections[].GoHosts[]", "EgressRegistryConnections[].Host", "EgressRegistryConnections[].ID",
		"EgressRegistryConnections[].Org", "EgressRegistryConnections[].OrgID",
		"EgressRegistryConnections[].PathPrefixes[]", "EgressRegistryConnections[].Placeholders[]",
		"EgressRegistryConnections[].Port",
		// The Substrate actors (issue #1386), reviewed 2026-11-26: the actor identity and the org, agent and
		// run it works for. Names and UIDs only, no token.
		"EgressActors[].Agent", "EgressActors[].Atespace", "EgressActors[].Name", "EgressActors[].Org",
		"EgressActors[].Run", "EgressActors[].UID",
	}

	It("lists every leaf field of State, so a new field is reviewed", func() {
		got := leafPaths(reflect.TypeOf(gateway.State{}))
		slices.Sort(got)
		want := slices.Clone(reviewedLeaves)
		slices.Sort(want)
		Expect(got).To(Equal(want), "gateway.State changed: review the new field for secret material, then update reviewedLeaves and Snapshot")
	})

	It("sends every reviewed leaf, and nothing else, over the wire", func() {
		var s gateway.State
		canaries := map[string]string{}
		fill(reflect.ValueOf(&s).Elem(), "", canaries)
		raw, err := protojson.Marshal(staterev.Snapshot(s))
		Expect(err).NotTo(HaveOccurred())
		text := string(raw)
		for canary, path := range canaries {
			Expect(text).To(ContainSubstring(canary), "State field %s is dropped by Snapshot", path)
		}
		// The converse: every string on the wire is a canary of a reviewed field or a constant.
		for _, quoted := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(text, -1) {
			v := quoted[1]
			if _, ok := canaries[v]; ok || isFieldName(v) || isNumber(v) || isHash(v) {
				continue
			}
			Fail("unexpected value on the wire: " + v)
		}
	})

	It("keeps secret-like names out of the StateUpdate message", func() {
		secretish := regexp.MustCompile(`(?i)secret|password|passwd|token|material|api_?key$|private|bearer_|plaintext`)
		// Fields that name a mounted path or a header, not a value.
		allowed := map[string]bool{"api_key_file": true, "credential_header": true, "credential_prefix": true, "credential_file": true}
		var walk func(md protoreflect.MessageDescriptor, seen map[protoreflect.FullName]bool)
		walk = func(md protoreflect.MessageDescriptor, seen map[protoreflect.FullName]bool) {
			if seen[md.FullName()] {
				return
			}
			seen[md.FullName()] = true
			for i := 0; i < md.Fields().Len(); i++ {
				f := md.Fields().Get(i)
				name := string(f.Name())
				if secretish.MatchString(name) && !allowed[name] {
					Fail(fmt.Sprintf("%s.%s looks like it carries a secret", md.FullName(), name))
				}
				if f.Message() != nil {
					walk(f.Message(), seen)
				}
			}
		}
		walk((&gwv1.StateUpdate{}).ProtoReflect().Descriptor(), map[protoreflect.FullName]bool{})
	})

	It("never carries key material or the content of a provider key file", func() {
		// Obviously fake, low-entropy values.
		const providerKey = "koinon_test_not-a-real-token-provider-key"
		const mcpCredential = "koinon_test_not-a-real-token-mcp-credential"
		dir := GinkgoT().TempDir()
		pkFile := filepath.Join(dir, "provider-key")
		cFile := filepath.Join(dir, "mcp-credential")
		Expect(os.WriteFile(pkFile, []byte(providerKey), 0o600)).To(Succeed())
		Expect(os.WriteFile(cFile, []byte(mcpCredential), 0o600)).To(Succeed())

		issued, err := gateway.NewKey(agentA)
		Expect(err).NotTo(HaveOccurred())
		var s gateway.State
		s.AddKey(issued.Key)
		s.Providers = []gateway.Provider{{
			Org: "acme", Name: "p", Type: "openai", BaseURL: "http://p/v1", APIKeyFile: pkFile,
			Models: []gateway.Model{{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "2"}}},
		}}
		s.MCP = []gateway.MCPTarget{{Name: "wiki", URL: "http://wiki/mcp", CredentialHeader: "Authorization", CredentialPrefix: "Bearer ", CredentialFile: cFile}}

		u := staterev.Snapshot(s)
		wire, err := proto.Marshal(u)
		Expect(err).NotTo(HaveOccurred())
		js, err := protojson.Marshal(u)
		Expect(err).NotTo(HaveOccurred())
		for _, secret := range []string{issued.Material, providerKey, mcpCredential} {
			Expect(string(wire)).NotTo(ContainSubstring(secret))
			Expect(string(js)).NotTo(ContainSubstring(secret))
		}
		// What is there: the hash and the paths.
		Expect(string(js)).To(And(ContainSubstring(issued.Hash), ContainSubstring(pkFile), ContainSubstring(cFile)))
	})
})

// isFieldName: protojson with default options writes field names in lowerCamelCase; those are the
// only non-canary strings besides enum-free constants.
func isFieldName(s string) bool {
	return regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`).MatchString(s) && !strings.HasPrefix(s, "koinon_test")
}

func isNumber(s string) bool { return regexp.MustCompile(`^[0-9]+$`).MatchString(s) }

// isHash: the name of a CA bundle on the wire ("sha256:" and hex), which Snapshot derives from the bundle.
func isHash(s string) bool { return regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(s) }

// leafPaths lists the leaf fields of t. "[]" is a slice, "{}" a map value, "{}~Field" a field of a
// map key.
func leafPaths(t reflect.Type) []string {
	var out []string
	var walk func(t reflect.Type, path string)
	walk = func(t reflect.Type, path string) {
		switch t.Kind() {
		case reflect.Struct:
			for i := 0; i < t.NumField(); i++ {
				f := t.Field(i)
				if !f.IsExported() {
					continue
				}
				p := f.Name
				if path != "" && !f.Anonymous {
					p = path + "." + f.Name
				} else if path != "" {
					p = path
					walk(f.Type, p)
					continue
				}
				if f.Anonymous {
					walk(f.Type, "")
					continue
				}
				walk(f.Type, p)
			}
		case reflect.Slice:
			if t.Elem().Kind() == reflect.Uint8 {
				out = append(out, path)
				return
			}
			walk(t.Elem(), path+"[]")
		case reflect.Map:
			kt := t.Key()
			if kt.Kind() == reflect.Struct {
				for i := 0; i < kt.NumField(); i++ {
					out = append(out, path+"{}~"+kt.Field(i).Name)
				}
			} else {
				out = append(out, path+"{}~key")
			}
			walk(t.Elem(), path+"{}")
		case reflect.Pointer:
			walk(t.Elem(), path)
		default:
			out = append(out, path)
		}
	}
	walk(t, "")
	return out
}

// fill gives every string leaf of v a distinct canary, records canary -> path, and gives numbers
// and bools a non-zero value. Maps and slices get one element.
func fill(v reflect.Value, path string, canaries map[string]string) {
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				fill(v.Field(i), path+"."+v.Type().Field(i).Name, canaries)
			}
		}
	case reflect.String:
		c := fmt.Sprintf("koinon_test_not-a-real-token-%d", len(canaries))
		v.SetString(c)
		canaries[c] = path
	case reflect.Int, reflect.Int64:
		v.SetInt(7 * int64(time.Second))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Slice:
		el := reflect.New(v.Type().Elem()).Elem()
		fill(el, path+"[]", canaries)
		v.Set(reflect.Append(reflect.MakeSlice(v.Type(), 0, 1), el))
	case reflect.Map:
		k := reflect.New(v.Type().Key()).Elem()
		fill(k, path+"~key", canaries)
		e := reflect.New(v.Type().Elem()).Elem()
		fill(e, path+"{}", canaries)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(k, e)
	case reflect.Pointer:
		n := reflect.New(v.Type().Elem())
		fill(n.Elem(), path, canaries)
		v.Set(n)
	}
}

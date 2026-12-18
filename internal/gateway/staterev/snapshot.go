// SPDX-License-Identifier: Apache-2.0

// Package staterev is the durable side of the State stream (ADR 0097 decision 2.1): it turns a
// gateway.State into the wire message of a revision, stores a revision when the state changed, and
// records and reads the confirmations of gateway copies.
//
// Hard rule: a stored revision and a StateUpdate carry no secret material. gateway.State holds none
// (a key is its id and hash; a provider key or MCP credential is the path it is mounted at), the
// conversion copies named fields only, and the spec in this package fails when a field that could
// carry one is added to State or to the message without a review.
package staterev

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/route"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/internal/thinking"
)

// Snapshot returns the StateUpdate of s without a revision number. It is deterministic: every set
// is sorted, so two equal States give equal messages whatever order a pass built them in, and a
// pass that changes nothing publishes nothing.
func Snapshot(s gateway.State) *gwv1.StateUpdate {
	return &gwv1.StateUpdate{
		Keys:   keysToProto(s.Keys),
		Model:  modelToProto(s.ModelState),
		Mcp:    mcpToProto(s.MCPState),
		Egress: egressToProto(s.EgressState),
	}
}

// FromProto is Decode without its error, for a message that Snapshot made: such a message holds every CA
// bundle that its routes name, so Decode gives no error for it.
func FromProto(u *gwv1.StateUpdate) gateway.State {
	s, _ := Decode(u)
	return s
}

// Decode is the inverse of Snapshot, for the gateway side of the stream. The revision is not part of a
// State. An egress route that names a CA bundle that the message does not hold, or a bundle that does not
// have its hash, stays in the State with missingCABundle in place of the bundle, and the error names the
// route and the hash (issue #1786). codehost.ParseCABundle refuses that value, so the gateway closes the
// route with ca_bundle_unavailable, and it is never served with the platform roots alone. The route is not
// left out: an exact route settles its host, so a host pattern of the same agent cannot serve that host
// in its place (ADR 0129 decision 3). The rest of the State is whole, except when a deny, block or host
// pattern route names a missing bundle: route.Compile refuses a bundle on those routes, so the whole org set
// is refused and the gateway serves the platform routes only (egress.StateRoutes.ApplyEgress). That fails
// closed, and the reconciler never sends such a route.
func Decode(u *gwv1.StateUpdate) (gateway.State, error) {
	var s gateway.State
	var errs []error
	for _, k := range u.GetKeys() {
		s.Keys = append(s.Keys, keyFromProto(k))
	}
	m := u.GetModel()
	for _, k := range m.GetRunKeys() {
		s.RunKeys = append(s.RunKeys, keyFromProto(k))
	}
	for _, l := range m.GetLimits() {
		if s.Limits == nil {
			s.Limits = map[gateway.AgentRef]gateway.Limit{}
		}
		lim := l.GetLimit()
		s.Limits[agentFromProto(l.GetAgent())] = gateway.Limit{
			Unit: gateway.LimitUnit(lim.GetUnit()), Amount: money.USD(lim.GetAmountPicoUsd()),
			Window: time.Duration(lim.GetWindowSeconds()) * time.Second, Generation: lim.GetGeneration(),
		}
	}
	for _, p := range m.GetProviders() {
		s.Providers = append(s.Providers, providerFromProto(p))
	}
	for _, am := range m.GetModels() {
		if s.Models == nil {
			s.Models = map[gateway.AgentRef][]string{}
		}
		s.Models[agentFromProto(am.GetAgent())] = slices.Clone(am.GetModels())
	}
	for _, t := range u.GetMcp().GetTargets() {
		s.MCP = append(s.MCP, gateway.MCPTarget{
			Name: t.GetName(), URL: t.GetUrl(), SSE: t.GetSse(), Org: t.GetOrg(),
			CredentialHeader: t.GetCredentialHeader(), CredentialPrefix: t.GetCredentialPrefix(), CredentialFile: t.GetCredentialFile(), CAFile: t.GetCaFile(), InsecureSkipVerify: t.GetInsecureSkipVerify(),
			Builtin: t.GetBuiltin(), HandleKeyFile: t.GetHandleKeyFile(), RemoteAgents: remoteAgentsFromProto(t.GetRemoteAgents()), Ask: t.GetAsk(),
			OrgID: t.GetOrgId(), ServerID: t.GetServerId(), Passport: t.GetPassport(),
		})
	}
	for _, at := range u.GetMcp().GetTools() {
		if s.Tools == nil {
			s.Tools = map[gateway.AgentRef][]gateway.ToolGrant{}
		}
		a := agentFromProto(at.GetAgent())
		for _, g := range at.GetGrants() {
			s.Tools[a] = append(s.Tools[a], gateway.ToolGrant{Target: g.GetTarget(), Tools: slices.Clone(g.GetTools()), All: g.GetAll()})
		}
	}
	for _, a := range u.GetMcp().GetProgressive() {
		if s.Progressive == nil {
			s.Progressive = map[gateway.AgentRef]bool{}
		}
		s.Progressive[agentFromProto(a)] = true
	}
	bundles := caBundlesFromProto(u.GetEgress().GetCaBundles())
	for _, r := range u.GetEgress().GetRoutes() {
		ca, ok := bundles.of(r.GetCaBundleHash())
		if !ok {
			errs = append(errs, fmt.Errorf("staterev: egress route %q names the CA bundle %s, which the message does not hold with that hash: the route is closed",
				r.GetName(), r.GetCaBundleHash()))
			ca = missingCABundle
		}
		s.EgressRoutes = append(s.EgressRoutes, route.Route{
			Name: r.GetName(), Class: route.Class(r.GetClass()), Org: r.GetOrg(), Agent: r.GetAgent(),
			Host: r.GetHost(), HostPattern: r.GetHostPattern(), Port: int(r.GetPort()), Methods: slices.Clone(r.GetMethods()),
			PathPrefixes: slices.Clone(r.GetPathPrefixes()), Paths: slices.Clone(r.GetPaths()),
			QueryKeys: slices.Clone(r.GetQueryKeys()), QueryValues: maps.Clone(r.GetQueryValues()),
			AnyQuery: r.GetAnyQuery(), Deny: r.GetDeny(), Block: r.GetBlock(), Credential: r.GetCredential(),
			CABundle: ca,
		})
	}
	for _, c := range u.GetEgress().GetCredentials() {
		s.EgressCredentials = append(s.EgressCredentials, route.Credential{
			Name: c.GetName(), Kind: c.GetKind(), Org: c.GetOrg(), Agent: c.GetAgent(), Scheme: c.GetScheme(), User: c.GetUser(),
			OrgID: c.GetOrgId(), ID: c.GetCredentialId(), Hash: c.GetHash(),
		})
	}
	for _, r := range u.GetEgress().GetRegistryConnections() {
		s.EgressRegistryConnections = append(s.EgressRegistryConnections, gateway.RegistryConnection{
			ID: r.GetId(), Org: r.GetOrg(), OrgID: r.GetOrgId(), Agent: r.GetAgent(), Host: r.GetHost(), Port: int(r.GetPort()),
			PathPrefixes: slices.Clone(r.GetPathPrefixes()), Formats: slices.Clone(r.GetFormats()),
			DownloadHosts: slices.Clone(r.GetDownloadHosts()), GoHosts: slices.Clone(r.GetGoHosts()),
			Placeholders: slices.Clone(r.GetPlaceholders()), Credential: r.GetCredential(),
		})
	}
	for _, a := range u.GetEgress().GetActors() {
		s.EgressActors = append(s.EgressActors, gateway.EgressActor{
			Atespace: a.GetAtespace(), Name: a.GetName(), UID: a.GetUid(), Org: a.GetOrg(), OrgID: a.GetOrgId(), Agent: a.GetAgent(), Run: a.GetRun(),
		})
	}
	return s, errors.Join(errs...)
}

// egressToProto returns the egress half, or nil when it has no route, no credential and no actor, so a
// State without org routes gives the same message as before the half existed.
func egressToProto(e gateway.EgressState) *gwv1.EgressState {
	if len(e.EgressRoutes) == 0 && len(e.EgressCredentials) == 0 && len(e.EgressActors) == 0 && len(e.EgressRegistryConnections) == 0 {
		return nil
	}
	out := &gwv1.EgressState{}
	bundles := map[string]string{} // hash -> PEM: each bundle goes on the wire one time
	for _, r := range e.EgressRoutes {
		var hash string
		if r.CABundle != "" {
			hash = caBundleHash(r.CABundle)
			bundles[hash] = r.CABundle
		}
		out.Routes = append(out.Routes, &gwv1.EgressRoute{
			Name: r.Name, Class: string(r.Class), Org: r.Org, Agent: r.Agent, Host: r.Host, HostPattern: r.HostPattern,
			Port:    int32(r.Port), //nolint:gosec // route.Compile bounds the port to 0..65535
			Methods: sortedCopy(r.Methods), PathPrefixes: sortedCopy(r.PathPrefixes), Paths: sortedCopy(r.Paths),
			QueryKeys: sortedCopy(r.QueryKeys), QueryValues: maps.Clone(r.QueryValues),
			AnyQuery: r.AnyQuery, Deny: r.Deny, Block: r.Block, Credential: r.Credential, CaBundleHash: hash,
		})
	}
	slices.SortFunc(out.Routes, func(a, b *gwv1.EgressRoute) int { return cmp.Compare(a.GetName(), b.GetName()) })
	for _, h := range slices.Sorted(maps.Keys(bundles)) {
		out.CaBundles = append(out.CaBundles, &gwv1.EgressCABundle{Hash: h, Pem: bundles[h]})
	}
	for _, c := range e.EgressCredentials {
		out.Credentials = append(out.Credentials, &gwv1.EgressCredential{
			Name: c.Name, Org: c.Org, Agent: c.Agent, Scheme: c.Scheme, User: c.User,
			OrgId: c.OrgID, CredentialId: c.ID, Hash: c.Hash, Kind: c.Kind,
		})
	}
	for _, r := range e.EgressRegistryConnections {
		out.RegistryConnections = append(out.RegistryConnections, &gwv1.EgressRegistryConnection{
			Id: r.ID, Org: r.Org, OrgId: r.OrgID, Agent: r.Agent, Host: r.Host,
			Port:         int32(r.Port), //nolint:gosec // the column bounds it to 1..65535
			PathPrefixes: sortedCopy(r.PathPrefixes), Formats: sortedCopy(r.Formats), DownloadHosts: sortedCopy(r.DownloadHosts),
			GoHosts: sortedCopy(r.GoHosts), Placeholders: sortedCopy(r.Placeholders), Credential: r.Credential,
		})
	}
	slices.SortFunc(out.RegistryConnections, func(a, b *gwv1.EgressRegistryConnection) int {
		return cmp.Or(cmp.Compare(a.GetOrg(), b.GetOrg()), cmp.Compare(a.GetAgent(), b.GetAgent()), cmp.Compare(a.GetId(), b.GetId()))
	})
	slices.SortFunc(out.Credentials, func(a, b *gwv1.EgressCredential) int { return cmp.Compare(a.GetName(), b.GetName()) })
	for _, a := range e.EgressActors {
		out.Actors = append(out.Actors, &gwv1.EgressActor{
			Atespace: a.Atespace, Name: a.Name, Uid: a.UID, Org: a.Org, OrgId: a.OrgID, Agent: a.Agent, Run: a.Run,
		})
	}
	slices.SortFunc(out.Actors, func(a, b *gwv1.EgressActor) int {
		return cmp.Or(cmp.Compare(a.GetAtespace(), b.GetAtespace()), cmp.Compare(a.GetName(), b.GetName()), cmp.Compare(a.GetUid(), b.GetUid()))
	})
	return out
}

// missingCABundle is the CA bundle that Decode puts on a route whose bundle the message does not hold. It
// holds no PEM block, so codehost.ParseCABundle refuses it and the gateway closes the route.
const missingCABundle = "koinon: the State message does not hold the CA bundle of this route"

// caBundleHash is the name of a CA bundle on the wire: "sha256:" and the hex of its SHA-256.
func caBundleHash(pem string) string {
	sum := sha256.Sum256([]byte(pem))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// caBundles are the CA bundles of a message by hash; only a bundle whose PEM has its hash is kept.
type caBundles map[string]string

func caBundlesFromProto(in []*gwv1.EgressCABundle) caBundles {
	out := caBundles{}
	for _, b := range in {
		if caBundleHash(b.GetPem()) == b.GetHash() {
			out[b.GetHash()] = b.GetPem()
		}
	}
	return out
}

// of returns the bundle that hash names: "" for no hash, and false when the message does not hold it.
func (c caBundles) of(hash string) (string, bool) {
	if hash == "" {
		return "", true
	}
	pem, ok := c[hash]
	return pem, ok
}

func agentToProto(a gateway.AgentRef) *gwv1.AgentRef { return &gwv1.AgentRef{Org: a.Org, Name: a.Name} }

func agentFromProto(a *gwv1.AgentRef) gateway.AgentRef {
	return gateway.AgentRef{Org: a.GetOrg(), Name: a.GetName()}
}

func cmpAgent(a, b gateway.AgentRef) int {
	return cmp.Or(cmp.Compare(a.Org, b.Org), cmp.Compare(a.Name, b.Name))
}

func sortedAgents[V any](m map[gateway.AgentRef]V) []gateway.AgentRef {
	out := make([]gateway.AgentRef, 0, len(m))
	for a := range m {
		out = append(out, a)
	}
	slices.SortFunc(out, cmpAgent)
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func sortedCopy(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

func keysToProto(keys []gateway.Key) []*gwv1.Key {
	out := make([]*gwv1.Key, 0, len(keys))
	for _, k := range keys {
		// Named fields only: the id, the owner, the hash and the run. Never a field added to Key later.
		out = append(out, &gwv1.Key{Id: k.ID, Agent: agentToProto(k.Agent), Hash: k.Hash, Run: k.Run, OrgId: k.OrgID})
	}
	slices.SortFunc(out, func(a, b *gwv1.Key) int { return cmp.Compare(a.GetId(), b.GetId()) })
	return out
}

func keyFromProto(k *gwv1.Key) gateway.Key {
	return gateway.Key{ID: k.GetId(), Agent: agentFromProto(k.GetAgent()), Hash: k.GetHash(), Run: k.GetRun(), OrgID: k.GetOrgId()}
}

func modelToProto(m gateway.ModelState) *gwv1.ModelState {
	out := &gwv1.ModelState{}
	if len(m.RunKeys) > 0 {
		out.RunKeys = keysToProto(m.RunKeys)
	}
	for _, a := range sortedAgents(m.Limits) {
		l := m.Limits[a]
		out.Limits = append(out.Limits, &gwv1.AgentLimit{Agent: agentToProto(a), Limit: &gwv1.Limit{
			Unit: string(l.Unit), AmountPicoUsd: int64(l.Amount), WindowSeconds: int64(l.AppliedWindow() / time.Second), Generation: l.Generation,
		}})
	}
	for _, p := range m.Providers {
		out.Providers = append(out.Providers, providerToProto(p))
	}
	slices.SortFunc(out.Providers, func(a, b *gwv1.Provider) int {
		return cmp.Or(cmp.Compare(a.GetOrg(), b.GetOrg()), cmp.Compare(a.GetName(), b.GetName()))
	})
	for _, a := range sortedAgents(m.Models) {
		out.Models = append(out.Models, &gwv1.AgentModels{Agent: agentToProto(a), Models: sortedCopy(m.Models[a])})
	}
	return out
}

func providerToProto(p gateway.Provider) *gwv1.Provider {
	out := &gwv1.Provider{
		Org: p.Org, Name: p.Name, Type: p.Type, BaseUrl: p.BaseURL,
		// The path the key is mounted at, not the key.
		ApiKeyFile:           p.APIKeyFile,
		AnthropicWorkspaceId: p.AnthropicWorkspaceID,
	}
	for _, m := range p.Models {
		pm := &gwv1.Model{
			Name: m.Name, Format: string(m.Format), Guard: m.Guard,
			Thinking: &gwv1.Thinking{
				Thinks: string(m.Thinking.Thinks), On: string(m.Thinking.On), Off: string(m.Thinking.Off),
				Display: string(m.Thinking.Display), Betas: sortedCopy(m.Thinking.Betas), UsageSplit: string(m.Thinking.UsageSplit),
			},
		}
		if m.Price != nil {
			pm.Price = &gwv1.Price{
				Input: m.Price.Input, Output: m.Price.Output, CacheRead: m.Price.CacheRead,
				CacheWrite: m.Price.CacheWrite, Reasoning: m.Price.Reasoning,
			}
			for _, t := range m.Price.Tiers {
				pm.Price.Tiers = append(pm.Price.Tiers, &gwv1.PriceTier{
					ContextOver: t.ContextOver, Input: t.Input, Output: t.Output,
					CacheRead: t.CacheRead, CacheWrite: t.CacheWrite, Reasoning: t.Reasoning,
				})
			}
			slices.SortStableFunc(pm.Price.Tiers, func(a, b *gwv1.PriceTier) int { return cmp.Compare(a.GetContextOver(), b.GetContextOver()) })
		}
		out.Models = append(out.Models, pm)
	}
	slices.SortFunc(out.Models, func(a, b *gwv1.Model) int { return cmp.Compare(a.GetName(), b.GetName()) })
	return out
}

func providerFromProto(p *gwv1.Provider) gateway.Provider {
	out := gateway.Provider{
		Org: p.GetOrg(), Name: p.GetName(), Type: p.GetType(), BaseURL: p.GetBaseUrl(),
		APIKeyFile: p.GetApiKeyFile(), AnthropicWorkspaceID: p.GetAnthropicWorkspaceId(),
	}
	for _, m := range p.GetModels() {
		t := m.GetThinking()
		gm := gateway.Model{
			Name: m.GetName(), Format: modelformat.Format(m.GetFormat()), Guard: m.GetGuard(),
			Thinking: thinking.Capability{
				Thinks: thinking.Thinks(t.GetThinks()), On: thinking.Mode(t.GetOn()), Off: thinking.Mode(t.GetOff()),
				Display: thinking.Display(t.GetDisplay()), Betas: slices.Clone(t.GetBetas()), UsageSplit: thinking.UsageSplit(t.GetUsageSplit()),
			},
		}
		if pr := m.GetPrice(); pr != nil {
			gm.Price = &gateway.Price{
				Input: pr.GetInput(), Output: pr.GetOutput(), CacheRead: pr.GetCacheRead(),
				CacheWrite: pr.GetCacheWrite(), Reasoning: pr.GetReasoning(),
			}
			for _, pt := range pr.GetTiers() {
				gm.Price.Tiers = append(gm.Price.Tiers, gateway.PriceTier{
					ContextOver: pt.GetContextOver(), Input: pt.GetInput(), Output: pt.GetOutput(),
					CacheRead: pt.GetCacheRead(), CacheWrite: pt.GetCacheWrite(), Reasoning: pt.GetReasoning(),
				})
			}
		}
		out.Models = append(out.Models, gm)
	}
	return out
}

func mcpToProto(m gateway.MCPState) *gwv1.MCPState {
	out := &gwv1.MCPState{}
	for _, t := range m.MCP {
		out.Targets = append(out.Targets, &gwv1.MCPTarget{
			Name: t.Name, Url: t.URL, Sse: t.SSE, Org: t.Org,
			CredentialHeader: t.CredentialHeader, CredentialPrefix: t.CredentialPrefix,
			// The path the credential is mounted at, not the credential.
			CredentialFile: t.CredentialFile,
			// The path of the target's public CA bundle.
			CaFile: t.CAFile, InsecureSkipVerify: t.InsecureSkipVerify,
			// The built-in target: the paths of its key and credentials, and the pin of each card.
			Builtin: t.Builtin, HandleKeyFile: t.HandleKeyFile, RemoteAgents: remoteAgentsToProto(t.RemoteAgents), Ask: t.Ask,
			// The IDs of the org's server, which name its sign-in (ADR 0096 A1.5).
			OrgId: t.OrgID, ServerId: t.ServerID, Passport: t.Passport,
		})
	}
	slices.SortFunc(out.Targets, func(a, b *gwv1.MCPTarget) int {
		return cmp.Or(cmp.Compare(a.GetOrg(), b.GetOrg()), cmp.Compare(a.GetName(), b.GetName()))
	})
	for _, a := range sortedAgents(m.Tools) {
		at := &gwv1.AgentTools{Agent: agentToProto(a)}
		for _, g := range m.Tools[a] {
			at.Grants = append(at.Grants, &gwv1.ToolGrant{Target: g.Target, Tools: sortedCopy(g.Tools), All: g.All})
		}
		slices.SortStableFunc(at.Grants, func(x, y *gwv1.ToolGrant) int {
			return cmp.Or(cmp.Compare(x.GetTarget(), y.GetTarget()), slices.Compare(x.GetTools(), y.GetTools()), cmp.Compare(boolInt(x.GetAll()), boolInt(y.GetAll())))
		})
		out.Tools = append(out.Tools, at)
	}
	for _, a := range sortedAgents(m.Progressive) {
		if m.Progressive[a] {
			out.Progressive = append(out.Progressive, agentToProto(a))
		}
	}
	return out
}

func remoteAgentsToProto(rs []gateway.MCPRemoteAgent) []*gwv1.RemoteAgent {
	var out []*gwv1.RemoteAgent
	for _, r := range rs {
		out = append(out, &gwv1.RemoteAgent{
			Name: r.Name, Id: r.ID, CardUrl: r.CardURL,
			CredentialHeader: r.CredentialHeader, CredentialPrefix: r.CredentialPrefix,
			// The path the credential is mounted at, not the credential.
			CredentialFile: r.CredentialFile,
			CaFile:         r.CAFile, InsecureSkipVerify: r.InsecureSkipVerify, CardHash: r.CardHash, Agents: sortedCopy(r.Agents),
		})
	}
	slices.SortFunc(out, func(a, b *gwv1.RemoteAgent) int { return cmp.Compare(a.GetName(), b.GetName()) })
	return out
}

func remoteAgentsFromProto(rs []*gwv1.RemoteAgent) []gateway.MCPRemoteAgent {
	var out []gateway.MCPRemoteAgent
	for _, r := range rs {
		out = append(out, gateway.MCPRemoteAgent{
			Name: r.GetName(), ID: r.GetId(), CardURL: r.GetCardUrl(),
			CredentialHeader: r.GetCredentialHeader(), CredentialPrefix: r.GetCredentialPrefix(), CredentialFile: r.GetCredentialFile(),
			CAFile: r.GetCaFile(), InsecureSkipVerify: r.GetInsecureSkipVerify(), CardHash: r.GetCardHash(), Agents: slices.Clone(r.GetAgents()),
		})
	}
	return out
}

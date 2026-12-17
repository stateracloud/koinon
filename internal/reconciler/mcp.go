// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpcredfile"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/reconciler/gatewayplan"
)

// Remote MCP servers (plan item MC1, ADR 0057). Each enabled server of an org becomes a gateway
// target "<org slug>-<server>", visible to that org's keys only. A server's credential reaches the
// gateway as a file in the MCP credentials Secret, named
// "mcpv2-<org ID>-<server ID>-<first 8 hex of the SHA-256 of the envelope>" (mcpcredfile.SealedName). The file
// holds the stored envelope v2 as it is: the reconciler copies ciphertext and never opens it, and only
// koinon-gateway holds the key (ADR 0097 decision 12). The settle logic is the provider keys': the target is not
// served until kubelet has propagated the file, and a changed credential keeps the previous file in use meanwhile.
//
// Agents get the tools of the servers they are allowed (agent_mcp_servers), by tier: tools in the
// auto tier on the server's own target; tools in the ask tier on a second target,
// "<org slug>-<server>-ask", that points at koinon-api's approval-gated tool proxy
// (internal/mcpask); tools in the never tier on none. An unhealthy server's tools are left out of
// every agent's grants, while its target stays so the prober can see it recover.

// servedMCP is what a pass renders for MCP servers.
type servedMCP struct {
	servers []gatewayplan.MCPServer
	files   map[string][]byte
	bytes   int // bytes of CA bundles in files, against mcpservers.MaxGlobalCABundleBytes
	// notServed holds each enabled server that was left out, with the reason. recordNotServed writes the reason to
	// the server's health, so the API and the UI show it and the agent notices name it (#1594).
	notServed []notServedMCP
}

type notServedMCP struct {
	org    pgtype.UUID
	server pgtype.UUID
	name   string
	reason string
}

// loadMCP reads every org's enabled servers and their tools. A server that cannot be served (its URL
// breaks the policy, its credential is not a sealed v2 envelope, its credential header or prefix holds a '$'
// (#668), its target name clashes with another org's) is left out and reported, so one broken entry
// does not stop the others. A database error aborts the pass.
func (r *Reconciler) loadMCP(ctx context.Context, orgs []store.ListOrgsToReconcileRow) (servedMCP, []error, error) {
	out := servedMCP{files: map[string][]byte{}}
	var errs []error
	owner := map[string]string{}
	var cur pgtype.UUID
	// refuse leaves a server out: it reports the error and keeps the reason for the server's health.
	refuse := func(orgSlug, name string, id pgtype.UUID, format string, args ...any) {
		why := fmt.Errorf(format, args...)
		errs = append(errs, fmt.Errorf("MCP server %s/%s not served: %w", orgSlug, name, why))
		out.notServed = append(out.notServed, notServedMCP{org: cur, server: id, name: name, reason: mcpservers.NotServedReason(why.Error())})
	}
	for _, org := range orgs {
		cur = org.ID
		orgBytes := 0
		rows, err := r.q.ListServedMCPServers(ctx, org.ID)
		if err != nil {
			return out, errs, fmt.Errorf("reconciler: list MCP servers of org %s: %w", org.Slug, err)
		}
		for _, row := range rows {
			name := mcpservers.TargetName(org.Slug, row.Name)
			ask := mcpservers.AskTargetName(org.Slug, row.Name)
			if other, ok := owner[name]; ok {
				refuse(org.Slug, row.Name, row.ID, "its gateway target %q is also the target of %s", name, other)
				continue
			}
			if other, ok := owner[ask]; ok {
				refuse(org.Slug, row.Name, row.ID, "its approval target %q is also the target of %s", ask, other)
				continue
			}
			if err := r.cfg.URLPolicy.CheckStrict(ctx, row.Url); err != nil {
				refuse(org.Slug, row.Name, row.ID, "%w", err)
				continue
			}
			if row.CredentialHeader.Valid && !gateway.CredentialSafeURL(row.Url) {
				refuse(org.Slug, row.Name, row.ID, "it has a credential and its URL is not https")
				continue
			}
			s := gatewayplan.MCPServer{
				Org: gatewayplan.Org{ID: org.ID, Slug: org.Slug}, ID: row.ID, Name: row.Name, URL: row.Url,
				SSE: row.Transport == store.McpTransportSse, Unhealthy: row.Health == store.McpHealthUnhealthy,
				InsecureSkipVerify: row.InsecureSkipVerify, Passport: row.Passport,
			}
			// Every check runs before any file is written: a server that is left out must leave no
			// credential (or CA bundle) in the Secret.
			var credential []byte
			if len(row.Credential) > 0 {
				if err := mcpservers.CheckCredentialLoader(row.CredentialHeader.String, row.CredentialPrefix); err != nil {
					refuse(org.Slug, row.Name, row.ID, "%w", err)
					continue
				}
				// Ciphertext only (ADR 0097 decision 12): the reconciler copies the stored bytes and never opens them.
				// Only the gateway holds the key. The check reads the envelope's fields and no key. A v1 value (from
				// before the move of 12.5) is refused with the command that moves it; nothing here can open it.
				if _, err := mcpservers.ParseSealedCredential(row.Credential); err != nil {
					refuse(org.Slug, row.Name, row.ID, "%w", err)
					continue
				}
				credential = row.Credential
				s.File = mcpcredfile.SealedName(org.ID, row.ID, row.Credential)
				s.CredentialHeader, s.CredentialPrefix = row.CredentialHeader.String, row.CredentialPrefix
			}
			if row.CaBundle != "" || row.InsecureSkipVerify {
				if err := mcpservers.ValidateTLSTrust(row.Url, row.CaBundle, row.InsecureSkipVerify); err != nil {
					refuse(org.Slug, row.Name, row.ID, "%w", err)
					continue
				}
			}
			if row.CaBundle != "" {
				// The bundle is public: it goes in the same Secret as a credential file, named by its
				// content, so a changed bundle is a new file and settles like a new credential.
				if orgBytes+len(row.CaBundle) > mcpservers.MaxOrgCABundleBytes {
					refuse(org.Slug, row.Name, row.ID, "the CA bundles of the org's servers are over %d KiB in total", mcpservers.MaxOrgCABundleBytes>>10)
					continue
				}
				if out.bytes+len(row.CaBundle) > mcpservers.MaxGlobalCABundleBytes {
					refuse(org.Slug, row.Name, row.ID, "the CA bundles of all servers are over %d KiB in total", mcpservers.MaxGlobalCABundleBytes>>10)
					continue
				}
				sum := sha256.Sum256([]byte(row.CaBundle))
				s.CAFile = "mcpca-" + execution.UUIDString(row.ID.Bytes) + "-" + hex.EncodeToString(sum[:4])
			}
			if s.File != "" {
				out.files[s.File] = credential
			}
			if s.CAFile != "" {
				out.files[s.CAFile] = []byte(row.CaBundle)
				out.bytes += len(row.CaBundle)
				orgBytes += len(row.CaBundle)
			}
			tools, err := r.q.ListMCPToolsOfServer(ctx, store.ListMCPToolsOfServerParams{OrgID: org.ID, ServerID: row.ID})
			if err != nil {
				return out, errs, fmt.Errorf("reconciler: list tools of MCP server %s/%s: %w", org.Slug, row.Name, err)
			}
			for _, t := range tools {
				s.Tools = append(s.Tools, gatewayplan.MCPTool{Name: t.Name, Present: t.Present, Tier: planTier(t.Tier)})
			}
			owner[name], owner[ask] = org.Slug+"/"+row.Name, org.Slug+"/"+row.Name
			out.servers = append(out.servers, s)
		}
	}
	if len(out.files) > 0 && r.cfg.ProviderKeys == nil && r.cfg.MCPKeys == nil {
		return out, errs, errors.New("reconciler: MCP servers have credentials but no key store is configured")
	}
	return out, errs, nil
}

// legacySeen is what the Puts of one pass read of each key store (slotProviders, slotMCP): whether a Put read
// the store, and whether it then held a plaintext MCP credential file of an earlier release.
type legacySeen struct {
	read, legacy [2]bool
}

// note records the names a Put of the store in slot found there.
func (s *legacySeen) note(slot int, present map[string]bool) {
	s.read[slot] = true
	for name := range present {
		if mcpcredfile.IsLegacyPlain(name) {
			s.legacy[slot] = true
			return
		}
	}
}

// dropLegacyPlain removes the plaintext MCP credential files ("mcp-...") that a release before ADR 0097
// decision 12 slice 5 wrote (12.5 step 3). This release never writes or names one, and the caller runs it only
// once every live gateway copy acked the pass's revision, so no copy uses one. So they go even in a pass with
// errors, which holds the ordinary prune back: a refused server elsewhere must not keep a plaintext
// credential in a Secret, and so in etcd. The provider keys Secret is cleaned too: releases before #278 S4b
// put the MCP files there.
//
// It runs in every acked pass, as a file can come back after a sweep (an old leader's Put still in flight).
// It adds no read where the pass's Put already read the store: there it drops only when that Put found a
// plaintext file. A store that no Put of the pass read is read here.
func (r *Reconciler) dropLegacyPlain(ctx context.Context, seen legacySeen) error {
	var errs []error
	for slot, st := range [2]ProviderKeyStore{slotProviders: r.cfg.ProviderKeys, slotMCP: r.cfg.MCPKeys} {
		if st == nil || (seen.read[slot] && !seen.legacy[slot]) {
			continue
		}
		n, err := st.Drop(ctx, mcpcredfile.IsLegacyPlain)
		if err != nil {
			errs = append(errs, fmt.Errorf("reconciler: remove the plaintext MCP credential files of an earlier release: %w", err))
			continue
		}
		if n > 0 {
			r.log.Info("removed the plaintext MCP credential files of an earlier release", "files", n)
		}
	}
	return errors.Join(errs...)
}

// recordMCPNotServed writes the reason of every server left out of the pass to its health (#1594). A failed write is
// logged and retried by the next pass.
func (r *Reconciler) recordMCPNotServed(ctx context.Context, list []notServedMCP) {
	for _, n := range list {
		changed, err := r.q.RecordMCPServerNotServed(ctx, store.RecordMCPServerNotServedParams{OrgID: n.org, ID: n.server, Reason: n.reason})
		if err != nil {
			r.log.Warn("record why an MCP server is not served", "server", execution.UUIDString(n.server.Bytes), "err", err)
			continue
		}
		if changed == 0 {
			continue
		}
		// The query writes only when the health or the reason is new, so the event is one per change, as for a probe.
		if err := audit.RecordAfter(ctx, r.db, audit.Event{
			Org: n.org, Actor: audit.System("koinon-reconciler:mcp-sync"), Action: "mcp_server.health", TargetKind: "mcp_server", TargetID: execution.UUIDString(n.server.Bytes),
			After: map[string]any{"name": n.name, "health": string(store.McpHealthUnhealthy), "reason": n.reason},
		}); err != nil {
			r.log.Warn("record the audit event of an MCP server that is not served", "server", execution.UUIDString(n.server.Bytes), "err", err)
		}
	}
}

// planTier maps a tool's stored tier.
func planTier(t store.McpTier) gatewayplan.Tier {
	switch t {
	case store.McpTierAuto:
		return gatewayplan.TierAuto
	case store.McpTierAsk:
		return gatewayplan.TierAsk
	default:
		return gatewayplan.TierNever
	}
}

// mcpAllowances reads the active agents' MCP allowlists of one org.
func (r *Reconciler) mcpAllowances(ctx context.Context, org pgtype.UUID) (map[pgtype.UUID][]gatewayplan.Allowed, error) {
	rows, err := r.q.ListAgentMCPServers(ctx, org)
	if err != nil {
		return nil, fmt.Errorf("reconciler: list MCP allowlists of org %s: %w", execution.UUIDString(org.Bytes), err)
	}
	out := map[pgtype.UUID][]gatewayplan.Allowed{}
	for _, row := range rows {
		a := gatewayplan.Allowed{Server: row.ServerID}
		if row.Tools != nil {
			a.Tools = slices.Clone(row.Tools)
		}
		out[row.AgentID] = append(out[row.AgentID], a)
	}
	return out, nil
}

// systemKey returns the org's key for a system principal of Koinon's own (the MCP executor, the model
// check), issuing it on first use and keeping it in the Secret name, which koinon-api reads.
func (r *Reconciler) systemKey(ctx context.Context, name string, org pgtype.UUID, ref gateway.AgentRef) (gateway.Key, error) {
	sec, found, err := r.secrets.Get(ctx, name)
	if err != nil {
		return gateway.Key{}, err
	}
	if found && sec.KeyID != "" && gateway.HashKey(sec.Material) == sec.KeyHash {
		return gateway.Key{ID: sec.KeyID, Agent: ref, Hash: sec.KeyHash}, nil
	}
	k, err := r.gw.IssueKey(ctx, ref)
	if err != nil {
		return gateway.Key{}, fmt.Errorf("issue the key of %s: %w", ref, err)
	}
	if err := r.secrets.Put(ctx, KeySecret{
		Name: name, KeyID: k.ID, KeyHash: k.Hash, Material: k.Material, Labels: ownerLabels(org, pgtype.UUID{}),
	}); err != nil {
		return gateway.Key{}, err
	}
	return k.Key, nil
}

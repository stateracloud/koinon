// SPDX-License-Identifier: Apache-2.0

package orgsettings

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
)

// The fetch hosts that a person declares for an agent (issue #1894, ADR 0091 amendment 2026-12-14).
// They live in the agent's versioned config (package agentconfig) and take effect when an admin or
// owner activates that version. In a session of that agent that holds both legs, a fetch to one of
// them does not need the both-legs approval. The text match and the byte count still apply: they
// get less trust than the org's fetch-trusted list, whose hosts make a fetch internal. An org can
// forbid them; the leak guard then ignores them.

// MaxAgentFetchHosts is the most fetch hosts one agent version declares.
const MaxAgentFetchHosts = 32

// FetchHostList is a list of stored fetch-trusted entries (NormalizeTrustedEntry): exact hosts and
// "*." entries.
type FetchHostList []string

// TrustsHost reports whether an entry of l trusts host, by the rules of LeakGuard.TrustsHost.
func (l FetchHostList) TrustsHost(host string) bool {
	h, err := NormalizeHost(host)
	if err != nil {
		return false
	}
	for _, t := range l {
		if strings.HasPrefix(t, "*") {
			// Only a "*." entry matches by suffix. rest is ".example.com": the dot keeps the match to
			// whole labels, and the length test keeps the apex out. Any other entry that starts with
			// "*" matches no host.
			rest, ok := strings.CutPrefix(t, "*.")
			if ok && rest != "" && len(h) > len(rest)+1 && strings.HasSuffix(h, "."+rest) {
				return true
			}
			continue
		}
		if t == h {
			return true
		}
	}
	return false
}

// NormalizeAgentFetchHosts returns the stored form of an agent's fetch hosts: each entry as
// NormalizeTrustedEntry gives it, sorted, without repeats. An entry that the org's list refuses is
// refused, with its position (from 1) in the message. More than MaxAgentFetchHosts entries are
// refused.
func NormalizeAgentFetchHosts(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	for i, e := range raw {
		h, err := NormalizeTrustedEntry(e)
		if err != nil {
			var invalid *InvalidError
			if errors.As(err, &invalid) {
				return nil, &InvalidError{Msg: fmt.Sprintf("fetch host %d %q: %s", i+1, strings.TrimSpace(e), invalid.Msg)}
			}
			return nil, err
		}
		out = append(out, h)
	}
	if len(out) == 0 {
		return nil, nil
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > MaxAgentFetchHosts {
		return nil, &InvalidError{Msg: fmt.Sprintf("an agent declares at most %d fetch hosts", MaxAgentFetchHosts)}
	}
	return out, nil
}

// ForbidAgentFetchHosts reports whether the org forbids per-agent fetch hosts. It reads through q,
// so a caller in a transaction sees the value of that transaction.
func ForbidAgentFetchHosts(ctx context.Context, q *store.Queries, org pgtype.UUID) (bool, error) {
	st, err := Get(ctx, q, org, Defaults())
	if err != nil {
		return false, err
	}
	return st.ForbidAgentFetchHosts, nil
}

// ForbidAgentFetchHosts returns the org's setting.
func (s *Service) ForbidAgentFetchHosts(ctx context.Context, org pgtype.UUID) (bool, error) {
	return ForbidAgentFetchHosts(ctx, store.New(s.pool), org)
}

// SetForbidAgentFetchHosts turns the setting on or off. A change is audited as
// org.forbid_agent_fetch_hosts.set; setting the current value again records nothing.
func (s *Service) SetForbidAgentFetchHosts(ctx context.Context, org pgtype.UUID, actor audit.Actor, on bool) error {
	return s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		before, err := ForbidAgentFetchHosts(ctx, q, org)
		if err != nil {
			return err
		}
		if err := q.SetOrgForbidAgentFetchHosts(ctx, store.SetOrgForbidAgentFetchHostsParams{OrgID: org, ForbidAgentFetchHosts: on}); err != nil {
			return err
		}
		if before == on {
			return nil
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "org.forbid_agent_fetch_hosts.set", TargetKind: "org", TargetID: org.String(),
			Before: map[string]any{"on": before}, After: map[string]any{"on": on},
		})
		return nil
	})
}

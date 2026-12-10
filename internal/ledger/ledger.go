// SPDX-License-Identifier: Apache-2.0

// Package ledger is Koinon's minimal spend ledger (plan item L1; ADRs 0041,
// 0049).
//
//   - Ingestion: a gateway driver yields Koinon usage records ([Entry], ADR 0097 decision 3):
//     the gateway key, its agent and run, a per-request id, the model and token counts in disjoint
//     buckets; it carries no cost. Package usagewire receives koinon-gateway's
//     records over OTLP/HTTP and maps them; the ledger knows no gateway's field names.
//     [Ingester] attributes a record to the run its per-run key names (ADR 0073 decision 7), or,
//     for a record with no run, to the agent's run at the record's time ([RunGrace]), and writes
//     one spend_entries row, idempotent on the request id.
//   - Run limits (ADR 0081): a recorded request adds its tokens to the run's reported total
//     (tokens are reported, not enforced), and every recorded or settled entry of a run is
//     followed by scheduler.CheckRunLimits, which cancels the run at its model-request or spend
//     limit after the agent's, org's and platform's budgets were checked ([enforce]).
//   - Cost truth (plan item PV2): the ledger recomputes each request's cost from the raw
//     usage and the dated price ([prices.Resolver.Find]; the one place that prices a usage, #373) and records the price version it used.
//     That cost is the only one: it counts for limits and reports. Usage a provider did not
//     report is estimated (package estimate), marked, and counted toward limits.
//   - Budgets (plan item BG1, package budget): an agent's daily limit, the org's monthly cap
//     and the platform ceiling. koinon-reconciler pushes the smallest remaining amount to
//     the gateway as the key's budget, net of the spend already recorded ([AgentLimit]), so a
//     budget counter the gateway lost (pod replacement, key rotation) cannot hand out the
//     full limit again. When recorded spend reaches a limit, the ingester cancels the run
//     (every open run of the org for an org-wide limit) with a task event naming the limit.
//
// Unpriced models are not served at all (koinon-gateway serves only priced
// models), so every charged request has a cost. A record that still arrives
// without one (the model, its provider or its price changed before the ingest)
// is charged the price of its time, or else the fallback price for unpriced
// models, and flagged (ADR 0056, amendment of 2026-12-10). Only a stored price
// that cannot be used leaves an entry with priced = false, flagged price_error.
package ledger

import (
	"time"

	"github.com/stateracloud/koinon/internal/budget"
	"github.com/stateracloud/koinon/internal/gateway"
)

// Window is the agent spend-limit window: the UTC day (the gateway aligns 24h budget windows
// to the Unix epoch, so it starts at midnight UTC and the ledger uses the same boundaries).
const Window = budget.DayWindow

// InFlightAfterEnd bounds how long after its run ended a request of the run still completes: a
// response in flight when a run limit or a person canceled the run. agentd closes the harness at
// the end, so the client goes away and the gateway ends the request soon after.
const InFlightAfterEnd = time.Minute

// RunGrace is the time window of a usage record that names no run: the record is attributed to the
// agent's run at its time, or to a run that ended at most RunGrace before. A record of a per-run key
// names its run and uses no window (ADR 0073 decision 7).
//
// Records with no run stay after the upgrade to per-run keys: a request of an actor bound to no run
// (the binding ends with the run, so the last requests of a canceled run use the agent's key, and
// RunGrace still gives them to that run), a request that falls back to the agent's key because the
// State holds no key of the actor's run (run_key_missing), a request of Koinon's own callers on the
// agent's key, and, during an upgrade, a request that an older koinon-gateway copy serves. RunGrace
// stays for these records; #1758 decides when and how it goes.
const RunGrace = InFlightAfterEnd

// IngestLag bounds how long the usage record of a request takes to reach the ledger: the gateway
// exports in batches (koinon-gateway every second, and the receiver's own batching adds seconds). The ingest-lag histogram (koinon_api_ledger_ingest_lag_seconds) shows
// the real figure; the buckets up to one minute hold the normal case.
const IngestLag = 30 * time.Second

// CostSettledAfter is how long after a run ended its cost can still grow (issue #1059): a request
// in flight at the end completes up to InFlightAfterEnd later and still belongs to the run, and its
// record needs up to IngestLag to arrive. After this time, and with no request that waits for its
// provider's bill, the cost of the run is settled (Cost.settled).
const CostSettledAfter = InFlightAfterEnd + IngestLag

// CostSettled reports whether the cost of a run is final: the run ended at least CostSettledAfter
// before now and no request of it is provisional. A run that has not ended is never settled.
func CostSettled(finishedAt *time.Time, provisional int64, now time.Time) bool {
	return finishedAt != nil && provisional == 0 && !now.Before(finishedAt.Add(CostSettledAfter))
}

// WindowStart returns the start of the window containing t.
func WindowStart(t time.Time) time.Time { return budget.DayStart(t) }

// Entry is one request as the ledger records it: the Koinon usage record a gateway driver yields
// (ADR 0097 decision 3). The ledger never reads a gateway's own fields.
type Entry = gateway.UsageRecord

// CheckRecord reports why a usage record cannot be recorded: the reject kind (a Reject* constant, the
// metric label) and a message for the exporter. It returns "" for a valid record. A driver calls it
// after mapping, so every driver is held to the same rules.
func CheckRecord(r Entry) (kind, reason string) {
	switch {
	case r.RequestID == "" || len(r.RequestID) > 128:
		return RejectInvalidReq, "missing or invalid request ID"
	case r.KeyID == "":
		return RejectMissingKey, "missing key ID"
	case r.InputTokens < 0 || r.OutputTokens < 0 || r.CacheReadTokens < 0 || r.CacheWriteTokens < 0 || r.ReasoningTokens < 0:
		return RejectNegativeToken, "negative token counts"
	}
	return "", ""
}

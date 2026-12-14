// SPDX-License-Identifier: Apache-2.0

// Package spendsum reads the spend sums that the budget checks use: an agent's spend since a time, an org's,
// the system key's, and a run's usage. Outside a batch each read is one query. Inside a batch of the ledger's
// ingest (#1877), the first read of a sum is one query, and the ingest adds each later entry of the batch to the
// sums it has read ([Batch.Add]), so the per-entry budget check reads the same figure without a query that
// reads the whole window again.
//
// The run's usage is exact in a batch: the ingest holds the run's row lock for the whole transaction, so no
// other writer adds an entry of the run. The agent's, org's and system key's sums miss what other transactions
// commit while the batch runs. Without a batch they already miss what others have not yet committed. The ledger
// stop is the backstop of the gateway key limit (ADR 0132), so it can come at most about one batch later under
// concurrent load.
package spendsum

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/money"
)

type ctxKey struct{}

// With returns ctx carrying b: the sums read with it are b's.
func With(ctx context.Context, b *Batch) context.Context { return context.WithValue(ctx, ctxKey{}, b) }

func from(ctx context.Context) *Batch {
	b, _ := ctx.Value(ctxKey{}).(*Batch)
	return b
}

type agentKey struct {
	org, agent pgtype.UUID
	since      time.Time
}

type orgKey struct {
	org   pgtype.UUID
	since time.Time
}

type runKey struct{ org, run pgtype.UUID }

// Batch holds the sums read in one transaction of the ledger's ingest. The zero value is not ready: use
// [NewBatch]. A Batch is used by one goroutine.
type Batch struct {
	agent  map[agentKey]money.USD
	org    map[orgKey]money.USD
	system map[orgKey]money.USD
	run    map[runKey]store.GetRunUsageRow
}

// NewBatch returns an empty Batch.
func NewBatch() *Batch {
	return &Batch{
		agent: map[agentKey]money.USD{}, org: map[orgKey]money.USD{}, system: map[orgKey]money.USD{},
		run: map[runKey]store.GetRunUsageRow{},
	}
}

// Entry is what one new ledger entry adds to the sums.
type Entry struct {
	Org, Agent, Run pgtype.UUID
	// System is an entry of the org's system key: it has no agent and no run.
	System bool
	At     time.Time
	Cost   money.USD
	// Reserve is the provisional reserve of the entry (zero when final).
	Reserve money.USD
	// The tokens as the entry records them: input includes the cache parts.
	Input, Output, CacheRead, CacheWrite, Reasoning int64
	Estimated                                       bool
}

// Add adds e to each sum of b whose window holds it. The ingest calls it after it writes e and before it checks
// e's budgets. A sum that b has not read yet is not changed: its first read sees e in the table.
func (b *Batch) Add(e Entry) {
	if b == nil {
		return
	}
	for k, v := range b.org {
		if k.org == e.Org && !e.At.Before(k.since) {
			b.org[k] = v + e.Cost
		}
	}
	if e.System {
		for k, v := range b.system {
			if k.org == e.Org && !e.At.Before(k.since) {
				b.system[k] = v + e.Cost
			}
		}
		return
	}
	for k, v := range b.agent {
		if k.org == e.Org && k.agent == e.Agent && !e.At.Before(k.since) {
			b.agent[k] = v + e.Cost
		}
	}
	if !e.Run.Valid {
		return
	}
	k := runKey{e.Org, e.Run}
	u, ok := b.run[k]
	if !ok {
		return
	}
	u.Requests++
	u.CostUsd = add(u.CostUsd, e.Cost)
	u.ReserveUsd = add(u.ReserveUsd, e.Reserve)
	u.InputTokens += e.Input
	u.OutputTokens += e.Output
	u.CacheReadTokens += e.CacheRead
	u.CacheWriteTokens += e.CacheWrite
	u.ReasoningTokens += e.Reasoning
	if e.Estimated {
		u.EstimatedRequests++
	}
	b.run[k] = u
}

// add adds d to the numeric text s. A text that does not parse stays as it is: the reader then fails on it, as
// it would on the query's own figure.
func add(s string, d money.USD) string {
	v, err := money.ParseNumeric(s)
	if err != nil {
		return s
	}
	return (v + d).Numeric()
}

// AgentSince is the agent's recorded spend since since (store.GetAgentSpendSince).
func AgentSince(ctx context.Context, q *store.Queries, org, agent pgtype.UUID, since time.Time) (money.USD, error) {
	b := from(ctx)
	k := agentKey{org, agent, since}
	if b != nil {
		if v, ok := b.agent[k]; ok {
			return v, nil
		}
	}
	s, err := q.GetAgentSpendSince(ctx, store.GetAgentSpendSinceParams{OrgID: org, AgentID: agent, Since: ts(since)})
	if err != nil {
		return 0, err
	}
	v, err := money.ParseNumeric(s)
	if err == nil && b != nil {
		b.agent[k] = v
	}
	return v, err
}

// OrgSince is the org's recorded spend since since (store.GetOrgSpendSince).
func OrgSince(ctx context.Context, q *store.Queries, org pgtype.UUID, since time.Time) (money.USD, error) {
	b := from(ctx)
	k := orgKey{org, since}
	if b != nil {
		if v, ok := b.org[k]; ok {
			return v, nil
		}
	}
	s, err := q.GetOrgSpendSince(ctx, store.GetOrgSpendSinceParams{OrgID: org, Since: ts(since)})
	if err != nil {
		return 0, err
	}
	v, err := money.ParseNumeric(s)
	if err == nil && b != nil {
		b.org[k] = v
	}
	return v, err
}

// SystemSince is the spend of the org's system key since since (store.GetSystemSpendSince).
func SystemSince(ctx context.Context, q *store.Queries, org pgtype.UUID, since time.Time) (money.USD, error) {
	b := from(ctx)
	k := orgKey{org, since}
	if b != nil {
		if v, ok := b.system[k]; ok {
			return v, nil
		}
	}
	s, err := q.GetSystemSpendSince(ctx, store.GetSystemSpendSinceParams{OrgID: org, Since: ts(since)})
	if err != nil {
		return 0, err
	}
	v, err := money.ParseNumeric(s)
	if err == nil && b != nil {
		b.system[k] = v
	}
	return v, err
}

// RunUsage is what the run has used (store.GetRunUsage).
func RunUsage(ctx context.Context, q *store.Queries, org, run pgtype.UUID) (store.GetRunUsageRow, error) {
	b := from(ctx)
	k := runKey{org, run}
	if b != nil {
		if u, ok := b.run[k]; ok {
			return u, nil
		}
	}
	u, err := q.GetRunUsage(ctx, store.GetRunUsageParams{OrgID: org, RunID: run})
	if err == nil && b != nil {
		b.run[k] = u
	}
	return u, err
}

func ts(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

// AddTo adds e to the Batch that ctx carries, if any ([Batch.Add]).
func AddTo(ctx context.Context, e Entry) { from(ctx).Add(e) }

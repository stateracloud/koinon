// SPDX-License-Identifier: Apache-2.0

package ledger

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
)

// batchCache is the state of one batch transaction of [Ingester.Ingest] (#1877): the transaction, and the orgs
// and agents it has read. An org or an agent does not change in a way the ingest reads while one batch runs, so
// one read of each is enough. The run of an entry is read again for each entry: an earlier entry of the batch
// can cancel it.
type batchCache struct {
	tx     pgx.Tx
	q      *store.Queries
	orgs   map[string]orgLookup
	agents map[[2]pgtype.UUID]agentLookup
}

type orgLookup struct {
	org store.Org
	err error
}

type agentLookup struct {
	agent store.Agent
	err   error
}

func newBatchCache(tx pgx.Tx) *batchCache {
	return &batchCache{tx: tx, q: store.New(tx), orgs: map[string]orgLookup{}, agents: map[[2]pgtype.UUID]agentLookup{}}
}

// org is the org of slug, or errUnattributed when there is none.
func (c *batchCache) org(ctx context.Context, slug string) (store.Org, error) {
	if l, ok := c.orgs[slug]; ok {
		return l.org, l.err
	}
	o, err := c.q.GetOrgBySlug(ctx, slug)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errUnattributed
	}
	if err == nil || errors.Is(err, errUnattributed) {
		c.orgs[slug] = orgLookup{o, err}
	}
	return o, err
}

// agent is the org's agent id, or errUnattributed when there is none.
func (c *batchCache) agent(ctx context.Context, org, id pgtype.UUID) (store.Agent, error) {
	k := [2]pgtype.UUID{org, id}
	if l, ok := c.agents[k]; ok {
		return l.agent, l.err
	}
	a, err := c.q.GetAgent(ctx, store.GetAgentParams{OrgID: org, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		err = errUnattributed
	}
	if err == nil || errors.Is(err, errUnattributed) {
		c.agents[k] = agentLookup{a, err}
	}
	return a, err
}

// lockRuns locks the rows of the runs that the batch's entries name, in one order: by org, then by run. Each
// entry locks its run again (LockRun), which then waits for nothing. Without one order, two batches that hold
// entries of the same runs in other orders could each hold a run that the other waits for. A run that does not
// exist, or is of an org that does not exist, is skipped: its entry gets no run or is unattributed, as alone.
func (c *batchCache) lockRuns(ctx context.Context, entries []Entry) error {
	type key struct{ org, run pgtype.UUID }
	var keys []key
	seen := map[key]bool{}
	for _, e := range entries {
		if e.Run == "" {
			continue
		}
		var run pgtype.UUID
		if err := run.Scan(e.Run); err != nil {
			continue
		}
		o, err := c.org(ctx, e.Agent.Org)
		if errors.Is(err, errUnattributed) {
			continue
		} else if err != nil {
			return err
		}
		k := key{o.ID, run}
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b key) int {
		return cmp.Or(cmp.Compare(a.org.String(), b.org.String()), cmp.Compare(a.run.String(), b.run.String()))
	})
	for _, k := range keys {
		if _, err := c.q.LockRun(ctx, store.LockRunParams{OrgID: k.org, ID: k.run}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("lock the runs of the batch: %w", err)
		}
	}
	return nil
}

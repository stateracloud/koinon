// SPDX-License-Identifier: Apache-2.0

// Package pgrecords keeps the per-run idempotency records of MCP writes in Postgres (issue #1899), in the table
// mcp_write_records, which all gateway copies share. A record keeps the outcome of a call, not its result: a repeat
// gets a fixed result that names the outcome.
package pgrecords

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// AfterRun is how long a record stays after its run finished, or after it started when Koinon knows no such run. A
// record of a run that has not finished stays: a parked run can resume while it is not finished, and a run can
// park more than once (each park lasts up to 7 days, internal/runoutcome). 72 hours is the longest record life of
// the prior art (the IETF Idempotency-Key draft, Stripe, AWS Powertools: 1 to 72 hours).
const AfterRun = 72 * time.Hour

// Store implements mcpgateway.Records on a pool whose role may read and write mcp_write_records.
type Store struct {
	q *store.Queries
}

var _ mcpgateway.Records = (*Store)(nil)

// New returns a Store on pool.
func New(pool *pgxpool.Pool) *Store { return &Store{q: store.New(pool)} }

// opTimeout bounds one statement.
const opTimeout = 5 * time.Second

// Begin implements mcpgateway.Records.
func (s *Store) Begin(ctx context.Context, key mcpgateway.RecordKey) (mcpgateway.RecordState, mcpgateway.Record, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	n, err := s.q.BeginMCPWriteRecord(ctx, store.BeginMCPWriteRecordParams{OrgSlug: key.Org, RunID: key.Run, CallHash: key.Call})
	if err != nil {
		return 0, mcpgateway.Record{}, time.Time{}, err
	}
	if n == 1 {
		return mcpgateway.RecordNew, mcpgateway.Record{}, time.Time{}, nil
	}
	row, err := s.q.GetMCPWriteRecord(ctx, store.GetMCPWriteRecordParams{OrgSlug: key.Org, RunID: key.Run, CallHash: key.Call})
	if errors.Is(err, pgx.ErrNoRows) {
		// Abandoned or pruned between the two statements: the next call starts it again.
		return 0, mcpgateway.Record{}, time.Time{}, errors.New("pgrecords: the record went away; try again")
	}
	if err != nil {
		return 0, mcpgateway.Record{}, time.Time{}, err
	}
	if !row.FinishedAt.Valid {
		return mcpgateway.RecordPending, mcpgateway.Record{}, row.StartedAt.Time, nil
	}
	return mcpgateway.RecordDone, mcpgateway.Record{Outcome: mcpgateway.Outcome(row.Outcome.String)}, row.StartedAt.Time, nil
}

// Finish implements mcpgateway.Records.
func (s *Store) Finish(ctx context.Context, key mcpgateway.RecordKey, rec mcpgateway.Record) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	n, err := s.q.FinishMCPWriteRecord(ctx, store.FinishMCPWriteRecordParams{
		Outcome: pgtype.Text{String: string(rec.Outcome), Valid: true}, OrgSlug: key.Org, RunID: key.Run, CallHash: key.Call,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("pgrecords: no started record to finish")
	}
	return nil
}

// Abandon implements mcpgateway.Records.
func (s *Store) Abandon(ctx context.Context, key mcpgateway.RecordKey) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	return s.q.AbandonMCPWriteRecord(ctx, store.AbandonMCPWriteRecordParams{OrgSlug: key.Org, RunID: key.Run, CallHash: key.Call})
}

// pruneBatch is the most rows one prune statement deletes, so a statement stays short.
const pruneBatch = 1000

// Prune deletes the records whose run can no longer resume (AfterRun). It returns the number of rows deleted.
func (s *Store) Prune(ctx context.Context, now time.Time) (int64, error) {
	var total int64
	for {
		sctx, cancel := context.WithTimeout(ctx, opTimeout)
		n, err := s.q.PruneMCPWriteRecords(sctx, store.PruneMCPWriteRecordsParams{
			Before: pgtype.Timestamptz{Time: now.Add(-AfterRun), Valid: true}, MaxRows: pruneBatch,
		})
		cancel()
		total += n
		if err != nil || n < pruneBatch {
			return total, err
		}
	}
}

// RunPruner prunes every interval until ctx ends. Every copy runs it: a delete of rows that another copy
// deleted already deletes nothing.
func (s *Store) RunPruner(ctx context.Context, interval time.Duration, log *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if n, err := s.Prune(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Warn("mcp write records not pruned", "error", err)
		} else if n > 0 {
			log.Info("mcp write records pruned", "rows", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

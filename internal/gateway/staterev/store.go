// SPDX-License-Identifier: Apache-2.0

package staterev

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
)

// NotifyChannel is the Postgres channel a publish notifies, with the new revision as payload (a
// number, nothing secret). The stream server of a later slice LISTENs on it; the payload is a hint,
// the table is the truth.
const NotifyChannel = "koinon_gateway_state"

// ReconcileChannel is the channel the reconciler's loop listens on (migration 00006). An ack of a revision
// wakes it, so work that waits for koinon-gateway to serve a revision (a new agent's key, the models and
// the forge credential of a pass) starts when the ack arrives, not at the next resync.
const ReconcileChannel = "koinon_reconcile"

// DefaultKeep is how many revisions the table keeps. A gateway copy needs only the latest; the rest
// is history for an operator and for the ack check of a copy that is a few revisions behind.
const DefaultKeep = 100

// MaxAge is how long a revision stays (the newest one always does). A snapshot holds org names and
// URLs, so this also bounds how long a deleted org's data stays in the table.
const MaxAge = 30 * 24 * time.Hour

// DB is what Publisher needs of the pool: a transaction. *pgxpool.Pool satisfies it.
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Publisher stores revisions of the gateway State.
type Publisher struct {
	DB DB
	// Keep is the number of revisions kept after each publish; zero means DefaultKeep.
	Keep int
}

// Published says what Publish did.
type Published struct {
	// Revision is the stored revision that now holds s: the new one, or the latest when nothing
	// changed.
	Revision int64
	// Changed is true when this call stored a new revision.
	Changed bool
	// RetentionErr is why the retention delete after the commit failed (nil when it ran). It does not fail
	// the publish; the caller logs it.
	RetentionErr error
}

// pruneLockTimeout bounds the wait of the retention delete on a row lock (a Report that acks a revision it
// deletes holds one). Retention is best effort: a skipped run is repeated by the next Publish.
const pruneLockTimeout = "1s"

// Publish stores s as the next revision and notifies, only when its snapshot differs from the latest
// stored one. The insert and the notify (delivered on commit) are one transaction. Retention runs after the
// commit in its own transaction: between the stamp of created_at and the commit there is only the insert, the
// link of the envelopes (an index join, rows of the revision only), the notify and the commit (ClockMargin),
// never a wait on the lock of a row that the retention deletes or on a key lock of an envelope insert (the
// envelopes are stored before the revision row).
func (p Publisher) Publish(ctx context.Context, s gateway.State) (Published, error) {
	return p.PublishWith(ctx, s, nil)
}

// PublishWith is Publish for a State that names sealed credentials (slice 1d of #1610): envelopes are the
// sealed envelopes of the credentials that s names, stored in the transaction of the revision, before it.
// A credential that s names and envelopes lacks must be stored already (ErrEnvelopeMissing otherwise, and no
// revision is stored). An envelope that s does not name is not stored.
func (p Publisher) PublishWith(ctx context.Context, s gateway.State, envelopes []Envelope) (Published, error) {
	pub, err := p.publish(ctx, s, envelopes)
	if err != nil {
		return Published{}, err
	}
	// A retention failure does not fail the publish: the revision is committed, and a retry would see it as
	// unchanged. Every later Publish runs retention again.
	pub.RetentionErr = p.prune(ctx)
	return pub, nil
}

func (p Publisher) publish(ctx context.Context, s gateway.State, envelopes []Envelope) (Published, error) {
	snap := Snapshot(s)
	body, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(snap)
	if err != nil {
		return Published{}, fmt.Errorf("staterev: encode the snapshot: %w", err)
	}
	// The deterministic encoding is stable within one build of the protobuf library; a library upgrade
	// can cost one extra revision, never a missed one.
	enc, err := proto.MarshalOptions{Deterministic: true}.Marshal(snap)
	if err != nil {
		return Published{}, fmt.Errorf("staterev: encode the snapshot: %w", err)
	}
	sum := sha256.Sum256(enc)
	digest := hex.EncodeToString(sum[:])
	tx, err := p.DB.Begin(ctx)
	if err != nil {
		return Published{}, fmt.Errorf("staterev: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	if err := q.LockGatewayStatePublish(ctx); err != nil {
		return Published{}, fmt.Errorf("staterev: lock: %w", err)
	}
	latest, err := q.GetLatestGatewayStateRevision(ctx)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return Published{}, fmt.Errorf("staterev: read the latest revision: %w", err)
	default:
		if latest.Digest == digest {
			// Unchanged: no new revision, but retention still runs (in Publish), so a quiet install does not
			// keep revisions past the ADR 0097 age bound. The newest is never pruned.
			if err := tx.Commit(ctx); err != nil {
				return Published{}, fmt.Errorf("staterev: commit: %w", err)
			}
			return Published{Revision: latest.Revision}, nil
		}
	}
	// The envelopes first, in the same transaction: they take locks that may wait, so they come before the
	// revision row gets its time. No stored revision names a credential that does not exist, and a rollback
	// leaves nothing behind.
	refs, err := storeEnvelopes(ctx, q, s.EgressCredentials, envelopes)
	if err != nil {
		return Published{}, err
	}
	rev, err := q.InsertGatewayStateRevision(ctx, store.InsertGatewayStateRevisionParams{Snapshot: body, Digest: digest})
	if err != nil {
		return Published{}, fmt.Errorf("staterev: insert: %w", err)
	}
	if err := linkEnvelopes(ctx, q, rev, refs); err != nil {
		return Published{}, err
	}
	if err := q.NotifyGatewayStateRevision(ctx, strconv.FormatInt(rev, 10)); err != nil {
		return Published{}, fmt.Errorf("staterev: notify: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Published{}, fmt.Errorf("staterev: commit: %w", err)
	}
	return Published{Revision: rev, Changed: true}, nil
}

// prune deletes the revisions past Keep and MaxAge in its own transaction, and waits at most pruneLockTimeout
// on a row lock.
func (p Publisher) prune(ctx context.Context) error {
	keep := p.Keep
	if keep <= 0 {
		keep = DefaultKeep
	}
	tx, err := p.DB.Begin(ctx)
	if err != nil {
		return fmt.Errorf("staterev: retention: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+pruneLockTimeout+"'"); err != nil {
		return fmt.Errorf("staterev: retention: %w", err)
	}
	q := store.New(tx)
	if _, err := q.PruneGatewayStateRevisions(ctx, store.PruneGatewayStateRevisionsParams{Keep: int32(keep), MaxAgeSeconds: int32(MaxAge / time.Second)}); err != nil {
		return fmt.Errorf("staterev: retention: %w", err)
	}
	// The publish lock serialises the envelope retention with a publish: a publish that links an expired,
	// unnamed envelope again commits before the delete takes its snapshot, or waits until the retention
	// committed (and then stores the envelope again or fails with ErrEnvelopeMissing). Without the lock, the
	// delete could miss a link committed after its snapshot, and the cascade would remove it. Taken after the
	// revision retention, so a publish never waits on the row locks of that delete; lock_timeout bounds the wait.
	if err := q.LockGatewayStatePublish(ctx); err != nil {
		return fmt.Errorf("staterev: retention: lock: %w", err)
	}
	if err := pruneEnvelopes(ctx, q); err != nil {
		return fmt.Errorf("staterev: retention of sealed envelopes: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("staterev: retention: commit: %w", err)
	}
	return nil
}

// Latest returns the newest stored revision as a StateUpdate with its revision number, or nil when
// none was stored yet.
func Latest(ctx context.Context, db store.DBTX) (*gwv1.StateUpdate, error) {
	row, err := store.New(db).GetLatestGatewayStateRevision(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("staterev: read the latest revision: %w", err)
	}
	var u gwv1.StateUpdate
	dec := protojson.UnmarshalOptions{DiscardUnknown: true}
	if err := dec.Unmarshal(row.Snapshot, &u); err != nil {
		return nil, fmt.Errorf("staterev: decode revision %d: %w", row.Revision, err)
	}
	u.Revision = row.Revision
	return &u, nil
}

// halfName is the value stored in gateway_state_acks.half.
func halfName(h gwv1.Half) (string, error) {
	switch h {
	case gwv1.Half_HALF_MODEL:
		return "model", nil
	case gwv1.Half_HALF_MCP:
		return "mcp", nil
	}
	return "", fmt.Errorf("staterev: unknown half %v", h)
}

// Ack records that copy serves half of revision (and so every earlier revision of that half). It is
// idempotent. An unknown revision (pruned, or never published) is an error from the foreign key.
func Ack(ctx context.Context, db store.DBTX, copyID string, revision int64, half gwv1.Half) error {
	h, err := halfName(half)
	if err != nil {
		return err
	}
	if copyID == "" {
		return errors.New("staterev: ack without a copy id")
	}
	if err := store.New(db).AckGatewayStateRevision(ctx, store.AckGatewayStateRevisionParams{CopyID: copyID, Revision: revision, Half: h}); err != nil {
		return fmt.Errorf("staterev: ack: %w", err)
	}
	// A failed wake is no failure of the ack: the loop's resync reads the acks anyway.
	_, _ = db.Exec(ctx, "SELECT pg_notify($1, '')", ReconcileChannel)
	return nil
}

// AllAcked reports whether every one of the live gateway copies confirmed half at revision or a
// later one. The caller names the live copies (it knows who is running); the table only knows who
// confirmed. Copy ids are unique per process incarnation (see the proto comment). No copies gives
// false: "nobody is live" must never read as "everybody has it", so S4 must handle "no live copy"
// explicitly (for example serve and proceed, or fail) and must not wait on a false that cannot change.
func AllAcked(ctx context.Context, db store.DBTX, revision int64, half gwv1.Half, liveCopies []string) (bool, error) {
	h, err := halfName(half)
	if err != nil {
		return false, err
	}
	uniq := map[string]struct{}{}
	for _, c := range liveCopies {
		uniq[c] = struct{}{}
	}
	if len(uniq) == 0 {
		return false, nil
	}
	ids := make([]string, 0, len(uniq))
	for c := range uniq {
		ids = append(ids, c)
	}
	n, err := store.New(db).CountGatewayCopiesAcked(ctx, store.CountGatewayCopiesAckedParams{Half: h, Revision: revision, CopyIds: ids})
	if err != nil {
		return false, fmt.Errorf("staterev: count acks: %w", err)
	}
	return n == int64(len(ids)), nil
}

// ReportInterval is how often a gateway copy calls Report (ADR 0132 decision 6, #1610). Each call stores the
// copy's acks, touches its live row and renews the copy's freshness lease.
const ReportInterval = 2 * time.Second

// LiveCopyMaxAge is how long after its last Report a gateway copy still counts as live. A copy that dies
// without a clean end leaves the live set after this bound, so the reconciler waits at most this long for a
// copy that cannot ack any more. It is the copy's lease plus the time Kubernetes may still route to it after
// the lease ends (the probe, the endpoint propagation and the clock margin), so a copy leaves the live set
// only once it can no longer get traffic: at CopyFreshFor alone the ack gate could pass while the copy that
// did not ack still serves requests for about ReadinessProbeWindow + EndpointMargin more. A copy that stops
// cleanly leaves at once (LeaveCopy).
const LiveCopyMaxAge = CopyFreshFor + ReadinessProbeWindow + EndpointMargin + ClockMargin

// The timing order of a lagging copy (ADR 0132 decision 6, #1610): Kubernetes must stop sending traffic to a
// copy no later than the reconciler drops it from the served set. A copy is ready only while its freshness
// lease is valid: its last Report that saw it current was sent less than CopyFreshFor ago. The reconciler
// drops a copy LagBound after the store of the oldest revision it has not acked. The bound is one inequality:
//
//	CopyFreshFor + ReadinessProbeWindow + EndpointMargin + ClockMargin <= LagBound
//
// Delivery of a revision, the length of an outage, reconnects, a silent stream and the poll interval are not
// in it: they only delay the confirmation, which makes the copy unready sooner.
const (
	// CopyFreshFor is S: how long after the send of a confirming Report a copy stays ready
	// (stateclient.DefaultFreshFor). A copy not yet current for revision R, whose Report read the table before
	// R committed, is unready S after that Report was sent, so at most S after R committed.
	CopyFreshFor = 10 * time.Second
	// ReadinessProbePeriod, ReadinessProbeTimeout and ReadinessProbeFailures are the readinessProbe of
	// koinon-gateway: periodSeconds, timeoutSeconds and failureThreshold. Two failures in a row, not one, take
	// the pod out of the Service, so one slow answer of a pod that is only busy does not (#1885). The chart
	// (templates/gateway-koinon-model.yaml and gateway-koinon-mcp.yaml) must keep these numbers:
	// hack/chart-check.d/62-gateway-probes.sh compares them.
	ReadinessProbePeriod   = 1 * time.Second
	ReadinessProbeTimeout  = 1 * time.Second
	ReadinessProbeFailures = 2
	// ReadinessProbeWindow is the time from a failing /readyz to the kubelet marking the pod not ready: the
	// first failing probe starts at most one period after /readyz turns 503, the other failures follow one
	// period apart, and the last waits at most the timeout for its answer.
	ReadinessProbeWindow = ReadinessProbeFailures*ReadinessProbePeriod + ReadinessProbeTimeout
	// EndpointMargin is the time this order leaves for the not-ready pod to leave the EndpointSlices and
	// for the clients of the Service to see that. Kubernetes gives no bound for that propagation; it is
	// usually well under a second, so this is a margin, not a guarantee.
	EndpointMargin = 2 * time.Second
	// ClockMargin covers the time from the stamp of created_at to the commit of the revision and the drift
	// between the clocks of the copy and the database over S (about 1e-4 of 10 s). The stamp is taken after
	// the publish lock, and retention runs after the commit in its own transaction, so the gap holds only
	// the insert, the notify and the commit: no wait on a lock.
	ClockMargin = 1 * time.Second
	// LagBound is how long a live copy may stay behind before the reconciler drops it from the served set
	// (ServedCopies). The bound runs from the oldest revision the copy has not acked (the database clock),
	// and a newer revision does not restart it.
	LagBound = 20 * time.Second
)

// ReportInput is what one Report call carries (ADR 0132 decision 6, #1610).
type ReportInput struct {
	CopyID string
	// ServesMCP and ServesModel say which halves the copy serves, so the reconciler waits for the ack of
	// each half that it serves, and for no other.
	ServesMCP, ServesModel bool
	// Applied maps a half to the newest revision that half applied.
	Applied map[gwv1.Half]int64
	// Faults maps a half to its credential fault list (slice 1c). A half that is left out keeps its stored list.
	Faults map[gwv1.Half]HalfFaults
}

// Report is what koinon-api does for one gateway copy's Report call (ADR 0132 decision 6, #1610), in one
// transaction: it touches the live row of the copy, stores the acks and the fault lists, and then, in a
// separate statement that starts after the writes (so it sees every revision committed before the copy sent
// the request), reads the newest revision number. acksStored is false when an ack names a revision that is
// not stored.
func Report(ctx context.Context, db DB, in ReportInput) (latest int64, acksStored bool, err error) {
	if in.CopyID == "" {
		return 0, false, errors.New("staterev: report without a copy id")
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("staterev: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	if err := q.TouchGatewayStateCopy(ctx, store.TouchGatewayStateCopyParams{CopyID: in.CopyID, ServesMcp: in.ServesMCP, ServesModel: in.ServesModel, StreamID: ""}); err != nil {
		return 0, false, fmt.Errorf("staterev: touch copy: %w", err)
	}
	acksStored, woke := true, false
	for _, h := range []gwv1.Half{gwv1.Half_HALF_MODEL, gwv1.Half_HALF_MCP} {
		name, err := halfName(h)
		if err != nil {
			return 0, false, err
		}
		if hf, ok := in.Faults[h]; ok {
			// Before the ack, so the reconciler that the ack wakes reads the faults of the same Report.
			changed, err := StoreFaults(ctx, tx, in.CopyID, h, hf)
			if err != nil {
				return 0, false, err
			}
			woke = woke || changed
		}
		rev, ok := in.Applied[h]
		if !ok || rev <= 0 {
			continue
		}
		r, err := q.AckGatewayStateRevisionIfStored(ctx, store.AckGatewayStateRevisionIfStoredParams{CopyID: in.CopyID, Revision: rev, Half: name})
		if err != nil {
			return 0, false, fmt.Errorf("staterev: ack: %w", err)
		}
		acksStored = acksStored && r.Stored
		woke = woke || r.Inserted
	}
	if woke {
		// A new ack or a changed fault list wakes the reconciler's loop, as Ack does; a repeated one must
		// not, or every copy would wake it every 2 s.
		_, _ = tx.Exec(ctx, "SELECT pg_notify($1, '')", ReconcileChannel)
	}
	latest, err = q.GetLatestGatewayStateRevisionNumber(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("staterev: read the newest revision: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, fmt.Errorf("staterev: commit: %w", err)
	}
	return latest, acksStored, nil
}

// TouchCopy records that copy is live now, and whether it serves the MCP half. Report does this in
// production; the stream id is kept for the column (Report leaves it empty).
func TouchCopy(ctx context.Context, db store.DBTX, copyID, streamID string, servesMCP bool) error {
	if copyID == "" {
		return errors.New("staterev: touch without a copy id")
	}
	if err := store.New(db).TouchGatewayStateCopy(ctx, store.TouchGatewayStateCopyParams{CopyID: copyID, ServesMcp: servesMCP, ServesModel: true, StreamID: streamID}); err != nil {
		return fmt.Errorf("staterev: touch copy: %w", err)
	}
	return nil
}

// LeaveCopy removes copy from the live set at once. koinon-api calls it for the last Report of a copy that
// stops cleanly (ReportRequest.leaving), so no gated start waits up to LiveCopyMaxAge for an ack that never
// comes. Report touches the row with an empty stream id, so this is ForgetCopy for that id. A copy that
// crashes sends no leaving Report and leaves the live set LiveCopyMaxAge after its last Report.
func LeaveCopy(ctx context.Context, db store.DBTX, copyID string) error {
	if copyID == "" {
		return errors.New("staterev: leave without a copy id")
	}
	if err := store.New(db).DeleteGatewayStateFaultsOfCopy(ctx, copyID); err != nil {
		return fmt.Errorf("staterev: leave: forget faults: %w", err)
	}
	return ForgetCopy(ctx, db, copyID, "")
}

// ForgetCopy removes copy from the live set when its row belongs to streamID (LeaveCopy for a row that
// Report touched; tests use it to clean up).
func ForgetCopy(ctx context.Context, db store.DBTX, copyID, streamID string) error {
	if err := store.New(db).DeleteGatewayStateCopy(ctx, store.DeleteGatewayStateCopyParams{CopyID: copyID, StreamID: streamID}); err != nil {
		return fmt.Errorf("staterev: forget copy: %w", err)
	}
	return nil
}

// ServedCopies splits the live copies of half (see LiveCopies) into the copies that serve the newest
// revision and the lagging ones (LagBound). "Served" in the reconciler means every served copy acked: a
// lagging copy is left out until it acks the newest revision, and the caller logs it. A copy is served
// when every revision newer than its newest ack is younger than LagBound (oldest-unacked rule, ADR 0132).
// The ack must be of half itself: a copy that serves both halves acks each apart, and a half that fails
// to apply is lagging although the other half acks (#1610 slice 1c). A new copy that has no ack of half yet
// is out of the served set as soon as a revision is stored: it is not ready before its first ack, so it gets
// no traffic and nothing waits for it. Such a copy is returned in fresh, not in lagging, because a new copy
// is normal at every rollout and the caller does not warn about it. HALF_UNSPECIFIED counts an ack of either
// half.
func ServedCopies(ctx context.Context, db store.DBTX, half gwv1.Half) (served, lagging, fresh []string, err error) {
	live, err := LiveCopies(ctx, db, 0, half)
	if err != nil {
		return nil, nil, nil, err
	}
	lag, err := store.New(db).ListLaggingGatewayStateCopies(ctx, store.ListLaggingGatewayStateCopiesParams{
		MaxAgeSeconds: int32(LiveCopyMaxAge / time.Second), LagSeconds: int32(LagBound / time.Second), Half: halfFilter(half),
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("staterev: list lagging copies: %w", err)
	}
	out := make(map[string]bool, len(lag)) // copy id -> is new
	for _, c := range lag {
		out[c.CopyID] = c.IsNew
	}
	for _, c := range live {
		isNew, isOut := out[c]
		switch {
		case !isOut:
			served = append(served, c)
		case isNew:
			fresh = append(fresh, c)
		default:
			lagging = append(lagging, c)
		}
	}
	return served, lagging, fresh, nil
}

// halfFilter is the half that the live and lagging queries filter by: "mcp", "model", or "" for every
// copy (HALF_UNSPECIFIED).
func halfFilter(h gwv1.Half) string {
	switch h {
	case gwv1.Half_HALF_MCP:
		return "mcp"
	case gwv1.Half_HALF_MODEL:
		return "model"
	}
	return ""
}

// LiveCopies returns the copies that reported within maxAge (LiveCopyMaxAge when zero) and
// serve half (HALF_MCP or HALF_MODEL: only the copies that ack that half; HALF_UNSPECIFIED: all). Rows of copies that died
// without a clean end are removed after they pass ten times that bound.
func LiveCopies(ctx context.Context, db store.DBTX, maxAge time.Duration, half gwv1.Half) ([]string, error) {
	if maxAge <= 0 {
		maxAge = LiveCopyMaxAge
	}
	q := store.New(db)
	secs := int32(maxAge / time.Second)
	ids, err := q.ListLiveGatewayStateCopies(ctx, store.ListLiveGatewayStateCopiesParams{MaxAgeSeconds: secs, Half: halfFilter(half)})
	if err != nil {
		return nil, fmt.Errorf("staterev: list live copies: %w", err)
	}
	_, _ = q.PruneGatewayStateCopies(ctx, secs*10)
	_, _ = q.PruneGatewayStateFaults(ctx)
	return ids, nil
}

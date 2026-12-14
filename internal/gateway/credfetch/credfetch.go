// SPDX-License-Identifier: Apache-2.0

// Package credfetch keeps the sealed credentials that a gateway copy holds (ADR 0132 decision 6, slice 1d of
// #1610). The State names each credential by (org ID, ID, hash). For each name the Store fetches the sealed
// envelope from koinon-api, checks its hash, opens it with the gateway key to prove that it can, and keeps the
// ciphertext in memory. A credential that fails any step is a fault with a fixed reason; the copy serves every
// other credential and reports the fault list in its acknowledgement (gateway.FaultSource). A transient fault
// is fetched again until it clears. Nothing here logs or returns an envelope or a value.
//
// Three sets of credentials count: the ones that the newest State names (Sync), the ones of the revision whose
// MCP half the copy applied (Activate), and the ones of the revision whose egress routes the copy serves (Serve).
// The store keeps the envelopes of all three, so the routes that the copy serves keep their envelopes while the
// next revision is fetched (a rotation never makes them 503), also when the MCP half of their revision failed.
// The fault list describes the revision of Activate alone, because the State client sends it with that
// revision's ack. An envelope goes only when a later Activate or Serve no longer names it, and the State client
// calls both after the copy installed the newer revision: egress.Gateway relies on this order.
//
// This is the model of Envoy SDS and Istio: the proxy asks for a secret by name and version, and a secret that
// cannot be loaded is reported for that secret alone.
package credfetch

import (
	"context"
	"log/slog"
	stdmaps "maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credentialroute"
)

// DefaultRetry is the time between two fetches of the credentials that have a transient fault.
const DefaultRetry = 2 * time.Second

// DefaultRetryTimeout bounds one retry pass (the apply timeout of the State client, DefaultApplyTimeout).
const DefaultRetryTimeout = 2 * time.Minute

// The fetch again within Sync (#1775): a fetch call that fails (koinon-api answers with an error, or does not
// answer) is made again before Sync returns, so the State client installs the routes of a revision with the
// envelopes they name. DefaultSyncAttempts is the most fetch calls of one batch in one Sync, DefaultSyncBackoff
// the wait before the second call (it doubles for each later call), and DefaultSyncRetryWindow bounds the fetches
// again of one Sync together, counted from the start of the Sync: never longer than one tick of Run.
const (
	DefaultSyncAttempts    = 3
	DefaultSyncBackoff     = 100 * time.Millisecond
	DefaultSyncRetryWindow = DefaultRetry
)

// Fetcher asks koinon-api for envelopes (credentialroute.Client).
type Fetcher interface {
	Fetch(ctx context.Context, refs []gateway.SealedRef) (map[gateway.SealedRef]credentialroute.FetchResult, error)
}

// Verifier checks one fetched envelope: its hash, its format and that the gateway key opens it. It returns
// the fixed reason of the fault, or "" when the envelope is good. It must not log or return a byte of the
// envelope or the value.
type Verifier func(ref gateway.SealedRef, envelope []byte) gateway.FaultReason

// Config configures a Store.
type Config struct {
	Fetcher Fetcher
	Verify  Verifier
	// OnChange is called, without a lock of the Store held, when the fault list changed. The State client uses
	// it to send a new acknowledgement at once. Activate calls it under the lock of the State client, so it
	// must not block (stateclient.Client.FaultsChanged does not). It may be nil.
	OnChange func()
	// Retry is the time between two fetches of a credential with a transient fault (DefaultRetry).
	Retry time.Duration
	// RetryTimeout bounds one retry pass, all its fetches together (DefaultRetryTimeout). Pass the apply
	// timeout of the State client, so a retry never holds a revision apply longer than an apply may take.
	RetryTimeout time.Duration
	// SyncAttempts, SyncBackoff and SyncRetryWindow bound the fetch again within Sync (DefaultSyncAttempts,
	// DefaultSyncBackoff, DefaultSyncRetryWindow). SyncAttempts 1 makes one fetch call for each batch.
	SyncAttempts    int
	SyncBackoff     time.Duration
	SyncRetryWindow time.Duration
	Log             *slog.Logger
}

// Store holds the fetched envelopes and the faults of the credentials that the newest State names and of the
// credentials of the applied revision.
type Store struct {
	cfg Config
	log *slog.Logger

	syncMu sync.Mutex // one Sync at a time: the apply of a revision and the retry never overlap
	// waiting counts the Syncs that wait for syncMu. A retry gives way to them: it does not start, and it
	// stops after the fetch in flight, so koinon-api being away never holds a revision apply behind a retry.
	waiting atomic.Int32

	mu sync.RWMutex
	// want is what the newest Sync named, sorted; active is what the applied revision names (Activate); served
	// is what the egress routes that the copy serves name (Serve).
	want   []gateway.SealedRef
	wanted map[gateway.SealedRef]bool
	active map[gateway.SealedRef]bool
	served map[gateway.SealedRef]bool
	envs   map[gateway.SealedRef][]byte
	faults map[gateway.SealedRef]gateway.FaultReason
}

// New returns a Store.
func New(cfg Config) *Store {
	if cfg.Retry <= 0 {
		cfg.Retry = DefaultRetry
	}
	if cfg.RetryTimeout <= 0 {
		cfg.RetryTimeout = DefaultRetryTimeout
	}
	if cfg.SyncAttempts <= 0 {
		cfg.SyncAttempts = DefaultSyncAttempts
	}
	if cfg.SyncBackoff <= 0 {
		cfg.SyncBackoff = DefaultSyncBackoff
	}
	if cfg.SyncRetryWindow <= 0 {
		cfg.SyncRetryWindow = DefaultSyncRetryWindow
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return &Store{
		cfg: cfg, log: log, wanted: map[gateway.SealedRef]bool{}, active: map[gateway.SealedRef]bool{},
		served: map[gateway.SealedRef]bool{}, envs: map[gateway.SealedRef][]byte{}, faults: map[gateway.SealedRef]gateway.FaultReason{},
	}
}

// Envelope returns the fetched and checked envelope of ref (egress.EnvelopeSource). A credential with a
// fault, or one that neither the newest State nor the applied revision names, has none.
func (s *Store) Envelope(ref gateway.SealedRef) ([]byte, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.envs[ref]
	return b, ok
}

// Faults lists the credentials of the applied revision (Activate) that the copy cannot use
// (gateway.FaultSource). The list is complete and sorted; a credential that is not in it works, or the applied
// revision does not name it. A credential that only a newer revision names is left out until that revision is
// applied, so the list always describes the revision that the State client acks with it.
func (s *Store) Faults() []gateway.CredentialFault {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]gateway.CredentialFault, 0, len(s.faults))
	for ref, reason := range s.visibleFaults() {
		out = append(out, gateway.CredentialFault{ID: ref.ID, Hash: ref.Hash, Reason: reason})
	}
	slices.SortFunc(out, func(a, b gateway.CredentialFault) int {
		return strings.Compare(a.ID+"\x00"+a.Hash, b.ID+"\x00"+b.Hash)
	})
	return out
}

// visibleFaults is the faults of the active refs. The caller holds mu.
func (s *Store) visibleFaults() map[gateway.SealedRef]gateway.FaultReason {
	out := make(map[gateway.SealedRef]gateway.FaultReason, len(s.faults))
	for r, f := range s.faults {
		if s.active[r] {
			out[r] = f
		}
	}
	return out
}

// kept reports whether the newest State, the applied revision or the served egress routes name r. The caller
// holds mu.
func (s *Store) kept(r gateway.SealedRef) bool { return s.wanted[r] || s.active[r] || s.served[r] }

// dropUnkept removes the envelopes and the faults that neither set names. The caller holds mu.
func (s *Store) dropUnkept() {
	for r := range s.envs {
		if !s.kept(r) {
			delete(s.envs, r)
		}
	}
	for r := range s.faults {
		if !s.kept(r) {
			delete(s.faults, r)
		}
	}
}

// Sync fetches refs, the credentials that the newest State names: each one that is not held is fetched,
// checked and opened. The envelopes of the applied revision stay until Activate names a newer one, so the
// routes that are still active keep working. A fetch call that fails is made again within Sync, a bounded
// number of times (syncFetch). It blocks until the fetch is done and never fails: a credential
// that cannot be had becomes a fault, and the rest is served. It returns when ctx ends, with the credentials
// not fetched yet as transient faults.
func (s *Store) Sync(ctx context.Context, refs []gateway.SealedRef) {
	s.waiting.Add(1)
	s.syncMu.Lock()
	s.waiting.Add(-1)
	refs = sortRefs(refs)
	s.mu.Lock()
	before := s.visibleFaults()
	s.want = refs
	s.wanted = make(map[gateway.SealedRef]bool, len(refs))
	for _, r := range refs {
		s.wanted[r] = true
	}
	s.dropUnkept()
	s.mu.Unlock()
	s.syncFetch(ctx, refs)
	changed := s.visibleChanged(before)
	s.syncMu.Unlock()
	if changed && s.cfg.OnChange != nil {
		s.cfg.OnChange()
	}
}

// Activate records refs as the credentials of the revision that the copy has just applied: the fault list now
// describes them, and an envelope that neither they nor the newest State name goes. The State client calls it
// under its own lock, at the moment it records the revision as applied, so a Report never pairs a revision
// with the fault list of another. It never fetches and never waits for a fetch. When the fault list changed it
// calls OnChange, still under the lock of the State client.
func (s *Store) Activate(refs []gateway.SealedRef) {
	s.mu.Lock()
	before := s.visibleFaults()
	s.active = make(map[gateway.SealedRef]bool, len(refs))
	for _, r := range refs {
		s.active[r] = true
	}
	s.dropUnkept()
	changed := !stdmaps.Equal(before, s.visibleFaults())
	s.mu.Unlock()
	if changed && s.cfg.OnChange != nil {
		s.cfg.OnChange()
	}
}

// Serve records refs as the credentials that the egress routes of the copy name now: the State client calls it
// right after it installed the egress routes of a revision. Their envelopes stay until a later Serve, Activate
// and Sync no longer name them, so a failed apply of the MCP half never takes the envelopes of the routes that
// are served. It changes no fault, never fetches and never waits for a fetch.
func (s *Store) Serve(refs []gateway.SealedRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.served = make(map[gateway.SealedRef]bool, len(refs))
	for _, r := range refs {
		s.served[r] = true
	}
	s.dropUnkept()
}

// sortRefs returns a sorted copy of refs without repeats.
func sortRefs(refs []gateway.SealedRef) []gateway.SealedRef {
	refs = slices.Clone(refs)
	slices.SortFunc(refs, func(a, b gateway.SealedRef) int {
		return strings.Compare(a.OrgID+" "+a.ID+" "+a.Hash, b.OrgID+" "+b.ID+" "+b.Hash)
	})
	return slices.Compact(refs)
}

// visibleChanged reports whether the fault list differs from before.
func (s *Store) visibleChanged(before map[gateway.SealedRef]gateway.FaultReason) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !stdmaps.Equal(before, s.visibleFaults())
}

// fetchMissing fetches each of refs that is not held, except one with a permanent fault: the same bytes would
// fail again (a new seal has a new hash, so it is a new ref). When yield says so between two fetches, it
// stops: each ref that it did not fetch keeps its state, and one with neither an envelope nor a fault becomes
// fetch_unavailable.
func (s *Store) fetchMissing(ctx context.Context, refs []gateway.SealedRef, yield func() bool) {
	s.mu.RLock()
	var need []gateway.SealedRef
	for _, r := range refs {
		if _, ok := s.envs[r]; ok {
			continue
		}
		if f, bad := s.faults[r]; bad && f.Permanent() {
			continue
		}
		need = append(need, r)
	}
	s.mu.RUnlock()

	for i := 0; i < len(need); i += gateway.MaxFetchRefs {
		if yield != nil && yield() {
			s.notFetched(need[i:])
			break
		}
		s.fetch(ctx, need[i:min(i+gateway.MaxFetchRefs, len(need))])
	}
}

// syncFetch is the fetch of Sync (#1775): it fetches refs, and then fetches again each ref whose fetch call
// failed (fetch_unavailable), so a fault of one call does not reach the routes of the revision. It makes at most
// SyncAttempts calls for a ref, waits SyncBackoff before the second call and twice as long before each later one,
// and starts no wait that would end after SyncRetryWindow from the start; a fetch again ends at that time too.
// It stops when ctx ends or another Sync waits. An answer for a ref (not_found) or a check that fails is not
// fetched again here: the retry of Run takes those, and the refs that still fail.
func (s *Store) syncFetch(ctx context.Context, refs []gateway.SealedRef) {
	deadline := time.Now().Add(s.cfg.SyncRetryWindow)
	s.fetchMissing(ctx, refs, nil)
	wait := s.cfg.SyncBackoff
	for attempt := 1; attempt < s.cfg.SyncAttempts; attempt, wait = attempt+1, wait*2 {
		again := s.unavailable(refs)
		if len(again) == 0 || time.Until(deadline) <= wait {
			return
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if s.waiting.Load() > 0 {
			return
		}
		rctx, cancel := context.WithDeadline(ctx, deadline)
		s.fetchMissing(rctx, again, nil)
		cancel()
	}
}

// unavailable returns the refs that hold no envelope because their last fetch call failed.
func (s *Store) unavailable(refs []gateway.SealedRef) []gateway.SealedRef {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []gateway.SealedRef
	for _, r := range refs {
		if _, held := s.envs[r]; !held && s.faults[r] == gateway.FaultFetchUnavailable {
			out = append(out, r)
		}
	}
	return out
}

// notFetched records refs that a retry gave up on: one with neither an envelope nor a fault becomes a transient
// fault, so the list never shows a named credential as working before it was fetched.
func (s *Store) notFetched(refs []gateway.SealedRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range refs {
		_, held := s.envs[r]
		_, bad := s.faults[r]
		if !held && !bad && s.kept(r) {
			s.faults[r] = gateway.FaultFetchUnavailable
		}
	}
}

// fetch asks for one batch and records the outcome of each credential.
func (s *Store) fetch(ctx context.Context, batch []gateway.SealedRef) {
	res, err := s.cfg.Fetcher.Fetch(ctx, batch)
	if err != nil {
		// koinon-api or the database is away, or the copy has not reported yet. The text names no envelope.
		s.log.Warn("fetching sealed credentials failed; they are not served until it works", "credentials", len(batch), "err", err)
		s.record(batch, func(gateway.SealedRef) (gateway.FaultReason, []byte) { return gateway.FaultFetchUnavailable, nil })
		return
	}
	s.record(batch, func(r gateway.SealedRef) (gateway.FaultReason, []byte) {
		fr, ok := res[r]
		switch {
		case !ok:
			return gateway.FaultFetchUnavailable, nil
		case fr.Err != nil:
			return gateway.FaultNotFound, nil
		}
		if reason := s.cfg.Verify(r, fr.Envelope); reason != "" {
			return reason, nil
		}
		return "", fr.Envelope
	})
}

func (s *Store) record(batch []gateway.SealedRef, outcome func(gateway.SealedRef) (gateway.FaultReason, []byte)) {
	type done struct {
		reason gateway.FaultReason
		env    []byte
	}
	outs := make([]done, len(batch))
	for i, r := range batch {
		outs[i].reason, outs[i].env = outcome(r)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, r := range batch {
		if !s.kept(r) {
			continue // Activate dropped it while the fetch ran: no revision names it any more
		}
		if outs[i].reason != "" {
			delete(s.envs, r)
			s.faults[r] = outs[i].reason
			// The ID is not a secret; the hash names no value. The reason is fixed.
			s.log.Warn("a sealed credential cannot be used", "credential", r.ID, "reason", string(outs[i].reason))
			continue
		}
		delete(s.faults, r)
		s.envs[r] = outs[i].env
	}
}

// Run fetches the credentials with a transient fault again every Retry until ctx ends. A permanent fault is
// never fetched again: only a new seal (a new hash) clears it.
func (s *Store) Run(ctx context.Context) {
	t := time.NewTicker(s.cfg.Retry)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.retry(ctx)
	}
}

// retry fetches again when a transient fault is held, for the newest State and the applied revision. It reads
// the refs under syncMu, so a Sync for a newer revision that ran first is never undone by a stale list. It
// gives way to a waiting Sync (it does not start, and it stops between two fetches), and RetryTimeout bounds
// the whole pass.
func (s *Store) retry(ctx context.Context) {
	if s.waiting.Load() > 0 || !s.syncMu.TryLock() {
		return // a Sync runs or waits; it fetches the same refs, and the next tick tries again
	}
	s.mu.RLock()
	again := false
	for _, f := range s.faults {
		again = again || !f.Permanent()
	}
	refs := slices.Clone(s.want)
	for r := range s.active {
		if !s.wanted[r] {
			refs = append(refs, r)
		}
	}
	before := s.visibleFaults()
	s.mu.RUnlock()
	changed := false
	if again {
		rctx, cancel := context.WithTimeout(ctx, s.cfg.RetryTimeout)
		s.fetchMissing(rctx, sortRefs(refs), func() bool { return s.waiting.Load() > 0 })
		cancel()
		changed = s.visibleChanged(before)
	}
	s.syncMu.Unlock()
	if changed && s.cfg.OnChange != nil {
		s.cfg.OnChange()
	}
}

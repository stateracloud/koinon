// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stateracloud/koinon/internal/gateway"
)

// Per-run idempotency records of MCP writes (ADR 0029 "Repeating turns must be safe", issue #1899).
//
// A resumed run may repeat the turns after its last saved turn. Each start of a run's harness is an attempt of the
// run: koinon-agentd puts the run's epoch in the MCP URL of the harness as its attempt mark. For a write of a run:
//
//   - The gateway sends the write only when the mark is the run's current epoch (runs.epoch), read for each write.
//     A missing, earlier, later or unreadable mark is refused, and nothing is sent.
//   - The call starts a record, and the end of the call finishes it with the outcome.
//   - In the same attempt, an identical call that has a result is sent again, also after an error, and starts the
//     record again. An identical call that has no result yet is refused.
//   - The first identical call of a later attempt does not reach the target. It gets a fixed answer that names the
//     recorded outcome, or that says that the outcome is unknown when the earlier attempt left no result. That
//     answer moves the record to the later attempt, so the next identical call is sent.
//   - The end of a call finishes the record only while the record is in the call's attempt.
//
// A record holds no argument, no result and no token value. A write is a tool call whose served tool does not say
// readOnlyHint. A call outside a run (a gateway key, or an actor without a run) has no record and needs no mark.

// RecordKey names one write of one run: the run and a hash of the call.
type RecordKey struct {
	Org string
	Run string
	// Call is the hex SHA-256 of the agent, the target, the tool and the arguments in canonical JSON.
	Call string
	// Attempt is the attempt of the run that makes the call: the mark of its harness. It is not part of the
	// record's identity.
	Attempt int64
}

// ErrRecordMoved is the answer to Finish when the record is not started in the attempt of the key: a later
// attempt moved it, or it ended already.
var ErrRecordMoved = errors.New("mcpgateway: the record is not started in this attempt")

// RecordState is the state of a record that Begin found.
type RecordState int

const (
	// RecordNew means that Begin started the record in the key's attempt, and the caller sends the call.
	RecordNew RecordState = iota
	// RecordPending means that the same call started earlier in this attempt and has no result yet.
	RecordPending
	// RecordDone means that the same call ran in an earlier attempt: Record holds its newest outcome. Begin moved the
	// record to the key's attempt.
	RecordDone
	// RecordUnknown means that the same call started in an earlier attempt and has no result. Begin moved the record
	// to the key's attempt.
	RecordUnknown
	// RecordStale means that the key's attempt is not the run's current attempt. Begin changed nothing.
	RecordStale
)

// Record is the end of a write: its outcome.
type Record struct {
	Outcome Outcome
}

// Records keeps the records. All gateway copies share one store, so a run that moves to another copy is still
// deduplicated.
type Records interface {
	// Begin reads the run's current attempt and decides on the record of key in one step (RecordState). Two calls
	// never decide on one record at the same time. started is when an existing record began. An error means that
	// the attempt or the record could not be read.
	Begin(ctx context.Context, key RecordKey) (state RecordState, rec Record, started time.Time, err error)
	// Finish stores the end of the record of key, when it is started in key's attempt (else ErrRecordMoved).
	Finish(ctx context.Context, key RecordKey, rec Record) error
	// Abandon undoes the start of the record of key in key's attempt: the call sent nothing to the target. A new
	// record goes away; a record that was started again gets its earlier outcome back.
	Abandon(ctx context.Context, key RecordKey) error
}

// callKey returns the hash of one call. The arguments are JSON objects; encoding/json writes the keys of a map in
// sorted order, so the same arguments give the same hash. A number keeps its text, so two numbers that differ in
// any digit give two hashes.
func callKey(agent gateway.AgentRef, target, tool string, args json.RawMessage) (string, error) {
	var v any
	if len(args) > 0 {
		dec := json.NewDecoder(bytes.NewReader(args))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			return "", err
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return "", errors.New("mcpgateway: the arguments are more than one JSON value")
		}
	}
	canon, err := json.Marshal([]any{agent.Org, agent.Name, target, tool, v})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

// recordedResult is the answer to a repeat: it names the outcome of the first call.
func recordedResult(rec Record) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: rec.Outcome != OutcomeOK, Content: []mcp.Content{&mcp.TextContent{
		Text: "this call already ran in this run (outcome " + string(rec.Outcome) + "); the gateway did not send it again",
	}}}
}

// outcomeUnknown is the outcome of a record that an earlier attempt left without a result, once a later attempt
// moved it.
const outcomeUnknown Outcome = "unknown"

// unknownResult is the answer to the first repeat of a call that an earlier attempt left without a result.
func unknownResult() *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{
		Text: "this call started in an earlier attempt of this run and has no result; the gateway did not send it again; " +
			"its outcome is unknown, so check the target before you make the call again",
	}}}
}

// MemoryRecords keeps the records in memory: for one gateway copy, and for specs. SetAttempt sets the current
// attempt of a run; a run with none set cannot be read.
type MemoryRecords struct {
	mu       sync.Mutex
	recs     map[RecordKey]memoryRecord
	attempts map[[2]string]int64
}

type memoryRecord struct {
	attempt int64
	done    bool
	rec     Record
	prior   *Record
	started time.Time
}

// NewMemoryRecords returns an empty MemoryRecords.
func NewMemoryRecords() *MemoryRecords {
	return &MemoryRecords{recs: map[RecordKey]memoryRecord{}, attempts: map[[2]string]int64{}}
}

// SetAttempt sets the current attempt of a run.
func (m *MemoryRecords) SetAttempt(org, run string, attempt int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attempts[[2]string{org, run}] = attempt
}

// id is the record's identity: the key without the attempt.
func (k RecordKey) id() RecordKey { return RecordKey{Org: k.Org, Run: k.Run, Call: k.Call} }

// Begin implements Records.
func (m *MemoryRecords) Begin(_ context.Context, key RecordKey) (RecordState, Record, time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current, ok := m.attempts[[2]string{key.Org, key.Run}]
	if !ok {
		return 0, Record{}, time.Time{}, errors.New("mcpgateway: no such run")
	}
	if key.Attempt != current {
		return RecordStale, Record{}, time.Time{}, nil
	}
	r, ok := m.recs[key.id()]
	switch {
	case !ok:
		m.recs[key.id()] = memoryRecord{attempt: key.Attempt, started: time.Now()}
		return RecordNew, Record{}, time.Time{}, nil
	case r.attempt > key.Attempt:
		return RecordStale, Record{}, time.Time{}, nil
	case r.attempt == key.Attempt && !r.done:
		return RecordPending, Record{}, r.started, nil
	case r.attempt == key.Attempt:
		prior := r.rec
		m.recs[key.id()] = memoryRecord{attempt: key.Attempt, prior: &prior, started: time.Now()}
		return RecordNew, Record{}, time.Time{}, nil
	}
	started := r.started
	moved := memoryRecord{attempt: key.Attempt, done: true, rec: r.rec, started: r.started}
	if !r.done {
		moved.rec = Record{Outcome: outcomeUnknown}
		m.recs[key.id()] = moved
		return RecordUnknown, Record{}, started, nil
	}
	m.recs[key.id()] = moved
	return RecordDone, r.rec, started, nil
}

// Finish implements Records.
func (m *MemoryRecords) Finish(_ context.Context, key RecordKey, rec Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.recs[key.id()]
	if !ok || r.done || r.attempt != key.Attempt {
		return ErrRecordMoved
	}
	r.done, r.rec, r.prior = true, rec, nil
	m.recs[key.id()] = r
	return nil
}

// Abandon implements Records.
func (m *MemoryRecords) Abandon(_ context.Context, key RecordKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.recs[key.id()]
	if !ok || r.done || r.attempt != key.Attempt {
		return nil
	}
	if r.prior == nil {
		delete(m.recs, key.id())
		return nil
	}
	r.done, r.rec, r.prior = true, *r.prior, nil
	m.recs[key.id()] = r
	return nil
}

// readOnlyTools are, per target and agent, the served tools that say readOnlyHint. A tool that a list has not shown
// yet counts as a write.
type readOnlyTools struct {
	mu    sync.Mutex
	tools map[poolKey]map[string]bool
}

func (r *readOnlyTools) set(key poolKey, served []*mcp.Tool) {
	m := map[string]bool{}
	for _, t := range served {
		if t != nil && t.Annotations != nil && t.Annotations.ReadOnlyHint {
			m[t.Name] = true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tools == nil {
		r.tools = map[poolKey]map[string]bool{}
	}
	r.tools[key] = m
}

// forget drops what the lists of target said: its config changed, or it is gone.
func (r *readOnlyTools) forget(target string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.tools {
		if k.target == target {
			delete(r.tools, k)
		}
	}
}

func (r *readOnlyTools) has(key poolKey, tool string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tools[key][tool]
}

// Texts of the record step. They name no argument and no result.
const (
	reasonRecordsUnreadable = "refused: the gateway cannot read its records of this run's writes"
	reasonRepeatPending     = "refused: the same call started earlier in this run and has no result yet; the gateway does not send it again"
	reasonNoAttempt         = "refused: this harness started without the attempt mark of its run, so the gateway sends no write of it; " +
		"the next start of the run's harness has the mark"
	reasonStaleAttempt = "refused: this harness is not the current attempt of its run, so the gateway sends no write of it"
)

// recordWrite starts the record of a write (issue #1899). It returns the key to finish, or done with the answer
// for the agent when the call must not go upstream.
func (g *Gateway) recordWrite(ctx context.Context, agent gateway.AgentRef, target, tool string, args json.RawMessage) (key RecordKey, recorded bool, done *mcp.CallToolResult, o Outcome, verdict string) {
	run := runOf(ctx)
	if g.o.Records == nil || run == "" || g.readOnly.has(poolKey{target: target, agent: agent}, tool) {
		return RecordKey{}, false, nil, "", ""
	}
	attempt, ok := attemptOf(ctx)
	if !ok {
		return RecordKey{}, false, refusedResult(reasonNoAttempt), OutcomeRefusedGuard, reasonNoAttempt
	}
	h, err := callKey(agent, target, tool, args)
	if err != nil {
		return RecordKey{}, false, refusedResult(reasonRecordsUnreadable), OutcomeRefusedGuard, reasonRecordsUnreadable
	}
	key = RecordKey{Org: agent.Org, Run: run, Call: h, Attempt: attempt}
	state, rec, _, err := g.o.Records.Begin(ctx, key)
	switch {
	case err != nil:
		g.o.Logger.ErrorContext(ctx, "mcp write record not read", "error", errKind(err))
		return RecordKey{}, false, refusedResult(reasonRecordsUnreadable), OutcomeRefusedGuard, reasonRecordsUnreadable
	case state == RecordStale:
		return RecordKey{}, false, refusedResult(reasonStaleAttempt), OutcomeRefusedGuard, reasonStaleAttempt
	case state == RecordDone:
		return RecordKey{}, false, recordedResult(rec), OutcomeRepeated, ""
	case state == RecordUnknown:
		return RecordKey{}, false, unknownResult(), OutcomeRepeated, ""
	case state == RecordPending:
		return RecordKey{}, false, refusedResult(reasonRepeatPending), OutcomeRepeated, reasonRepeatPending
	}
	return key, true, nil, "", ""
}

// endWrite finishes the record of a write with its outcome, or abandons it when nothing went
// upstream. The request may have ended: the record is still written.
func (g *Gateway) endWrite(ctx context.Context, key RecordKey, sent bool, o Outcome) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordWriteTimeout)
	defer cancel()
	if !sent {
		if err := g.o.Records.Abandon(wctx, key); err != nil {
			g.o.Logger.ErrorContext(ctx, "mcp write record not abandoned", "error", errKind(err))
		}
		return
	}
	switch err := g.o.Records.Finish(wctx, key, Record{Outcome: o}); {
	case errors.Is(err, ErrRecordMoved):
		// A later attempt moved the record: the end of this call does not change it.
		g.o.Logger.InfoContext(ctx, "mcp write record moved to a later attempt; the end of this call is not stored")
	case err != nil:
		// The record stays started: a repeat in this attempt is refused, and a later attempt gets "unknown".
		g.o.Logger.ErrorContext(ctx, "mcp write record not finished", "error", errKind(err))
	}
}

// recordWriteTimeout bounds the write of a record's end.
const recordWriteTimeout = 10 * time.Second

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
// A resumed run may repeat the turns after its last saved turn. The gateway sends each write of a run to its target
// once: the first call of a write starts a record, the end of the call finishes it, and a repeat of the same call in
// the same run does not reach the target and gets a fixed answer that names the outcome of the first call. A record
// holds no argument, no result and no token value. A write is a tool call whose served tool does
// not say readOnlyHint. A call outside a run (a gateway key, or an actor without a run) has no record.

// RecordKey names one write of one run: the run and a hash of the call.
type RecordKey struct {
	Org string
	Run string
	// Call is the hex SHA-256 of the agent, the target, the tool and the arguments in canonical JSON.
	Call string
}

// RecordState is the state of a record that Begin found.
type RecordState int

const (
	// RecordNew means that no record was there: Begin started one, and the caller sends the call.
	RecordNew RecordState = iota
	// RecordPending means that the same call started earlier and has no result yet.
	RecordPending
	// RecordDone means that the same call ran: Record holds its result.
	RecordDone
)

// Record is the end of a write: its outcome.
type Record struct {
	Outcome Outcome
}

// Records keeps the records. All gateway copies share one store, so a run that moves to another copy is still
// deduplicated.
type Records interface {
	// Begin starts the record of key, or returns the record that is there. started is when an existing record
	// began.
	Begin(ctx context.Context, key RecordKey) (state RecordState, rec Record, started time.Time, err error)
	// Finish stores the end of the record of key.
	Finish(ctx context.Context, key RecordKey, rec Record) error
	// Abandon removes the started record of key: the call sent nothing to the target.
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

// MemoryRecords keeps the records in memory: for one gateway copy, and for specs.
type MemoryRecords struct {
	mu   sync.Mutex
	recs map[RecordKey]memoryRecord
}

type memoryRecord struct {
	done    bool
	rec     Record
	started time.Time
}

// NewMemoryRecords returns an empty MemoryRecords.
func NewMemoryRecords() *MemoryRecords { return &MemoryRecords{recs: map[RecordKey]memoryRecord{}} }

// Begin implements Records.
func (m *MemoryRecords) Begin(_ context.Context, key RecordKey) (RecordState, Record, time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.recs[key]; ok {
		if r.done {
			return RecordDone, r.rec, r.started, nil
		}
		return RecordPending, Record{}, r.started, nil
	}
	m.recs[key] = memoryRecord{started: time.Now()}
	return RecordNew, Record{}, time.Time{}, nil
}

// Finish implements Records.
func (m *MemoryRecords) Finish(_ context.Context, key RecordKey, rec Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.recs[key]
	if !ok {
		return errors.New("mcpgateway: no record to finish")
	}
	r.done, r.rec = true, rec
	m.recs[key] = r
	return nil
}

// Abandon implements Records.
func (m *MemoryRecords) Abandon(_ context.Context, key RecordKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.recs[key]; ok && !r.done {
		delete(m.recs, key)
	}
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

func (r *readOnlyTools) has(key poolKey, tool string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tools[key][tool]
}

// Texts of the record step. They name no argument and no result.
const (
	reasonRecordsUnreadable = "refused: the gateway cannot read its records of this run's writes"
	reasonRepeatPending     = "refused: the same call started earlier in this run and has no result yet; the gateway does not send it again"
)

// recordWrite starts the record of a write (issue #1899). It returns the key to finish, or done with the answer
// for the agent when the call must not go upstream.
func (g *Gateway) recordWrite(ctx context.Context, agent gateway.AgentRef, target, tool string, args json.RawMessage) (key RecordKey, recorded bool, done *mcp.CallToolResult, o Outcome, verdict string) {
	run := runOf(ctx)
	if g.o.Records == nil || run == "" || g.readOnly.has(poolKey{target: target, agent: agent}, tool) {
		return RecordKey{}, false, nil, "", ""
	}
	h, err := callKey(agent, target, tool, args)
	if err != nil {
		return RecordKey{}, false, refusedResult(reasonRecordsUnreadable), OutcomeRefusedGuard, reasonRecordsUnreadable
	}
	key = RecordKey{Org: agent.Org, Run: run, Call: h}
	state, rec, _, err := g.o.Records.Begin(ctx, key)
	switch {
	case err != nil:
		g.o.Logger.ErrorContext(ctx, "mcp write record not read", "error", errKind(err))
		return RecordKey{}, false, refusedResult(reasonRecordsUnreadable), OutcomeRefusedGuard, reasonRecordsUnreadable
	case state == RecordDone:
		return RecordKey{}, false, recordedResult(rec), OutcomeRepeated, ""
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
	if err := g.o.Records.Finish(wctx, key, Record{Outcome: o}); err != nil {
		// The record stays started: a repeat is refused, never sent again.
		g.o.Logger.ErrorContext(ctx, "mcp write record not finished", "error", errKind(err))
	}
}

// recordWriteTimeout bounds the write of a record's end.
const recordWriteTimeout = 10 * time.Second

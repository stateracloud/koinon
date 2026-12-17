// SPDX-License-Identifier: Apache-2.0

package agentd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/acp"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/mcpguard"
	"github.com/stateracloud/koinon/internal/runoutcome"
)

// Endpoints and LaunchCommand expose the harness launch commands to the external test package.
type Endpoints = endpoints

var LaunchCommand = launchCommand

// CompactionTokens and DefaultCompactionTokens expose the compaction point to the external test package.
var CompactionTokens = compactionTokens

const DefaultCompactionTokens = defaultCompactionTokens

// RetryPolicy is the model-retry policy a retrying harness is launched with.
type RetryPolicy = retryPolicy

// DefaultRetryPolicy is the policy of a Config with the defaults.
func DefaultRetryPolicy() RetryPolicy {
	return retryPolicyOf(Config{ModelRetries: DefaultModelRetries, RetryBackoff: DefaultRetryBackoff, MaxRetryAfter: DefaultMaxRetryAfter})
}

// OwnRetryLayer makes the pool repeat failed turns itself even for a harness whose harness retries
// model requests, so specs can exercise agentd's own retry layer with the fake harness, which
// does not retry.
func OwnRetryLayer(c *Config) { c.ownRetryLayer = true }

// ModelOption exposes the model value agentd selects for the session.
var ModelOption = modelOption

// ClassifyError and StopClass expose the failure classification to the external test package.
func ClassifyError(err error) (class string, retryAfter time.Duration) {
	c := classifyPromptError(err)
	return string(c.class), c.retryAfter
}

// ClassifyGateway reports whether the error is a gateway refusal (401 or 429).
func ClassifyGateway(err error) bool { return classifyPromptError(err).gateway }

// RefusedByProvider applies the gateway's record of a provider refusal to the failure the harness's
// error classifies as, and returns the class, whether it still counts as a gateway refusal, and the
// reason.
func RefusedByProvider(err error, status int, providerType string) (class string, gateway bool, reason string) {
	f := classFailure("session/prompt", err)
	f = refusedByProvider(f, providerRefusal{status: status, providerType: providerType})
	return string(f.class), f.gateway, f.reason
}

// IsAuthLike reports whether the error is one the gateway's record can improve.
func IsAuthLike(err error) bool { return classFailure("session/prompt", err).authLike }

func StopClass(stop acp.StopReason) string { return string(stopFailure(stop).class) }

// RenderOutcomes, BuildHandoff and the notes expose the prompt shapes to the golden tests.
func RenderOutcomes(qs []store.Question, reqs []store.ApprovalRequest) string {
	text, _, _ := renderOutcomes(qs, reqs)
	return text
}

// OutsideMaxBytes caps one value Koinon did not write in the resume prompt.
const OutsideMaxBytes = outsideMaxBytes

// QuoteOutside is the quoting rule for those values.
var QuoteOutside = quoteOutside

func BuildHandoff(title, notice, summary string, replies, messages []string, outcomes string) string {
	return handoff{Title: title, Notice: notice, Summary: summary, Replies: replies, Messages: messages, Outcomes: outcomes}.build()
}

// AssemblePrompt exposes the pure prompt assembly to the golden tests; mode is one of the
// Prompt* constants.
func AssemblePrompt(mode PromptMode, title, notice string, msgs []string, outcomes string) string {
	return assemblePrompt(mode, title, notice, msgs, parkResumeNote, outcomes)
}

type PromptMode = promptMode

const (
	PromptNew        = promptNew
	PromptContinue   = promptContinue
	PromptTakeover   = promptTakeover
	PromptParkResume = promptParkResume
	PromptReset      = promptReset
)

// ParkNote exposes the note of a resumed park.
var ParkNote = parkNote

const (
	ParkResumeNote = parkResumeNote
	ResumeNote     = resumeNote
)

func RetryNote(class string) string { return fmt.Sprintf(retryNote, class) }

// InstructionsFile exposes the instruction file's content for a version's instructions to the
// golden tests.
func InstructionsFile(instructions, cwd string, repos ...Repository) string {
	return string(instructionsFile(harness.OpenCode, instructions, cwd, repos, false))
}

// InstructionsFileWithWeb is InstructionsFile for an agent with web egress.
func InstructionsFileWithWeb(instructions, cwd string, repos ...Repository) string {
	return string(instructionsFile(harness.OpenCode, instructions, cwd, repos, true))
}

// Repository is a granted repository as the instruction file lists it.
type Repository = repository

// RefusalNote and Refusal expose the prompt that continues a turn after refused requests.
type Refusal = refusal

func RefusalNote(refs []Refusal, cwd string) string { return refusalNote(refs, cwd) }

// OutcomeMetrics is what the run owner counts with (internal/runoutcome).
func OutcomeMetrics(m *Metrics) runoutcome.Metrics { return outcomeMetrics{m} }

// NewTaintCalls returns the leak guard feed's view of one run's tool calls (taint.go): it takes
// the params of each session/update as the harness wrote them, decodes them with the SDK, and
// returns what a finished call reports. The kind the harness sent comes from
// acp.DecodeSentKind, as the connection gives it to the handler. Params the SDK refuses report
// nothing: the handler never gets them.
func NewTaintCalls() func(params []byte) (mcpguard.Legs, []string, bool) {
	return NewTaintCallsFor("")
}

// NewTaintCallsFor is NewTaintCalls for a harness whose MCP tool calls have the title prefix.
func NewTaintCallsFor(mcpPrefix string) func(params []byte) (mcpguard.Legs, []string, bool) {
	t := &taintCalls{}
	t.setMCPPrefix(mcpPrefix)
	return func(params []byte) (mcpguard.Legs, []string, bool) {
		var n acp.SessionNotification
		if json.Unmarshal(params, &n) != nil || n.Validate() != nil {
			return mcpguard.Legs{}, nil, false
		}
		b, err := json.Marshal(n.Update)
		if err != nil {
			return mcpguard.Legs{}, nil, false
		}
		kind, ok := acp.DecodeSentKind(params, n)
		return t.finished(b, kind, ok)
	}
}

// TaintReport is what the leak guard's feed reports for one finished tool call.
type TaintReport struct {
	ID   string
	Legs mcpguard.Legs
}

// taintHandler is an acp.Handler that runs each session update through the feed's view of the
// tool calls, as agentd's handler does (feedTaint).
type taintHandler struct {
	t       *taintCalls
	mu      sync.Mutex
	reports []TaintReport
}

func (h *taintHandler) SessionUpdate(ctx context.Context, n acp.SessionNotification) error {
	var id string
	switch {
	case n.Update.ToolCall != nil:
		id = string(n.Update.ToolCall.ToolCallId)
	case n.Update.ToolCallUpdate != nil:
		id = string(n.Update.ToolCallUpdate.ToolCallId)
	default:
		return nil
	}
	b, err := json.Marshal(n.Update)
	if err != nil {
		return err
	}
	legs, _, ok := h.t.fromHandler(ctx, b)
	if !ok {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reports = append(h.reports, TaintReport{ID: id, Legs: legs})
	return nil
}

func (*taintHandler) RequestPermission(context.Context, acp.PermissionRequest) (acp.Decision, error) {
	return acp.Decision{}, errors.New("koinon-test: no permission requests")
}

// NewTaintHandler returns an acp.Handler that feeds every update it gets to the leak guard feed's
// view of the tool calls, as agentd's handler does, and a func that returns the reports so far.
func NewTaintHandler(mcpPrefix string) (acp.Handler, func() []TaintReport) {
	h := &taintHandler{t: &taintCalls{}}
	h.t.setMCPPrefix(mcpPrefix)
	return h, func() []TaintReport {
		h.mu.Lock()
		defer h.mu.Unlock()
		return slices.Clone(h.reports)
	}
}

// FeedCounts reports whether the leak guard's feed counts an update as a finished tool call, once
// as the reader reads the notification line and once as the handler gets the update.
func FeedCounts(line []byte) (read, handled bool) {
	var m struct {
		Params struct {
			Update json.RawMessage `json:"update"`
		} `json:"params"`
	}
	_ = json.Unmarshal(line, &m)
	return lineFinishesTool(line), finishesTool(m.Params.Update)
}

// WaitProcess is the bounded wait for a harness that was disconnected.
var WaitProcess = waitProcess

var LineTooLongReason = lineTooLongReason

// WorkingWithData exposes the "Working with large data" section for a harness's tools, which
// need not belong to a shipped harness.
func WorkingWithData(tools ...string) string { return workingWithDataFor(tools, false) }

// WorkingWithDataSaved is WorkingWithData for a harness that saves a cut tool result to a file.
func WorkingWithDataSaved(tools ...string) string { return workingWithDataFor(tools, true) }

// ToolName is the name a tool call is traced under.
var ToolName = toolName

// SweepLocks exposes the per-agent sweep locks (sweeplock.go) to the external test package.
type SweepLocks = sweepLocks

// NewSweepLocks returns the sweep locks of a pool on db.
var NewSweepLocks = newSweepLocks

// SetWait sets the longest wait for a busy sweep lock.
func (l *sweepLocks) SetWait(d time.Duration) { l.wait = d }

// IsRequeued reports whether err sends the run back to the queue.
func IsRequeued(err error) bool {
	var rq *requeued
	return errors.As(err, &rq)
}

// With runs fn in a transaction that holds agent's sweep lock.
func (l *sweepLocks) With(ctx context.Context, agent pgtype.UUID, fn func(pgx.Tx) error) error {
	return l.with(ctx, agent, fn)
}

// The agent environment (ADR 0129) for the external test package.
var (
	PackageEnv            = packageEnv
	MinimumAgeEnv         = minimumAgeEnv
	WithEnvironment       = withEnvironment
	BuildGuestEnvironment = buildGuestEnvironment
	ReplayNotice          = replayNotice
	EnvironmentNotice     = environmentNotice
)

// GuestEnvironment is the part of the spec that runs in the sandbox.
type GuestEnvironment = guestEnvironment

// WriteNPMScript exposes the script that writes npm's configuration to the external test package.
const WriteNPMScript = writeNPMScript

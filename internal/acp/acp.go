// SPDX-License-Identifier: Apache-2.0

// Package acp is Koinon's client for the Agent Client Protocol (ACP), the JSON-RPC protocol
// koinon-agentd speaks to a harness over the stdin and stdout of the driver's exec
// stream (ADR 0016, 0049).
//
// It wraps the community SDK github.com/coder/acp-go-sdk, pinned in go.mod (ADR 0037), so that
// the rest of Koinon depends on this package only. The SDK types Koinon uses are re-exported as
// aliases; replacing the SDK means replacing them here.
//
// The client offers no file system and no terminal capability: harnesses work on their own
// sandbox file system, and the sandbox is the boundary. Permission requests go to the
// [Handler].
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/stateracloud/koinon/internal/project"
)

// Re-exported SDK types.
type (
	// SessionID identifies a harness session.
	SessionID = sdk.SessionId
	// SessionNotification is a session/update notification from the agent.
	SessionNotification = sdk.SessionNotification
	// PermissionRequest is a session/request_permission request from the agent.
	PermissionRequest = sdk.RequestPermissionRequest
	// PermissionOption is one of the answers a permission request offers.
	PermissionOption = sdk.PermissionOption
	// PermissionOptionKind classifies a permission option.
	PermissionOptionKind = sdk.PermissionOptionKind
	// InitializeResponse is the agent's answer to initialize: its capabilities and identity.
	InitializeResponse = sdk.InitializeResponse
	// StopReason is why a prompt turn ended.
	StopReason = sdk.StopReason
	// ToolCallStatus is the state of a tool call.
	ToolCallStatus = sdk.ToolCallStatus
	// ToolKind classifies what a tool call does (read, edit, execute, ...).
	ToolKind = sdk.ToolKind
	// SessionUpdate is the payload of a session/update notification.
	SessionUpdate = sdk.SessionUpdate
)

// Stop reasons.
const (
	StopEndTurn   = sdk.StopReasonEndTurn
	StopCancelled = sdk.StopReasonCancelled
	StopRefusal   = sdk.StopReasonRefusal
	StopMaxTokens = sdk.StopReasonMaxTokens
	// StopMaxTurnRequests: the turn hit its limit of model requests.
	StopMaxTurnRequests = sdk.StopReasonMaxTurnRequests
)

// Permission option kinds.
const (
	AllowOnce    = sdk.PermissionOptionKindAllowOnce
	AllowAlways  = sdk.PermissionOptionKindAllowAlways
	RejectOnce   = sdk.PermissionOptionKindRejectOnce
	RejectAlways = sdk.PermissionOptionKindRejectAlways
)

// Tool call states.
const (
	ToolPending    = sdk.ToolCallStatusPending
	ToolInProgress = sdk.ToolCallStatusInProgress
	ToolCompleted  = sdk.ToolCallStatusCompleted
	ToolFailed     = sdk.ToolCallStatusFailed
)

// Tool kinds.
const (
	ToolKindRead       = sdk.ToolKindRead
	ToolKindEdit       = sdk.ToolKindEdit
	ToolKindDelete     = sdk.ToolKindDelete
	ToolKindMove       = sdk.ToolKindMove
	ToolKindSearch     = sdk.ToolKindSearch
	ToolKindExecute    = sdk.ToolKindExecute
	ToolKindThink      = sdk.ToolKindThink
	ToolKindFetch      = sdk.ToolKindFetch
	ToolKindSwitchMode = sdk.ToolKindSwitchMode
	ToolKindOther      = sdk.ToolKindOther
)

// ProtocolVersion is the ACP protocol version Koinon speaks.
const ProtocolVersion = sdk.ProtocolVersionNumber

// Decision answers a permission request: the chosen option, or none to cancel the request.
type Decision struct {
	// OptionID is the selected option. Empty means the request is cancelled.
	OptionID string
}

// Choose returns the decision for the first option of the given kind, or a cancelling
// decision when the request offers none.
func Choose(req PermissionRequest, kinds ...PermissionOptionKind) Decision {
	for _, k := range kinds {
		for _, o := range req.Options {
			if o.Kind == k {
				return Decision{OptionID: string(o.OptionId)}
			}
		}
	}
	return Decision{}
}

// Handler receives what the agent sends on its own initiative. Methods may be called
// concurrently with each other and with the [Conn] methods.
type Handler interface {
	// SessionUpdate receives a session/update notification. Updates of one connection arrive
	// in order.
	SessionUpdate(ctx context.Context, n SessionNotification) error
	// RequestPermission answers a session/request_permission request.
	RequestPermission(ctx context.Context, req PermissionRequest) (Decision, error)
}

// ReadObserver is a [Handler] that also sees each session/update notification as the connection
// reads it off the agent's stream, before the SDK queues it for SessionUpdate. UpdateRead runs on
// the reading goroutine, so the stream waits for it; line is only valid during the call.
type ReadObserver interface {
	UpdateRead(line []byte)
}

// Conn is an ACP client connection to one harness process.
type Conn struct {
	c *sdk.ClientSideConnection
	t *tracker
}

// NewConn starts a client connection that writes requests to toAgent (the harness's stdin)
// and reads from fromAgent (its stdout). The connection ends when fromAgent returns an error
// or end-of-file. Cancelling ctx or calling [Conn.Close] releases a reader that is held back
// by a lagging handler; it does not close fromAgent, so the caller still ends the process.
func NewConn(ctx context.Context, h Handler, toAgent io.Writer, fromAgent io.Reader) *Conn {
	t := newTracker()
	obs, _ := h.(ReadObserver)
	c := &Conn{
		c: sdk.NewClientSideConnection(client{h: h, t: t}, toAgent, &countingReader{r: fromAgent, t: t, obs: obs}),
		t: t,
	}
	// A reader held back by waitLag sits inside the SDK's receive goroutine, which is also what
	// closes Done on a drop, so Done cannot be the only release: ctx and Close release it from
	// outside, and Done covers a connection that ends some other way.
	go func() {
		select {
		case <-ctx.Done():
		case <-c.c.Done():
		}
		t.abort()
		// The reader may still read and drop lines until the stream ends: report the total at
		// the end of the connection, not at the cancel. Waiting here cannot deadlock: nothing
		// else waits for this goroutine, and abort has released the reader.
		<-c.c.Done()
		t.reportDropped("acp: dropped notifications that no handler acts on")
	}()
	return c
}

// ReadErr returns [ErrLineTooLong] if the connection ended because the agent wrote a line
// that is too long, and nil otherwise.
func (c *Conn) ReadErr() error {
	c.t.mu.Lock()
	defer c.t.mu.Unlock()
	return c.t.readErr
}

// Close releases the reader if it is held back for a handler that lags. It does not end the
// connection by itself: that happens when the agent's stream ends.
func (c *Conn) Close() { c.t.abort() }

// Dropped returns how many lines the reader did not pass on to the SDK. The rule: every message
// without an id, except a valid session/update, is dropped, and so is every session/update with
// an id. That covers extension and unknown methods, session/update lines the SDK would reject, a
// session/update sent as a request (the SDK would run it outside the ordered queue), and request
// methods sent without an id (such as session/request_permission): a message without an id can
// get no answer. Before the drop, such a permission line reached the handler; now it is only
// counted here and reported in the log when the connection ends. The SDK queues each such line
// like an update, so passing them on would let a flood of them overflow its queue with no
// handler call to pace the reader by.
func (c *Conn) Dropped() int64 { return c.t.dropped.Load() }

// Done is closed when the connection has ended.
func (c *Conn) Done() <-chan struct{} { return c.c.Done() }

// WaitUpdates waits until the connection has ended and every session update the agent sent
// has been handed to the [Handler]. When a connection drops, the SDK fails pending calls
// first and delivers the updates received before the drop afterwards; waiting for them keeps
// what the handler records in the agent's order. It returns false if ctx ends first.
func (c *Conn) WaitUpdates(ctx context.Context) bool {
	select {
	case <-c.t.drained:
		return true
	case <-ctx.Done():
		return false
	}
}

// SetLogger sets the logger for protocol-level events, such as the connection closing.
func (c *Conn) SetLogger(l *slog.Logger) {
	c.t.log.Store(l)
	c.c.SetLogger(l)
}

// Initialize negotiates the protocol version and returns the agent's capabilities.
func (c *Conn) Initialize(ctx context.Context) (InitializeResponse, error) {
	return c.c.Initialize(ctx, sdk.InitializeRequest{
		ProtocolVersion: ProtocolVersion,
		ClientInfo:      &sdk.Implementation{Name: "koinon-agentd", Version: project.Version},
	})
}

// NewSession starts a session working in cwd, an absolute path inside the sandbox. MCP
// servers come from the harness's own configuration (ADR 0048), so none are passed here.
func (c *Conn) NewSession(ctx context.Context, cwd string) (SessionID, error) {
	r, err := c.c.NewSession(ctx, sdk.NewSessionRequest{Cwd: cwd, McpServers: []sdk.McpServer{}})
	if err != nil {
		return "", err
	}
	return r.SessionId, nil
}

// LoadSession loads a stored session. The agent replays its history as session updates
// before the call returns.
func (c *Conn) LoadSession(ctx context.Context, id SessionID, cwd string) error {
	_, err := c.c.LoadSession(ctx, sdk.LoadSessionRequest{SessionId: id, Cwd: cwd, McpServers: []sdk.McpServer{}})
	return err
}

// ModelOption is the session configuration option that selects the model (ACP session config
// options, category "model"); OpenCode v2 has no session/set_model.
const ModelOption = "model"

// SetModel selects the session's model through session/set_config_option. It fails unless the
// agent's answer shows model as the option's current value, so a caller never runs on a model
// the harness chose for itself.
func (c *Conn) SetModel(ctx context.Context, id SessionID, model string) error {
	r, err := c.c.SetSessionConfigOption(ctx, sdk.SetSessionConfigOptionRequest{
		ValueId: &sdk.SetSessionConfigOptionValueId{
			SessionId: id, ConfigId: ModelOption, Value: sdk.SessionConfigValueId(model),
		},
	})
	if err != nil {
		return err
	}
	for _, o := range r.ConfigOptions {
		if o.Select != nil && o.Select.Id == ModelOption {
			if string(o.Select.CurrentValue) != model {
				return fmt.Errorf("acp: the agent did not select model %q", model)
			}
			return nil
		}
	}
	return fmt.Errorf("acp: the agent reports no %q option after selecting %q", ModelOption, model)
}

// Prompt sends a user message and blocks until the turn ends.
func (c *Conn) Prompt(ctx context.Context, id SessionID, text string) (StopReason, error) {
	return c.PromptMeta(ctx, id, text, nil)
}

// PromptMeta is Prompt with meta in the request's _meta (for example a traceparent, ADR 0074).
func (c *Conn) PromptMeta(ctx context.Context, id SessionID, text string, meta map[string]any) (StopReason, error) {
	var m sdk.Meta
	if meta != nil {
		var err error
		if m, err = sdk.NewMeta(meta); err != nil {
			return "", fmt.Errorf("acp: encode prompt _meta: %w", err)
		}
	}
	r, err := c.c.Prompt(ctx, sdk.PromptRequest{Meta: m, SessionId: id, Prompt: []sdk.ContentBlock{sdk.TextBlock(text)}})
	if err != nil {
		return "", err
	}
	return r.StopReason, nil
}

// Cancel asks the agent to end the session's current turn; the pending [Conn.Prompt] then
// returns [StopCancelled].
func (c *Conn) Cancel(ctx context.Context, id SessionID) error {
	return c.c.Cancel(ctx, sdk.CancelNotification{SessionId: id})
}

// Update is the part of a session update Koinon looks at, flattened.
type Update struct {
	// Kind is the update's discriminator, for example "agent_message_chunk" or "tool_call".
	Kind string
	// Text is the text of a user, agent or thought message chunk.
	Text string
	// ToolCallID, ToolTitle and ToolStatus describe a tool_call or tool_call_update.
	ToolCallID string
	ToolTitle  string
	ToolStatus ToolCallStatus
	// Commands are the names in an available_commands_update.
	Commands []string
}

// Flatten extracts the fields of n that Koinon records.
func Flatten(n SessionNotification) Update {
	u := n.Update
	switch {
	case u.UserMessageChunk != nil:
		return Update{Kind: "user_message_chunk", Text: text(u.UserMessageChunk.Content)}
	case u.AgentMessageChunk != nil:
		return Update{Kind: "agent_message_chunk", Text: text(u.AgentMessageChunk.Content)}
	case u.AgentThoughtChunk != nil:
		return Update{Kind: "agent_thought_chunk", Text: text(u.AgentThoughtChunk.Content)}
	case u.ToolCall != nil:
		return Update{
			Kind: "tool_call", ToolCallID: string(u.ToolCall.ToolCallId),
			ToolTitle: u.ToolCall.Title, ToolStatus: u.ToolCall.Status,
		}
	case u.ToolCallUpdate != nil:
		up := Update{Kind: "tool_call_update", ToolCallID: string(u.ToolCallUpdate.ToolCallId)}
		// A null member leaves the stored value unchanged in a tool_call_update (ACP v1), so
		// Value reads it as absent, the same as a missing member.
		if t, ok := u.ToolCallUpdate.Title.Value(); ok {
			up.ToolTitle = t
		}
		if s, ok := u.ToolCallUpdate.Status.Value(); ok {
			up.ToolStatus = s
		}
		return up
	case u.AvailableCommandsUpdate != nil:
		up := Update{Kind: "available_commands_update", Commands: []string{}}
		for _, c := range u.AvailableCommandsUpdate.AvailableCommands {
			up.Commands = append(up.Commands, c.Name)
		}
		return up
	default:
		return Update{Kind: "other"}
	}
}

func text(b sdk.ContentBlock) string {
	if b.Text != nil {
		return b.Text.Text
	}
	return ""
}

// JSONValue decodes a free-form member, such as the rawInput or rawOutput of a tool call, into
// the value encoding/json gives for an any (map[string]any, []any, string, float64, bool). It
// returns nil when the member is absent, null or not valid JSON. The SDK keeps such members as
// the agent wrote them (json.RawMessage); code that type-switches on the value or marshals it
// with sorted keys decodes it here first.
func JSONValue(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}

// Text concatenates the text of the updates of the given kind.
func Text(updates []Update, kind string) string {
	var b strings.Builder
	for _, u := range updates {
		if u.Kind == kind {
			b.WriteString(u.Text)
		}
	}
	return b.String()
}

// ErrUnsupported answers the client methods Koinon does not offer (file system, terminals).
var ErrUnsupported = errors.New("acp: not supported by koinon-agentd; the harness works on its own sandbox file system")

// client adapts a Handler to the SDK's Client interface.
type client struct {
	h Handler
	t *tracker
}

var _ sdk.Client = client{}

// SessionUpdate hands n to the handler with the kind evidence the reader took for it (see
// [SentKind]). The SDK dispatches notifications one at a time, in the order the reader counted
// them, so the oldest pending entry is n's; the digest confirms it. Only queued notifications
// come here: classify drops a session/update sent as a request, which the SDK would run beside
// the queue.
//
// A call with no pending entry is not one the reader counted (classify no longer matches the
// SDK's dispatch). It gets no evidence, so the leak guard fails closed, and it does not count as
// handled, so the drain does not fire before the counted updates are done.
func (c client) SessionUpdate(ctx context.Context, n sdk.SessionNotification) error {
	s, counted := c.t.head()
	if !counted {
		return c.h.SessionUpdate(ctx, n)
	}
	defer c.t.handled()
	if s != nil {
		ctx = context.WithValue(ctx, sentKindKey{}, s.confirm(n))
	}
	return c.h.SessionUpdate(ctx, n)
}

// maxNotificationLag is how many notifications may be read from the agent but not yet
// processed. The SDK queues 1024 notifications (session/update and every other method without
// an id, except $/cancel_request) between its reader and one dispatching goroutine, and closes
// the connection when a burst overflows the queue, so the reader holds the stream (and so the
// harness, through the pipe) at half of that until the handler catches up.
const maxNotificationLag = 512

// tracker follows the notifications read from the agent. Two things come out of it: when every
// session/update of an ended connection has reached the handler (drained), and how far the
// handler lags behind the reader, to hold the reader back.
//
// The SDK dispatches notifications in order, so the oldest unhandled session/update marks the
// head of the SDK's queue: every notification read after it is still queued, and everything
// before it is done. Only session/update runs the handler; every other notification does
// nothing, and the reader drops it (see notifOther) so that it never takes a queue slot. The
// queue then holds updates only, and each one is tracked.
type tracker struct {
	mu      sync.Mutex
	cond    *sync.Cond
	seq     int64     // notifications read so far
	pend    []pending // each session/update read and not yet handled, oldest first
	read    int64     // session/updates the SDK will dispatch
	done    int64     // session/updates handled
	eof     bool
	readErr error // set when the reader ended the stream itself, not the agent
	aborted bool
	drained chan struct{}
	dropped atomic.Int64 // notifications the reader did not pass on (see notifOther)

	firstDrop dropInfo // the first dropped line, for the log lines; guarded by mu

	log atomic.Pointer[slog.Logger] // the logger [Conn.SetLogger] gave the SDK; nil is slog.Default
}

// dropWarnThreshold is the SDK's notification queue size. The reader logs once, mid-run, when
// the drops reach it: a harness that floods without limit would otherwise show only in the log
// line at the end of the connection.
const dropWarnThreshold = 1024

// maxDropMethodBytes caps the method name in the drop log.
const maxDropMethodBytes = 100

// reportDropped logs the drop count with the first drop's method and class. It never logs line
// content, which can hold user data, and it does not hold t.mu while it logs.
func (t *tracker) reportDropped(msg string) {
	n := t.dropped.Load()
	if n == 0 {
		return
	}
	t.mu.Lock()
	first := t.firstDrop
	t.mu.Unlock()
	l := t.log.Load()
	if l == nil {
		l = slog.Default()
	}
	l.Warn(msg, "count", n, "first_method", first.method, "first_class", first.class)
}

// clientRequestMethods are the SDK's client-side methods that are requests: they need an id to
// be answered. Sent without one they are protocol breaks, and the reader drops them.
var clientRequestMethods = map[string]bool{
	sdk.ClientMethodSessionRequestPermission: true,
	sdk.ClientMethodFsReadTextFile:           true,
	sdk.ClientMethodFsWriteTextFile:          true,
	sdk.ClientMethodTerminalCreate:           true,
	sdk.ClientMethodTerminalKill:             true,
	sdk.ClientMethodTerminalOutput:           true,
	sdk.ClientMethodTerminalRelease:          true,
	sdk.ClientMethodTerminalWaitForExit:      true,
	sdk.ClientMethodElicitationCreate:        true,
	sdk.ClientMethodMcpMessage:               true,
}

// truncateMethod cuts s to at most n bytes at a rune boundary.
func truncateMethod(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// dropInfo says what the first dropped line was. It holds the method name only, never content.
type dropInfo struct{ method, class string }

func (t *tracker) noteFirstDrop(line []byte) {
	var m struct {
		ID     *json.RawMessage `json:"id"`
		Method string           `json:"method"`
	}
	_ = json.Unmarshal(line, &m)
	d := dropInfo{method: truncateMethod(m.Method, maxDropMethodBytes), class: "unhandled method"}
	switch {
	case m.Method == sdk.ClientMethodSessionUpdate && m.ID != nil:
		d.class = "session/update with id"
	case m.Method == sdk.ClientMethodSessionUpdate:
		d.class = "rejected session/update"
	case clientRequestMethods[m.Method]:
		d.class = "request without id"
	}
	t.mu.Lock()
	t.firstDrop = d
	t.mu.Unlock()
}

func newTracker() *tracker {
	t := &tracker{drained: make(chan struct{})}
	t.cond = sync.NewCond(&t.mu)
	return t
}

func (t *tracker) update(f func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	f()
	t.cond.Broadcast()
	if t.eof && t.done >= t.read {
		select {
		case <-t.drained:
		default:
			close(t.drained)
		}
	}
}

// pending is a session/update read and not yet handled: its seq, and for a tool update the kind
// evidence (nil for another update).
type pending struct {
	seq  int64
	sent *sentKind
}

// notified records a session/update read, which the SDK hands to SessionUpdate, with its kind
// evidence.
func (t *tracker) notified(sent *sentKind) {
	t.update(func() {
		t.seq++
		t.read++
		t.pend = append(t.pend, pending{seq: t.seq, sent: sent})
	})
}

// head returns the kind evidence of the oldest unhandled update: the one the SDK dispatches now.
// ok is false when no update is pending.
func (t *tracker) head() (sent *sentKind, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.pend) == 0 {
		return nil, false
	}
	return t.pend[0].sent, true
}

func (t *tracker) handled() {
	t.update(func() {
		t.done++
		if len(t.pend) > 0 {
			t.pend = t.pend[1:]
		}
	})
}

// abort releases a reader held by waitLag: nothing more will be handled.
func (t *tracker) abort() { t.update(func() { t.aborted = true }) }

// waitLag blocks until reading one more notification would leave fewer than maxNotificationLag
// queued behind the oldest unhandled update, or until abort.
func (t *tracker) waitLag() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.pend) > 0 && t.seq-t.pend[0].seq+1 >= maxNotificationLag && !t.aborted {
		t.cond.Wait()
	}
}

// countingReader passes the agent's output through, one line per Read, and counts its
// notifications. The SDK reads lines in order and queues each notification before it reads the
// next, so once Read has returned an error every counted notification is queued. Because a Read
// never returns more than one line, the reader can stop between two notifications: it waits
// while maxNotificationLag are queued behind an unhandled update, which slows the harness to
// the handler's pace instead of overflowing the SDK's queue.
type countingReader struct {
	r   io.Reader
	t   *tracker
	obs ReadObserver

	br   *bufio.Reader
	out  []byte // the rest of the line being handed out
	fail error  // the error to return once out is empty
}

// counted accounts for one notification line and reports whether the line goes on to the SDK.
// The observer runs before the wait, so the number of updates it has seen ahead of the handler
// does not grow with the lag: the leak guard counts them against what the gateway has reported
// (taint.go).
func (cr *countingReader) counted(line []byte, kind notificationKind, sent *sentKind) bool {
	switch kind {
	case notifNone:
		return true
	case notifOther:
		// The reader is the only writer of the counter: record the first drop before it counts.
		if cr.t.dropped.Load() == 0 {
			cr.t.noteFirstDrop(line)
		}
		if cr.t.dropped.Add(1) == dropWarnThreshold {
			cr.t.reportDropped("acp: dropping notifications that no handler acts on")
		}
		return false
	}
	if cr.obs != nil {
		cr.obs.UpdateRead(line)
	}
	cr.t.waitLag()
	cr.t.notified(sent)
	return true
}

func (cr *countingReader) Read(p []byte) (int, error) {
	if len(cr.out) == 0 {
		if cr.fail != nil {
			return 0, cr.fail
		}
		cr.next()
	}
	n := copy(p, cr.out)
	cr.out = cr.out[n:]
	if len(cr.out) == 0 && cr.fail != nil {
		return n, cr.fail
	}
	return n, nil
}

// maxLineBytes is the longest line the SDK reads (maxBufSize of its receive loop in connection.go).
const maxLineBytes = 10 << 20

// ErrLineTooLong is what [Conn.ReadErr] returns when the agent wrote a line longer than the SDK
// reads (10 MiB). The SDK then sees a failed stream and reports the peer as disconnected, so the
// caller asks ReadErr to tell that apart from a harness that exited.
var ErrLineTooLong = errors.New("acp: a line from the agent exceeds the size limit")

// next reads one line (or what is left at the end of the stream) into cr.out. A notification
// that no handler would act on is dropped here and the next line is read instead (see
// [notifOther]), so cr.out is empty only when cr.fail is set.
func (cr *countingReader) next() {
	if cr.br == nil {
		cr.br = bufio.NewReaderSize(cr.r, 64<<10)
	}
	for len(cr.out) == 0 && cr.fail == nil {
		cr.readLine()
	}
}

// readLine reads one line into cr.out, or leaves cr.out empty when it dropped the line.
func (cr *countingReader) readLine() {
	var line []byte
	for {
		chunk, err := cr.br.ReadSlice('\n')
		line = append(line, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			if len(line) >= maxLineBytes {
				// The SDK would refuse the line at the same size (ErrTooLong); stop before the
				// harness makes agentd buffer more than that.
				cr.fail = ErrLineTooLong
				cr.t.update(func() { cr.t.eof = true; cr.t.readErr = ErrLineTooLong })
				return
			}
			continue
		}
		if err != nil {
			cr.fail = err
			if len(line) > 0 {
				if kind, sent := classify(line); !cr.counted(line, kind, sent) {
					line = nil
				}
			}
			cr.t.update(func() { cr.t.eof = true })
		} else if kind, sent := classify(line); !cr.counted(line[:len(line)-1], kind, sent) {
			line = nil
		}
		break
	}
	cr.out = line
}

type notificationKind int

const (
	notifNone   notificationKind = iota // not queued by the SDK: a response, a request, a cancel or garbage
	notifOther                          // dropped: no id and not a valid session/update (a request method without an id can get no answer), or a session/update with an id
	notifUpdate                         // queued, and handed to SessionUpdate
)

// classify tells what the SDK does with line, decoding it as the SDK's receive loop does
// (anyMessage in connection.go). A line that does not decode is dropped there. A message
// without an id (a JSON null is none) and a method is queued, except $/cancel_request, which is
// handled at once. A session/update whose params fail to decode or validate is answered with
// InvalidParams and never reaches the handler, so it counts as other: waiting for a handler
// call that never comes would hold the reader forever.
//
// A session/update with an id (not null) is dropped too. ACP makes it a notification; the SDK
// takes a message with an id and a method as a request and runs it at once, beside the queue.
// It would reach SessionUpdate out of order and without a pending entry of its own (see
// [client.SessionUpdate]). The peer gets no answer for that id (v0.13.5 answered result null);
// a follow-up can answer -32601 by passing the SDK a line with the same id and an unknown method.
//
// Every other message without an id is dropped. The SDK would hand such a line to a client method
// (it does not check for an id): a request method sent without an id, such as
// session/request_permission, would run the handler, but no answer can go back, and the dispatcher
// waits for the handler. For notifications the drop is right only while [client] implements
// neither sdk.ExtensionMethodHandler nor sdk.ClientUnstableAuthStatusUpdate, and while its
// CompleteElicitation ignores every call; TestClientImplementsNoNotificationHandler
// (acp_internal_test.go) fails when that changes. Add the method to the session/update case here
// when you do.
//
// For a tool_call or tool_call_update, classify also returns the kind as the harness sent it,
// taken from the same params (see [SentKind]); it is nil for every other line.
func classify(line []byte) (notificationKind, *sentKind) {
	var m struct {
		JSONRPC string            `json:"jsonrpc"`
		ID      *json.RawMessage  `json:"id,omitempty"`
		Method  string            `json:"method,omitempty"`
		Params  json.RawMessage   `json:"params,omitempty"`
		Result  json.RawMessage   `json:"result,omitempty"`
		Error   *sdk.RequestError `json:"error,omitempty"`
	}
	if json.Unmarshal(line, &m) != nil || m.Method == "" || m.Method == "$/cancel_request" {
		return notifNone, nil
	}
	if m.ID != nil {
		// A session/update sent with an id is a request. The SDK runs it on a goroutine of its
		// own, outside the ordered queue, and it would call SessionUpdate with no queue entry
		// of its own: it would take the entry of a queued update and count as handled.
		if m.Method == sdk.ClientMethodSessionUpdate {
			return notifOther, nil
		}
		return notifNone, nil
	}
	if m.Method != sdk.ClientMethodSessionUpdate {
		return notifOther, nil
	}
	var n sdk.SessionNotification
	if json.Unmarshal(m.Params, &n) != nil || n.Validate() != nil {
		return notifOther, nil
	}
	return notifUpdate, decodeSentKind(m.Params, n)
}

func (c client) RequestPermission(ctx context.Context, req sdk.RequestPermissionRequest) (sdk.RequestPermissionResponse, error) {
	d, err := c.h.RequestPermission(ctx, req)
	if err != nil {
		return sdk.RequestPermissionResponse{}, err
	}
	if d.OptionID == "" {
		return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeCancelled()}, nil
	}
	return sdk.RequestPermissionResponse{
		Outcome: sdk.NewRequestPermissionOutcomeSelected(sdk.PermissionOptionId(d.OptionID)),
	}, nil
}

func (client) ReadTextFile(context.Context, sdk.ReadTextFileRequest) (sdk.ReadTextFileResponse, error) {
	return sdk.ReadTextFileResponse{}, ErrUnsupported
}

func (client) WriteTextFile(context.Context, sdk.WriteTextFileRequest) (sdk.WriteTextFileResponse, error) {
	return sdk.WriteTextFileResponse{}, ErrUnsupported
}

func (client) CreateTerminal(context.Context, sdk.CreateTerminalRequest) (sdk.CreateTerminalResponse, error) {
	return sdk.CreateTerminalResponse{}, ErrUnsupported
}

func (client) KillTerminal(context.Context, sdk.KillTerminalRequest) (sdk.KillTerminalResponse, error) {
	return sdk.KillTerminalResponse{}, ErrUnsupported
}

func (client) TerminalOutput(context.Context, sdk.TerminalOutputRequest) (sdk.TerminalOutputResponse, error) {
	return sdk.TerminalOutputResponse{}, ErrUnsupported
}

func (client) ReleaseTerminal(context.Context, sdk.ReleaseTerminalRequest) (sdk.ReleaseTerminalResponse, error) {
	return sdk.ReleaseTerminalResponse{}, ErrUnsupported
}

// CreateElicitation refuses every elicitation/create. Initialize advertises no elicitation mode
// (clientCapabilities.elicitation is unset): a run has no user who can fill in a form or open a
// URL. The ACP spec gives the answer for a request in a mode the client has not advertised:
// JSON-RPC -32602, Invalid params (https://agentclientprotocol.com/protocol/v1/elicitation).
func (client) CreateElicitation(context.Context, sdk.CreateElicitationRequest) (sdk.CreateElicitationResponse, error) {
	return sdk.CreateElicitationResponse{}, sdk.NewInvalidParams(map[string]string{
		"error": "koinon-agentd advertises no elicitation mode",
	})
}

// CompleteElicitation ignores the notification. The client accepts no elicitation, so every id
// is unknown, and the spec says that the client ignores an unknown id. The reader drops
// elicitation/complete before the SDK sees it (see classify); this method is the answer if a
// line reaches the SDK all the same.
func (client) CompleteElicitation(context.Context, sdk.CompleteElicitationNotification) error {
	return nil
}

func (client) WaitForTerminalExit(context.Context, sdk.WaitForTerminalExitRequest) (sdk.WaitForTerminalExitResponse, error) {
	return sdk.WaitForTerminalExitResponse{}, ErrUnsupported
}

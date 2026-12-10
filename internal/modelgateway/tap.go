// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sync"

	"github.com/stateracloud/koinon/internal/modelformat"
)

// The usage tap reads a response as it passes and keeps no body: an SSE parser that holds one line at
// a time (at most maxLine), and for a response that is not a stream, or a Responses data line longer
// than that, a scanner that holds the one "usage" object. Neither buffers a response.

// Reasons a record is marked failed (UsageRecord.Error). They are fixed strings, never provider text.
const (
	failUpstream = "Upstream" // the upstream cut the stream, or ended it with an error event
	failCanceled = "Canceled" // the client left before the response ended
)

// maxLine bounds one SSE line the tap holds. A usage or error event of the chat completions and
// Messages formats is a few hundred bytes, so a longer line of theirs is skipped, not parsed. A
// Responses terminal event carries the whole response (its output, the echoed instructions and tools)
// and has no bound but the request limits: a longer data line of that format is scanned as it passes
// for its type and response.usage (usageScan), which keeps at most maxUsageObject bytes.
const maxLine = 1 << 20

// maxUsageObject bounds the "usage" object the JSON scanner keeps.
const maxUsageObject = 64 << 10

// counts is the usage as the provider reported it, in the record's disjoint buckets.
type counts struct {
	in, out, cacheRead, cacheWrite, reasoning int64
	rawOut                                    int64 // the output as reported, thinking included
	inKnown, outKnown, reasoningKnown         bool
}

// wireUsage is the union of the two formats' usage objects. A nil field was not reported.
type wireUsage struct {
	// Chat completions: totals, with the parts in details.
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
	PromptDetails    *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	// Messages: input excludes the cache, output includes the thinking.
	// Responses: the same names, but input includes the cache read (input_tokens_details), and
	// output includes the reasoning (output_tokens_details.reasoning_tokens).
	InputTokens   *int64 `json:"input_tokens"`
	OutputTokens  *int64 `json:"output_tokens"`
	CacheCreation *int64 `json:"cache_creation_input_tokens"`
	CacheRead     *int64 `json:"cache_read_input_tokens"`
	InputDetails  *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputDetails *struct {
		ThinkingTokens  *int64 `json:"thinking_tokens"`
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

// merge folds w into c. A later event carries the cumulative value of what it reports and nothing
// for what it does not, so a field present replaces and a field absent stays.
func (c *counts) merge(f modelformat.Format, w *wireUsage) {
	if w == nil {
		return
	}
	switch f {
	case modelformat.Anthropic:
		if w.InputTokens != nil {
			c.in, c.inKnown = nonNeg(*w.InputTokens), true
		}
		if w.CacheRead != nil {
			c.cacheRead = nonNeg(*w.CacheRead)
		}
		if w.CacheCreation != nil {
			c.cacheWrite = nonNeg(*w.CacheCreation)
		}
		if w.OutputTokens != nil {
			c.rawOut, c.outKnown = nonNeg(*w.OutputTokens), true
			if w.OutputDetails != nil && w.OutputDetails.ThinkingTokens != nil {
				c.reasoning, c.reasoningKnown = nonNeg(*w.OutputDetails.ThinkingTokens), true
			}
		}
	case modelformat.Responses:
		// A Responses usage is never a delta: each is the whole object of one response, so its details
		// replace the earlier ones, and a detail it does not carry is zero. Kept from an earlier event,
		// a cached count larger than this input made the input negative.
		if w.InputTokens != nil {
			total := nonNeg(*w.InputTokens)
			c.cacheRead = 0
			if w.InputDetails != nil && w.InputDetails.CachedTokens != nil {
				c.cacheRead = min(nonNeg(*w.InputDetails.CachedTokens), total)
			}
			c.in, c.inKnown = total-c.cacheRead, true
		}
		if w.OutputTokens != nil {
			total := nonNeg(*w.OutputTokens)
			c.reasoning, c.reasoningKnown = 0, false
			if w.OutputDetails != nil && w.OutputDetails.ReasoningTokens != nil {
				c.reasoning, c.reasoningKnown = min(nonNeg(*w.OutputDetails.ReasoningTokens), total), true
			}
			c.rawOut, c.outKnown = total, true
		}
	default:
		if w.PromptTokens != nil {
			total := nonNeg(*w.PromptTokens)
			if w.PromptDetails != nil && w.PromptDetails.CachedTokens != nil {
				c.cacheRead = min(nonNeg(*w.PromptDetails.CachedTokens), total)
			}
			c.in, c.inKnown = total-c.cacheRead, true
		}
		if w.CompletionTokens != nil {
			total := nonNeg(*w.CompletionTokens)
			if w.CompletionDetails != nil && w.CompletionDetails.ReasoningTokens != nil {
				c.reasoning, c.reasoningKnown = min(nonNeg(*w.CompletionDetails.ReasoningTokens), total), true
			}
			c.rawOut, c.outKnown = total, true
		}
	}
	// The thinking is part of the output the provider reported; the record's buckets are disjoint.
	// Computed from the raw value each time, so a later event that reports no output cannot subtract twice.
	if c.outKnown {
		c.out = c.rawOut
		if c.reasoningKnown {
			c.out = max(c.rawOut-c.reasoning, 0)
		}
	}
}

func nonNeg(n int64) int64 { return max(n, 0) }

// tap is what a response body is read through. feed gets every chunk read; end is told once how the
// body ended.
type tap interface {
	feed(p []byte)
	// result returns the counts read and whether the response ended the way its format ends it: a
	// stream with its terminator and no error event; a JSON body that was read to its end.
	result() (c counts, complete bool)
}

// sseTap reads a server-sent event stream of one format.
type sseTap struct {
	format modelformat.Format

	line     []byte
	overflow bool
	big      *usageScan // the scan of a Responses data line longer than maxLine
	event    string     // the last "event:" field
	c        counts
	done     bool // the terminator was seen: [DONE], or Messages' message_stop
	errEvent bool // an error event was seen
}

func newSSETap(f modelformat.Format) *sseTap { return &sseTap{format: f} }

var dataField = []byte("data:")

func (t *sseTap) feed(p []byte) {
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			t.hold(p)
			return
		}
		t.hold(p[:i])
		t.endLine()
		p = p[i+1:]
	}
}

func (t *sseTap) hold(p []byte) {
	if t.big != nil {
		t.big.feed(p)
		return
	}
	if t.overflow {
		return
	}
	if len(t.line)+len(p) > maxLine {
		t.overflow = true
		// A Responses data line this long is a terminal event with a large response: its usage is read
		// by a scan of the line as it passes, which holds the usage object only.
		head, rest := t.line, p
		if n := min(len(dataField)-len(head), len(rest)); n > 0 {
			head, rest = append(head, rest[:n]...), rest[n:]
		}
		if v, ok := bytes.CutPrefix(head, dataField); ok && t.format == modelformat.Responses {
			t.big = newUsageScan("response", "usage")
			t.big.feed(v)
			t.big.feed(rest)
		}
		t.line = t.line[:0]
		return
	}
	t.line = append(t.line, p...)
}

func (t *sseTap) endLine() {
	line, overflow, big := bytes.TrimSuffix(t.line, []byte("\r")), t.overflow, t.big
	t.overflow, t.big = false, nil
	defer func() { t.line = t.line[:0] }()
	if big != nil {
		t.terminal(string(big.typ), big.read())
		return
	}
	if overflow {
		return
	}
	if len(line) == 0 {
		t.event = "" // a blank line ends the event
		return
	}
	name, value, _ := bytes.Cut(line, []byte(":"))
	value = bytes.TrimPrefix(value, []byte(" "))
	switch string(name) {
	case "event":
		t.event = string(value)
		if t.event == "error" {
			t.errEvent = true
		}
	case "data":
		t.data(value)
	}
}

// streamEvent is the part of an event the tap reads. Error is present on an error event of both
// formats and on an aggregator's error line.
type streamEvent struct {
	Type    string                      `json:"type"`
	Message *struct{ Usage *wireUsage } `json:"message"`
	Usage   *wireUsage                  `json:"usage"`
	Error   json.RawMessage             `json:"error"`
	// Response is the response object of a Responses event; its usage is read on a terminal event.
	Response *struct{ Usage *wireUsage } `json:"response"`
}

// The terminal events of a Responses stream (OpenAI's streaming reference). Each carries the
// response with its usage; a stream need not send [DONE] after it.
const (
	responseCompleted  = "response.completed"
	responseIncomplete = "response.incomplete"
	responseFailed     = "response.failed"
)

func (t *sseTap) data(v []byte) {
	if string(v) == "[DONE]" {
		t.done = true
		return
	}
	// Most events are text deltas: only an event that mentions usage or an error, or Messages' or
	// Responses' last one, is parsed.
	if !bytes.Contains(v, []byte(`"usage"`)) && !bytes.Contains(v, []byte(`"error"`)) && !bytes.Contains(v, []byte("message_stop")) &&
		!bytes.Contains(v, []byte(responseCompleted)) && !bytes.Contains(v, []byte(responseIncomplete)) &&
		!bytes.Contains(v, []byte(responseFailed)) {
		return
	}
	var ev streamEvent
	if json.Unmarshal(v, &ev) != nil {
		return
	}
	if len(ev.Error) > 0 && string(ev.Error) != "null" {
		t.errEvent = true
	}
	if ev.Type == "error" {
		t.errEvent = true
	}
	if t.format == modelformat.Responses {
		var u *wireUsage
		if ev.Response != nil {
			u = ev.Response.Usage
		}
		t.terminal(ev.Type, u)
		return
	}
	if ev.Type == "message_stop" {
		t.done = true
	}
	if ev.Message != nil {
		t.c.merge(t.format, ev.Message.Usage)
	}
	if ev.Usage != nil {
		t.c.merge(t.format, ev.Usage)
		// A chat completions stream that carried its usage ended, whether or not the provider sent
		// [DONE] after it.
		if t.format != modelformat.Anthropic {
			t.done = true
		}
	}
}

// terminal reads a Responses event of type typ whose response carries u. The usage is on the terminal
// event's response only. An incomplete response (its output limit or a content filter) ended as the
// API ends it, as a chat completion with finish_reason "length" does; a failed one is failed, with the
// usage it carries.
func (t *sseTap) terminal(typ string, u *wireUsage) {
	switch typ {
	case responseCompleted, responseIncomplete, responseFailed:
		t.c.merge(t.format, u)
		t.done = true
		if typ == responseFailed {
			t.errEvent = true
		}
	}
}

func (t *sseTap) result() (counts, bool) { return t.c, t.done && !t.errEvent }

// usageScan reads a JSON value as it passes and keeps only the object at one key path (the usage) and
// the string value of the top-level "type". It holds at most maxUsageObject bytes, whatever the size
// of the value.
type usageScan struct {
	path []string // the keys from the top level to the usage object; at most maxPath

	depth     int
	inStr     bool
	esc       bool
	strKind   int // what the string being read is: strOther, strKey or strType
	key       []byte
	keys      [maxPath + 1]string // keys[d]: the last key read in the object at depth d
	isObj     [maxPath + 1]bool   // isObj[d]: the container at depth d is an object
	expectKey [maxPath + 1]bool   // expectKey[d]: the next string at depth d is a key
	capturing bool
	usage     []byte
	tooLong   bool
	done      bool // the usage object was read whole
	typ       []byte
	sawStart  bool
}

const (
	maxPath = 2  // the deepest usage: response.usage of a Responses event
	maxKey  = 64 // a longer key or type is cut; it matches none of the names read
)

const (
	strOther = iota
	strKey
	strType
)

func newUsageScan(path ...string) *usageScan { return &usageScan{path: path} }

func (s *usageScan) feed(p []byte) {
	for _, ch := range p {
		if s.capturing {
			if len(s.usage) < maxUsageObject {
				s.usage = append(s.usage, ch)
			} else {
				s.tooLong = true
			}
		}
		if s.inStr {
			s.str(ch)
			continue
		}
		switch ch {
		case '"':
			s.inStr = true
			switch d := s.depth; {
			case d >= 1 && d <= maxPath && s.isObj[d] && s.expectKey[d]:
				s.strKind, s.expectKey[d], s.key = strKey, false, s.key[:0]
			case d == 1 && s.isObj[1] && s.keys[1] == "type" && s.typ == nil:
				s.strKind, s.typ = strType, make([]byte, 0, 32)
			default:
				s.strKind = strOther
			}
		case '{', '[':
			s.depth++
			s.sawStart = true
			if s.depth <= maxPath {
				s.isObj[s.depth], s.expectKey[s.depth], s.keys[s.depth] = ch == '{', ch == '{', ""
			}
			if ch == '{' && s.depth == len(s.path)+1 && s.onPath() && !s.capturing && s.usage == nil {
				s.capturing, s.usage = true, append(make([]byte, 0, 256), '{')
			}
		case '}', ']':
			s.depth--
			if s.capturing && s.depth == len(s.path) {
				s.capturing, s.done = false, true
			}
		case ',':
			if s.depth >= 1 && s.depth <= maxPath {
				s.expectKey[s.depth] = s.isObj[s.depth]
			}
		}
	}
}

func (s *usageScan) str(ch byte) {
	switch {
	case s.esc:
		s.esc = false
		return
	case ch == '\\':
		s.esc = true
		return
	case ch == '"':
		s.inStr = false
		if s.strKind == strKey {
			s.keys[s.depth] = string(s.key)
		}
		s.strKind = strOther
		return
	}
	switch s.strKind {
	case strKey:
		if len(s.key) < maxKey {
			s.key = append(s.key, ch)
		}
	case strType:
		if len(s.typ) < maxKey {
			s.typ = append(s.typ, ch)
		}
	}
}

// onPath reports whether the objects open now are those of the path.
func (s *usageScan) onPath() bool {
	for i, k := range s.path {
		if !s.isObj[i+1] || s.keys[i+1] != k {
			return false
		}
	}
	return true
}

// read returns the usage object, nil when the value had none or it was too long to keep.
func (s *usageScan) read() *wireUsage {
	if !s.done || s.tooLong {
		return nil
	}
	var w wireUsage
	if json.Unmarshal(s.usage, &w) != nil {
		return nil
	}
	return &w
}

// jsonTap reads the top-level "usage" object of a JSON body.
type jsonTap struct {
	format modelformat.Format
	scan   *usageScan
}

func newJSONTap(f modelformat.Format) *jsonTap {
	return &jsonTap{format: f, scan: newUsageScan("usage")}
}

func (t *jsonTap) feed(p []byte) { t.scan.feed(p) }

// result reports a body complete when it was a whole top-level value.
func (t *jsonTap) result() (counts, bool) {
	var c counts
	c.merge(t.format, t.scan.read())
	s := t.scan
	return c, s.sawStart && s.depth == 0 && !s.inStr
}

// tapBody is a response body that reports to its tap and tells finish how the response ended, once.
type tapBody struct {
	rc     io.ReadCloser
	tap    tap
	finish func(c counts, complete bool, readErr error, bytes int64)

	once sync.Once
	n    int64
}

func (b *tapBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.n += int64(n)
		b.tap.feed(p[:n])
	}
	if err != nil {
		b.end(err)
	}
	return n, err
}

// Close ends the response too: a body closed before its end is a client that left.
func (b *tapBody) Close() error {
	err := b.rc.Close()
	b.end(errClosedEarly)
	return err
}

var errClosedEarly = errors.New("modelgateway: response closed before its end")

func (b *tapBody) end(err error) {
	b.once.Do(func() {
		c, complete := b.tap.result()
		if errors.Is(err, io.EOF) {
			err = nil
		}
		b.finish(c, complete, err, b.n)
	})
}

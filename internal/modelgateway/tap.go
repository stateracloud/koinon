// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/pricing"
)

// The usage tap reads a response as it passes and keeps no body: an SSE parser that holds one line at
// a time (at most maxLine), and for a response that is not a stream, or a Responses data line longer
// than that, a scanner (jsonScan) that keeps a bounded copy of the members it reads. Neither buffers a
// response.

// Reasons a record is marked failed (UsageRecord.Error). They are fixed strings, never provider text.
const (
	failUpstream = "Upstream" // the upstream cut the stream, or ended it with an error event
	failCanceled = "Canceled" // the client left before the response ended
	// failMaxStream: the call reached the maximum stream length (#1835). Like a cut stream it is charged at
	// least the output bound.
	failMaxStream = "MaxStream"
	// failMaxEvent: one event of a stream was longer than MaxEventSize, so the gateway ended the stream. It is
	// charged as a cut stream.
	failMaxEvent = "MaxEvent"
)

// maxLine bounds one SSE line the tap holds. A usage or error event of the chat completions and
// Messages formats is a few hundred bytes, so a longer line of theirs is skipped, not parsed. A
// Responses terminal event carries the whole response (its output, the echoed instructions and tools)
// and has no bound but the request limits: a longer data line of that format is scanned as it passes
// (jsonScan), and read as a short line is read; the scan keeps at most maxScanKeep bytes.
const maxLine = 1 << 20

// maxUsageObject bounds the "usage" object the JSON scanner keeps.
const maxUsageObject = 64 << 10

// counts is the usage as the provider reported it, in the record's disjoint buckets.
type counts struct {
	in, out, cacheRead, cacheWrite, reasoning int64
	rawOut                                    int64 // the output as reported, thinking included
	inKnown, outKnown, reasoningKnown         bool
	// tier is the service tier the response reported, on the OpenAI formats only.
	tier string
}

// tierName is a service tier as a response reports it. A value that is not a string reads as no tier;
// a name longer than pricing.MaxServiceTierLen reads as pricing.UnknownServiceTier, which is priced
// at the highest factor.
type tierName string

func (t *tierName) UnmarshalJSON(b []byte) error {
	var v string
	if json.Unmarshal(b, &v) != nil {
		v = ""
	}
	if len(v) > pricing.MaxServiceTierLen {
		v = pricing.UnknownServiceTier
	}
	*t = tierName(v)
	return nil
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
		// The cached count is a part of the prompt tokens, so it follows them: a usage that reports the
		// prompt tokens without details has no cached tokens. Kept from an earlier usage, a cached count
		// larger than this input made the input negative (#1862).
		if w.PromptTokens != nil {
			total := nonNeg(*w.PromptTokens)
			c.cacheRead = 0
			if w.PromptDetails != nil && w.PromptDetails.CachedTokens != nil {
				c.cacheRead = min(nonNeg(*w.PromptDetails.CachedTokens), total)
			}
			c.in, c.inKnown = total-c.cacheRead, true
		}
		if w.CompletionTokens != nil {
			total := nonNeg(*w.CompletionTokens)
			// As the cached count above: a usage that reports the completion tokens is the whole state,
			// so a reasoning count of an earlier usage does not hold for it.
			c.reasoning, c.reasoningKnown = 0, false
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
// sseTap reads a server-sent event stream of one format.
type sseTap struct {
	format modelformat.Format

	line     []byte
	overflow bool
	big      *jsonScan // the scan of a Responses data line longer than maxLine
	bigWords wordWatch // whether that line has a word of eventWords
	event    string    // the last "event:" field
	c        counts
	done     bool // the terminator was seen: [DONE], or Messages' message_stop
	errEvent bool // an error event was seen
	// unread is set when a line the tap would read could not be read: not valid JSON, or too long to
	// keep or scan. usageRead is set when the stream's usage was read: a Responses terminal event, or
	// a chat completions usage chunk.
	unread, usageRead bool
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
		t.bigWords.feed(p)
		return
	}
	if t.overflow {
		return
	}
	if len(t.line)+len(p) > maxLine {
		t.overflow = true
		// A Responses data line this long is a terminal event with a large response: it is scanned as
		// it passes, which keeps only the members the tap reads.
		head, rest := t.line, p
		if n := min(len(dataField)-len(head), len(rest)); n > 0 {
			head, rest = append(head, rest[:n]...), rest[n:]
		}
		if v, ok := bytes.CutPrefix(head, dataField); ok && t.format == modelformat.Responses {
			t.big, t.bigWords = newJSONScan(scanEvent), wordWatch{}
			t.big.feed(v)
			t.big.feed(rest)
			t.bigWords.feed(v)
			t.bigWords.feed(rest)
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
		// The line is read as data reads a short one: an event that has none of the words is not parsed.
		if t.bigWords.found {
			if ev, ok := big.event(); ok {
				t.handle(ev)
			} else {
				t.unread = true
			}
		}
		return
	}
	if overflow {
		t.unread = true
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
// formats and on an aggregator's error line. Message is the message object of a Messages event, and
// a string on a Responses error event: it is read only when it is an object, so that such an event is
// not lost.
type streamEvent struct {
	Type    string          `json:"type"`
	Message json.RawMessage `json:"message"`
	Usage   *wireUsage      `json:"usage"`
	Error   json.RawMessage `json:"error"`
	// Response is the response object of a Responses event; its usage and its service tier are read on
	// a terminal event.
	Response *struct {
		Usage       *wireUsage
		ServiceTier tierName `json:"service_tier"`
	} `json:"response"`
	// ServiceTier is the service tier of a chat completions chunk.
	ServiceTier tierName `json:"service_tier"`
}

// The terminal events of a Responses stream (OpenAI's streaming reference). Each carries the
// response with its usage; a stream need not send [DONE] after it.
const (
	responseCompleted  = "response.completed"
	responseIncomplete = "response.incomplete"
	responseFailed     = "response.failed"
)

// eventWords are the words a data line must have to be parsed. Most events are text deltas: only an
// event that mentions usage or an error, or Messages' or Responses' last one, is parsed.
var eventWords = [][]byte{
	[]byte(`"usage"`), []byte(`"error"`), []byte("message_stop"),
	[]byte(responseCompleted), []byte(responseIncomplete), []byte(responseFailed),
}

// maxWord is the length of the longest word of eventWords.
const maxWord = len(responseIncomplete)

func hasEventWord(v []byte) bool {
	for _, w := range eventWords {
		if bytes.Contains(v, w) {
			return true
		}
	}
	return false
}

// wordWatch finds a word of eventWords in a line read in parts. It keeps the last maxWord-1 bytes, for a
// word split between two parts.
type wordWatch struct {
	buf   [2 * maxWord]byte
	tail  int
	found bool
}

func (w *wordWatch) feed(p []byte) {
	if w.found || len(p) == 0 {
		return
	}
	seam := append(w.buf[:w.tail], p[:min(len(p), maxWord-1)]...)
	if hasEventWord(seam) || hasEventWord(p) {
		w.found = true
		return
	}
	last := p
	if len(p) < maxWord-1 {
		last = seam
	}
	w.tail = copy(w.buf[:], last[max(len(last)-(maxWord-1), 0):])
}

func (t *sseTap) data(v []byte) {
	if string(v) == "[DONE]" {
		t.done = true
		return
	}
	if !hasEventWord(v) {
		return
	}
	var ev streamEvent
	if json.Unmarshal(v, &ev) != nil {
		t.unread = true
		return
	}
	t.handle(&ev)
}

// handle reads one event of the stream.
func (t *sseTap) handle(ev *streamEvent) {
	if len(ev.Error) > 0 && string(ev.Error) != "null" {
		t.errEvent = true
	}
	if ev.Type == "error" {
		t.errEvent = true
	}
	if t.format == modelformat.Responses {
		var u *wireUsage
		var tier tierName
		if ev.Response != nil {
			u, tier = ev.Response.Usage, ev.Response.ServiceTier
		}
		t.terminal(ev.Type, u, string(tier))
		return
	}
	// Only a parsed chunk is read (eventWords). The gateway asks a stream for its usage (stream_options),
	// so the usage chunk is parsed, and it carries the tier as every chunk does.
	if t.format == modelformat.OpenAI && ev.ServiceTier != "" {
		t.c.tier = string(ev.ServiceTier)
	}
	if ev.Type == "message_stop" {
		t.done = true
	}
	if len(ev.Message) > 0 && ev.Message[0] == '{' {
		var m struct{ Usage *wireUsage }
		if json.Unmarshal(ev.Message, &m) == nil {
			t.c.merge(t.format, m.Usage)
		}
	}
	if ev.Usage != nil {
		t.c.merge(t.format, ev.Usage)
		t.usageRead = true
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
func (t *sseTap) terminal(typ string, u *wireUsage, tier string) {
	switch typ {
	case responseCompleted, responseIncomplete, responseFailed:
		t.c.merge(t.format, u)
		t.usageRead = true
		if tier != "" {
			t.c.tier = tier
		}
		t.done = true
		if typ == responseFailed {
			t.errEvent = true
		}
	}
}

// result reports the counts, and whether the stream ended as a whole one. On the OpenAI formats, a
// stream whose usage was not read while a line could not be read lost its terminal event: its tier is
// pricing.UnknownServiceTier, priced at the highest factor, as for a body whose usage cannot be read,
// and not the tier of an earlier event.
func (t *sseTap) result() (counts, bool) {
	c := t.c
	if t.format != modelformat.Anthropic && t.unread && !t.usageRead {
		c.tier = pricing.UnknownServiceTier
	}
	return c, t.done && !t.errEvent
}

// jsonScan reads one JSON value as it passes. It checks the value as encoding/json does, and writes a
// short copy of it (out) with only the members the tap reads, so that json.Unmarshal of the copy gives
// what json.Unmarshal of the whole value gives. It holds at most maxScanKeep bytes and a fixed stack,
// whatever the size of the value, and reads each byte once.
//
// scanEvent keeps the members of streamEvent (a Responses event): the keys match as encoding/json
// matches them (case folded), and of two equal keys the last wins. scanBody keeps the first top-level
// "usage" object of a body that is not a stream, as the tap read it before the scan was shared, and
// its last top-level "service_tier". The last service tier is kept in the response of an event too.
type jsonScan struct {
	mode uint8 // scanEvent or scanBody

	// The check: the grammar state, the open containers (one bit each, set for an object), and the
	// scalar being read.
	state   uint8
	depth   int
	stack   [maxDepth / 8]byte
	bad     bool
	inStr   bool
	isKey   bool
	esc     bool
	hexLeft int8
	lit     string // the rest of true, false or null
	num     uint8  // the state of a number; numNone outside one
	key     []byte // the raw key, at most maxKeyRaw bytes
	keyLong bool

	// The copy. A value in an object of proj is copied whole (copying), written as a short value of
	// the same kind (a stand-in), copied member by member (a projection), or left out (skipping).
	out      []byte
	full     bool // the copy would have grown past maxScanKeep
	tooLong  bool // a usage object was longer than maxUsageObject
	gotUsage bool // scanBody: the first usage object was found
	proj     [maxProj + 1]projection
	copying  bool
	skipping bool
	at       int   // the depth of the container that holds the value copied or skipped
	start    int   // where the copied value starts in out
	limit    int   // the most bytes the copied value may have
	onLong   uint8 // what a copied value longer than limit becomes
}

// projection is an object of the value that the copy writes member by member.
type projection struct {
	on    bool
	set   uint8 // the members it keeps: setEvent, setUsage or setBody
	wrote bool  // a member was written
	field uint8 // the field of the member being read
	// tier is the value of the last service tier member read, written once when the object closes: of
	// two equal keys the last wins, so the copy keeps one tier however many the object repeats.
	tier []byte
	// tierAt is where the tier member being read starts in out, and tierWrote is wrote before it.
	tierAt    int
	tierWrote bool
}

const (
	scanEvent = iota
	scanBody
)

const (
	maxDepth    = 10000              // the deepest nesting encoding/json accepts; a multiple of 8
	maxProj     = 2                  // the deepest projection: the response of a Responses event
	maxKeyRaw   = 256                // a longer key matches no field, even when it is escaped
	maxTypeRaw  = 256                // a longer type string is no type the tap reads
	maxScanKeep = 4 * maxUsageObject // the copy: the usage objects and the short members
)

// The kinds of a value.
const (
	kObj = iota + 1
	kArr
	kStr
	kNum
	kBool
	kNull
)

// What a copied value longer than its limit becomes: an empty string (a type), tooLong (a usage), or
// pricing.UnknownServiceTier (a service tier, which tierName reads the same way).
const (
	longEmpty = iota + 1
	longUsage
	longTier
)

// maxTierRaw is the longest service tier string copied as it is. A JSON string of more bytes holds more
// than pricing.MaxServiceTierLen bytes, as an escape of 6 bytes is at least 1 byte.
const maxTierRaw = 2 + 6*pricing.MaxServiceTierLen

// The members a projection keeps: those of streamEvent that a Responses event is read for, the usage
// of a response, or the first top-level usage object of a body.
const (
	setEvent = iota + 1
	setUsage
	setBody
)

// The fields of streamEvent a member can be; fNone is a member the tap does not read. A Responses
// event's message is not read, and as a json.RawMessage it takes any value.
const (
	fNone = iota
	fType
	fError
	fUsage
	fResponse
	fTier
)

// The grammar states of jsonScan. The zero value expects the top-level value.
const (
	stValue        = iota // a value: the top level, or after ':' or after ',' in an array
	stValueOrClose        // after '['
	stKeyOrClose          // after '{'
	stKey                 // after ',' in an object
	stColon               // after a key
	stCommaOrClose        // after a value in a container
	stEnd                 // after the top-level value
)

// The states of a number: after '-', the leading '0', the integer digits, '.', the fraction digits,
// 'e', the exponent's sign, the exponent digits.
const (
	numNone = iota
	numMinus
	numZero
	numInt
	numDot
	numFrac
	numE
	numESign
	numExp
)

var fieldNames = [...]string{fType: "type", fError: "error", fUsage: "usage", fResponse: "response", fTier: "service_tier"}

func newJSONScan(mode uint8) *jsonScan { return &jsonScan{mode: mode} }

func (s *jsonScan) feed(p []byte) {
	for _, ch := range p {
		if s.bad {
			return
		}
		s.step(ch)
	}
}

func (s *jsonScan) fail() { s.bad = true }

func (s *jsonScan) step(ch byte) {
	if s.num != numNone {
		if s.numStep(ch) {
			s.put(ch)
			return
		}
		if !s.endNumber() {
			return
		}
	}
	switch {
	case s.inStr:
		s.put(ch)
		s.strStep(ch)
		return
	case s.lit != "":
		if ch != s.lit[0] {
			s.fail()
			return
		}
		s.put(ch)
		if s.lit = s.lit[1:]; s.lit == "" {
			s.valueEnd()
		}
		return
	case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
		s.put(ch)
		return
	}
	switch s.state {
	case stValue, stValueOrClose:
		if ch == ']' && s.state == stValueOrClose {
			s.close(ch)
			return
		}
		s.value(ch)
	case stKeyOrClose, stKey:
		if ch == '}' && s.state == stKeyOrClose {
			s.close(ch)
			return
		}
		if ch != '"' {
			s.fail()
			return
		}
		s.put(ch)
		s.inStr, s.isKey, s.key, s.keyLong = true, true, s.key[:0], false
	case stColon:
		if ch != ':' {
			s.fail()
			return
		}
		s.put(ch)
		s.state = stValue
	case stCommaOrClose:
		switch ch {
		case ',':
			s.put(ch)
			s.state = stValue
			if s.inObject() {
				s.state = stKey
			}
		case '}', ']':
			s.close(ch)
		default:
			s.fail()
		}
	default:
		s.fail() // a second value after the top-level one
	}
}

// numStep reads ch as part of the number, and reports whether it is.
func (s *jsonScan) numStep(ch byte) bool {
	digit := '0' <= ch && ch <= '9'
	switch s.num {
	case numMinus:
		switch {
		case ch == '0':
			s.num = numZero
		case digit:
			s.num = numInt
		default:
			return false
		}
	case numZero, numInt:
		switch {
		case digit && s.num == numInt:
		case ch == '.':
			s.num = numDot
		case ch == 'e' || ch == 'E':
			s.num = numE
		default:
			return false
		}
	case numDot, numFrac:
		switch {
		case digit:
			s.num = numFrac
		case (ch == 'e' || ch == 'E') && s.num == numFrac:
			s.num = numE
		default:
			return false
		}
	case numE:
		switch {
		case ch == '+' || ch == '-':
			s.num = numESign
		case digit:
			s.num = numExp
		default:
			return false
		}
	case numESign, numExp:
		if !digit {
			return false
		}
		s.num = numExp
	}
	return true
}

// endNumber ends the number at the byte after it, and reports whether the number was whole.
func (s *jsonScan) endNumber() bool {
	switch s.num {
	case numZero, numInt, numFrac, numExp:
		s.num = numNone
		s.valueEnd()
		return true
	}
	s.fail()
	return false
}

func (s *jsonScan) strStep(ch byte) {
	switch {
	case s.hexLeft > 0:
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			s.fail()
			return
		}
		s.hexLeft--
	case s.esc:
		s.esc = false
		switch ch {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		case 'u':
			s.hexLeft = 4
		default:
			s.fail()
			return
		}
	case ch == '\\':
		s.esc = true
	case ch == '"':
		s.inStr = false
		if s.isKey {
			s.isKey, s.state = false, stColon
			s.keyEnd()
		} else {
			s.valueEnd()
		}
		return
	case ch < 0x20:
		s.fail()
		return
	}
	if s.isKey {
		if len(s.key) < maxKeyRaw {
			s.key = append(s.key, ch)
		} else {
			s.keyLong = true
		}
	}
}

func (s *jsonScan) inObject() bool {
	d := s.depth - 1
	return d >= 0 && s.stack[d/8]&(1<<(d%8)) != 0
}

func (s *jsonScan) value(ch byte) {
	var k uint8
	switch {
	case ch == '{':
		k = kObj
	case ch == '[':
		k = kArr
	case ch == '"':
		k = kStr
	case ch == 't' || ch == 'f':
		k = kBool
	case ch == 'n':
		k = kNull
	case ch == '-' || '0' <= ch && ch <= '9':
		k = kNum
	default:
		s.fail()
		return
	}
	if (k == kObj || k == kArr) && s.depth >= maxDepth {
		s.fail()
		return
	}
	s.begin(k)
	s.put(ch)
	switch k {
	case kObj, kArr:
		d := s.depth
		if k == kObj {
			s.stack[d/8] |= 1 << (d % 8)
			s.state = stKeyOrClose
		} else {
			s.stack[d/8] &^= 1 << (d % 8)
			s.state = stValueOrClose
		}
		s.depth++
	case kStr:
		s.inStr, s.isKey = true, false
	case kBool:
		s.lit = "true"[1:]
		if ch == 'f' {
			s.lit = "false"[1:]
		}
	case kNull:
		s.lit = "null"[1:]
	case kNum:
		switch ch {
		case '-':
			s.num = numMinus
		case '0':
			s.num = numZero
		default:
			s.num = numInt
		}
	}
}

func (s *jsonScan) close(ch byte) {
	if (ch == '}') != s.inObject() {
		s.fail()
		return
	}
	s.put(ch)
	if d := s.depth; d <= maxProj && s.proj[d].on && !s.copying && !s.skipping {
		if p := &s.proj[d]; p.tier != nil {
			p.field = fTier
			s.member(p)
			s.write(string(p.tier))
		}
		s.write("}")
		s.proj[d] = projection{}
	}
	s.depth--
	s.valueEnd()
}

// valueEnd ends a value: a scalar's last byte, or a container's close.
func (s *jsonScan) valueEnd() {
	s.state = stCommaOrClose
	if s.depth == 0 {
		s.state = stEnd
	}
	if (s.copying || s.skipping) && s.depth == s.at {
		s.copying, s.skipping = false, false
		if p := &s.proj[s.at]; s.at <= maxProj && p.on && p.field == fTier && p.tierAt >= 0 {
			// The tier member leaves the copy; its value is kept apart, and written when the object closes.
			start := min(p.tierAt+len(`"service_tier":`), len(s.out))
			p.tier = append(p.tier[:0], s.out[start:]...)
			s.out, p.wrote, p.tierAt = s.out[:p.tierAt], p.tierWrote, -1
		}
	}
}

// keyEnd reads the key just read in an object of proj as the field it names.
func (s *jsonScan) keyEnd() {
	d := s.depth
	if d > maxProj || !s.proj[d].on || s.copying || s.skipping {
		return
	}
	p := &s.proj[d]
	p.field = fNone
	if s.keyLong {
		return
	}
	var k string
	if json.Unmarshal(append(append(append(make([]byte, 0, len(s.key)+2), '"'), s.key...), '"'), &k) != nil {
		return
	}
	match := func(name string) bool {
		if p.set == setBody {
			return k == name // as the tap read a body before: the exact name
		}
		return strings.EqualFold(k, name) // as encoding/json matches a field
	}
	switch {
	case match("usage"):
		p.field = fUsage
	case p.set != setEvent && match("service_tier"):
		p.field = fTier
	case p.set != setEvent:
	case match("type"):
		p.field = fType
	case match("error"):
		p.field = fError
	case match("response"):
		p.field = fResponse
	}
}

// begin decides what the copy holds of a value of kind k that starts now.
func (s *jsonScan) begin(k uint8) {
	if s.copying || s.skipping {
		return
	}
	d := s.depth
	if d == 0 {
		if k == kObj {
			s.write("{")
			s.proj[1] = projection{on: true, set: setEvent}
			if s.mode == scanBody {
				s.proj[1].set = setBody
			}
			return
		}
		s.standIn(k)
		return
	}
	if d > maxProj || !s.proj[d].on || s.proj[d].field == fNone {
		s.skipping, s.at = true, d
		return
	}
	p := &s.proj[d]
	switch {
	case p.field == fTier:
		// The member is written as any other and taken out again when its value ends (valueEnd).
		p.tierAt, p.tierWrote = len(s.out), p.wrote
		p.wrote = false // no comma: the member is cut at tierAt
		s.member(p)
		if k == kStr {
			s.copying, s.at, s.start, s.limit, s.onLong = true, d, len(s.out), maxTierRaw, longTier
		} else {
			// A tier that is not a string reads as no tier, as the whole value reads it.
			s.standIn(k)
		}
	case p.set == setBody && (k != kObj || s.gotUsage):
		s.skipping, s.at = true, d
	case p.field == fUsage && k == kObj:
		s.gotUsage = true
		s.member(p)
		s.copying, s.at, s.start, s.limit, s.onLong = true, d, len(s.out), maxUsageObject, longUsage
	case p.field == fType && k == kStr:
		s.member(p)
		s.copying, s.at, s.start, s.limit, s.onLong = true, d, len(s.out), maxTypeRaw, longEmpty
	case p.field == fError:
		// The tap reads only whether the error is null.
		s.member(p)
		if k == kNull {
			s.write("null")
		} else {
			s.write("1")
		}
		s.skipping, s.at = true, d
	case p.field == fResponse && k == kObj:
		s.member(p)
		s.write("{")
		s.proj[d+1] = projection{on: true, set: setUsage}
	default:
		// A value of a kind the field does not take fails the parse as the whole value fails it.
		s.member(p)
		s.standIn(k)
	}
}

// standIn writes a short value of kind k for the value that starts now, and skips that value.
func (s *jsonScan) standIn(k uint8) {
	s.write([...]string{kObj: "{}", kArr: "[]", kStr: `""`, kNum: "0", kBool: "true", kNull: "null"}[k])
	s.skipping, s.at = true, s.depth
}

func (s *jsonScan) member(p *projection) {
	if p.wrote {
		s.write(",")
	}
	p.wrote = true
	s.write(`"` + fieldNames[p.field] + `":`)
}

func (s *jsonScan) write(v string) {
	if len(s.out)+len(v) > maxScanKeep {
		s.full = true
		return
	}
	s.out = append(s.out, v...)
}

// put copies ch when a value is being copied.
func (s *jsonScan) put(ch byte) {
	if !s.copying {
		return
	}
	if len(s.out)-s.start >= s.limit {
		s.out = s.out[:s.start]
		switch s.onLong {
		case longEmpty:
			s.write(`""`)
		case longTier:
			s.write(`"` + pricing.UnknownServiceTier + `"`)
		default:
			s.tooLong = true
			s.write("null")
		}
		s.copying, s.skipping = false, true
		return
	}
	if len(s.out) >= maxScanKeep {
		s.full = true
		return
	}
	s.out = append(s.out, ch)
}

// valid reports whether the bytes read are one whole JSON value, as json.Valid does.
func (s *jsonScan) valid() bool {
	if s.num != numNone && !s.bad {
		s.endNumber()
	}
	return !s.bad && s.state == stEnd
}

// event returns the event as json.Unmarshal of the whole line into a streamEvent gives it, and false
// when that fails. It also fails for a line whose usage object is longer than maxUsageObject.
func (s *jsonScan) event() (*streamEvent, bool) {
	if !s.valid() || s.full || s.tooLong {
		return nil, false
	}
	var ev streamEvent
	if json.Unmarshal(s.out, &ev) != nil {
		return nil, false
	}
	return &ev, true
}

// body returns the first top-level usage object of a body (scanBody) and its last top-level service
// tier. The usage is nil when the body is not one JSON value or has none. A body whose usage object
// is longer than maxUsageObject is unreadable, as such an event is (event): it has no usage, and its
// tier is pricing.UnknownServiceTier, priced at the highest factor, never below the tier it reported.
func (s *jsonScan) body() (*wireUsage, string) {
	if !s.valid() || s.full {
		return nil, ""
	}
	if s.tooLong {
		return nil, pricing.UnknownServiceTier
	}
	var v struct {
		Usage       json.RawMessage `json:"usage"`
		ServiceTier tierName        `json:"service_tier"`
	}
	if json.Unmarshal(s.out, &v) != nil {
		return nil, ""
	}
	var u *wireUsage
	if len(v.Usage) > 0 && json.Unmarshal(v.Usage, &u) != nil {
		u = nil
	}
	return u, string(v.ServiceTier)
}

// jsonTap reads the first top-level "usage" object of a JSON body, and on the OpenAI formats its
// service tier.
type jsonTap struct {
	format modelformat.Format
	scan   *jsonScan
}

func newJSONTap(f modelformat.Format) *jsonTap {
	return &jsonTap{format: f, scan: newJSONScan(scanBody)}
}

func (t *jsonTap) feed(p []byte) { t.scan.feed(p) }

// result reports a body complete when it was one whole JSON value; a malformed body has no usage.
func (t *jsonTap) result() (counts, bool) {
	var c counts
	u, tier := t.scan.body()
	c.merge(t.format, u)
	if t.format != modelformat.Anthropic {
		c.tier = tier
	}
	return c, t.scan.valid()
}

// tapBody is a response body that reports to its tap and tells finish how the response ended, once.
type tapBody struct {
	rc     io.ReadCloser
	tap    tap
	finish func(c counts, complete bool, readErr error, bytes int64)
	// first, when set, runs at the first read that gives bytes of the body.
	first func()

	once sync.Once
	n    int64
	// bound, for a stream, ends it at the maximum stream length with an error event (#1835).
	bound *sseBound
}

func (b *tapBody) Read(p []byte) (int, error) {
	if b.bound != nil {
		return b.boundedRead(p)
	}
	return b.read(p)
}

// boundedRead is the read of a stream with a bound: it sends only whole events, and the error event at the bound.
func (b *tapBody) boundedRead(p []byte) (int, error) {
	for {
		if n, ok, err := b.bound.pending(p); ok {
			return n, err
		}
		// A read that ends inside an event gives nothing to send yet: read on.
		n, err := b.read(p)
		n, err = b.bound.after(p, n, err)
		if b.bound.tooLarge {
			b.end(errMaxEvent) // the record says why the stream ended; a later Close changes nothing
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
}

func (b *tapBody) read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		if b.n == 0 && b.first != nil {
			b.first()
		}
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

// errMaxEvent ends the record of a stream whose open event grew past MaxEventSize.
var errMaxEvent = errors.New("modelgateway: a stream event is longer than the maximum event size")

func (b *tapBody) end(err error) {
	b.once.Do(func() {
		c, complete := b.tap.result()
		if errors.Is(err, io.EOF) {
			err = nil
		}
		b.finish(c, complete, err, b.n)
	})
}

// SPDX-License-Identifier: Apache-2.0

package acp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"

	sdk "github.com/coder/acp-go-sdk"
)

// The SDK reads a tool kind it does not know as other (acp-go-sdk v0.14.0, ToolKind.UnmarshalJSON),
// so the handler cannot tell a real kind other from a kind the harness made up. The leak guard's
// feed must tell them apart (an MCP call of kind other is exempt, internal/agentd/taint.go). The
// kind as the harness sent it is therefore taken here, from the same bytes the SDK decodes and by
// the same encoding/json struct tag ("kind", on a json.RawMessage, in SessionUpdateToolCall and
// SessionToolCallUpdate): the key matches without regard to case (the Kelvin sign included), and
// the last duplicate wins, as in the SDK. The update itself is taken as a json.RawMessage, because
// SessionUpdate.UnmarshalJSON keeps only the last of duplicate update members; a struct would merge
// them.
//
// The evidence goes with the update through the tracker's queue (the SDK dispatches notifications
// one at a time, in the order the reader reads them; classify drops a session/update sent as a
// request, which the SDK runs beside the queue), and a digest of the decoded update confirms each
// pair. Whatever does not agree (the digest, or the SDK's own decode of the captured kind) makes
// the evidence invalid, and [SentKind] reports no kind: the feed then fails closed.

// kindState says what the harness sent as the kind of a tool update.
type kindState int

const (
	kindAbsent    kindState = iota // no kind member, or null
	kindString                     // a JSON string, in literal
	kindNotString                  // a member that is not a string or null: the SDK reads it as unset
)

// maxSentKindBytes caps the kind literal that the evidence keeps. A line can be 10 MiB and up to
// maxNotificationLag updates wait in the queue; every ToolKind is much shorter, so a cut literal
// is never a known kind, "other" or empty.
const maxSentKindBytes = 64

// sentKind is the kind of one tool_call or tool_call_update as the harness sent it.
type sentKind struct {
	literal string // cut to maxSentKindBytes, in a copy of its own
	state   kindState
	digest  [32]byte // of the SDK's decoded update, marshalled again
	invalid bool
}

// updateDigest is the digest that pairs a sentKind with the update the handler gets.
func updateDigest(u sdk.SessionUpdate) ([32]byte, bool) {
	b, err := json.Marshal(u)
	if err != nil {
		return [32]byte{}, false
	}
	return sha256.Sum256(b), true
}

// decodeSentKind takes the kind of a tool update from the params of a session/update line that
// the SDK decoded as n. It returns nil for an update that is not a tool call.
func decodeSentKind(params []byte, n sdk.SessionNotification) *sentKind {
	if n.Update.ToolCall == nil && n.Update.ToolCallUpdate == nil {
		return nil
	}
	s := &sentKind{}
	var p struct {
		Update json.RawMessage `json:"update"`
	}
	var u struct {
		Kind json.RawMessage `json:"kind"`
	}
	if json.Unmarshal(params, &p) != nil || json.Unmarshal(p.Update, &u) != nil {
		s.invalid = true
		return s
	}
	switch {
	case u.Kind == nil || string(u.Kind) == "null":
		s.state = kindAbsent
	case json.Unmarshal(u.Kind, &s.literal) == nil:
		s.state = kindString
		if len(s.literal) > maxSentKindBytes {
			// A copy: a slice of the decoded string would keep all of it in memory.
			s.literal = strings.Clone(truncateMethod(s.literal, maxSentKindBytes))
		}
	default:
		s.state = kindNotString
	}
	// The self-check: the SDK's own decode of the captured kind must give the kind of n.
	var want sdk.ToolKind
	var wantSet bool
	if n.Update.ToolCall != nil {
		want, wantSet = n.Update.ToolCall.Kind, n.Update.ToolCall.Kind != ""
	} else {
		want, wantSet = n.Update.ToolCallUpdate.Kind.Value()
	}
	if got, set := sdkKind(u.Kind); got != want || set != wantSet {
		s.invalid = true
	}
	var ok bool
	if s.digest, ok = updateDigest(n.Update); !ok {
		s.invalid = true
	}
	return s
}

// sdkKind decodes a captured kind member as the SDK does: absent, null and a value that is not a
// valid ToolKind leave it unset.
func sdkKind(raw json.RawMessage) (sdk.ToolKind, bool) {
	if raw == nil || string(raw) == "null" {
		return "", false
	}
	var k sdk.ToolKind
	if json.Unmarshal(raw, &k) != nil {
		return "", false
	}
	return k, true
}

// confirm returns the evidence for the update the handler gets: a copy that is invalid when its
// digest does not match n's.
func (s *sentKind) confirm(n sdk.SessionNotification) *sentKind {
	c := *s
	if d, ok := updateDigest(n.Update); !ok || d != s.digest {
		c.invalid = true
	}
	return &c
}

// result is what [SentKind] reports for the evidence.
func (s *sentKind) result() (string, bool) {
	if s == nil || s.invalid || s.state == kindNotString {
		return "", false
	}
	return s.literal, true
}

type sentKindKey struct{}

// SentKind returns the kind of the tool update that the handler's SessionUpdate got with ctx, as
// the harness sent it (the SDK reads a kind it does not know as other). ok is true only for
// evidence that is confirmed for this update and whose kind is a JSON string, or absent or null
// (then kind is ""). A kind longer than 64 bytes is cut to at most 64 bytes, at a rune boundary.
// It is false for a kind that is not a string, for evidence that does not agree with the SDK's
// decode, and for an update that has none (not a tool update, or a ctx that did not come from
// this package): treat the kind then as unknown.
func SentKind(ctx context.Context) (kind string, ok bool) {
	s, _ := ctx.Value(sentKindKey{}).(*sentKind)
	return s.result()
}

// DecodeSentKind is what [SentKind] reports for an update whose session/update params are params,
// once the SDK has decoded them as n. It is for tests of code that reads SentKind.
func DecodeSentKind(params []byte, n SessionNotification) (kind string, ok bool) {
	return decodeSentKind(params, n).result()
}

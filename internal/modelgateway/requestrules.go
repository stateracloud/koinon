// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/stateracloud/koinon/internal/gateway"
)

// The refusals of a format's request rules beyond Rendering.Reject. Each is final: the request is
// not sent upstream.
const (
	refusedInputItem  = "refused: an input item of this type is not allowed"
	refusedReasoning  = "refused: a reasoning input item needs its encrypted_content"
	refusedToolChoice = "refused: a tool_choice of this type is not allowed"
)

// requestRuleRefusal returns the refusal text (403) for a body that breaks the rendering's input,
// tool_choice or content rule, or "" when it keeps them. A field name is matched in any casing, as a
// provider may read it. Inside a value, the keys that decide a rule must be spelt exactly and be
// there once: an item whose type key is in another casing or twice is refused, not guessed at.
func requestRuleRefusal(fields map[string]json.RawMessage, r gateway.Rendering) string {
	for k, v := range fields {
		switch {
		case r.InputItems != nil && strings.EqualFold(k, "input"):
			if text := inputRefusal(v, *r.InputItems, r.FullReasoning); text != "" {
				return text
			}
		case r.ToolChoice != nil && strings.EqualFold(k, "tool_choice") && !toolChoiceKept(v, *r.ToolChoice):
			return refusedToolChoice
		}
	}
	// The content rule reads the items the input rule has kept.
	if r.Content != gateway.ContentNone {
		return contentRefusal(fields, r.Content)
	}
	return ""
}

// inputRefusal checks the input against the keep-list. The input must be a string or a list of
// items. An item is kept when its type is in the list, or when it has no type (a missing or null
// type key) and the list keeps untyped items. A message, typed or not, needs a string role and one
// content member that is a string or a list: one with only an ID names a stored item. A tool call
// and a tool call output need a non-empty string call_id. With fullReasoning, a reasoning item needs
// a non-empty string encrypted_content.
func inputRefusal(input json.RawMessage, keep gateway.ToolKeep, fullReasoning bool) string {
	input = bytes.TrimSpace(input)
	if len(input) > 0 && input[0] == '"' {
		var text string
		if json.Unmarshal(input, &text) != nil {
			return refusedInputItem
		}
		return ""
	}
	return eachItem(input, refusedInputItem, func(it json.RawMessage) string {
		m, isObject := membersNamed(it, "type", "role", "content", "call_id", "encrypted_content")
		if !isObject {
			return refusedInputItem
		}
		typ, ok := exactString(m["type"], "type", true)
		if !ok {
			return refusedInputItem
		}
		if typ == nil {
			if !keep.Untyped || !isMessage(m) {
				return refusedInputItem
			}
			return ""
		}
		if !keep.Keeps(typ) {
			return refusedInputItem
		}
		switch *typ {
		case "message":
			if !isMessage(m) {
				return refusedInputItem
			}
		case "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output":
			if id, ok := exactString(m["call_id"], "call_id", false); !ok || id == nil || *id == "" {
				return refusedInputItem
			}
		}
		if fullReasoning && *typ == "reasoning" {
			if enc, ok := exactString(m["encrypted_content"], "encrypted_content", false); !ok || enc == nil || *enc == "" {
				return refusedReasoning
			}
		}
		return ""
	})
}

// isMessage reports whether an item's members make a message the API reads in full: a string role
// and one content member that is a string or a list, each spelt exactly and there once.
func isMessage(m map[string][]member) bool {
	if role, ok := exactString(m["role"], "role", false); !ok || role == nil {
		return false
	}
	c := m["content"]
	if len(c) != 1 || c[0].key != "content" {
		return false
	}
	v := bytes.TrimSpace(c[0].value)
	return len(v) > 0 && (v[0] == '"' || v[0] == '[')
}

// exactString reads the one member named name: ok is false when the key is in another casing, is
// there more than once, or holds a value that is not a string (null passes only with nullOK). A
// missing member, or a null one with nullOK, gives nil.
func exactString(members []member, name string, nullOK bool) (value *string, ok bool) {
	switch {
	case len(members) == 0:
		return nil, true
	case len(members) > 1 || members[0].key != name:
		return nil, false
	}
	if json.Unmarshal(members[0].value, &value) != nil || (value == nil && !nullOK) {
		return nil, false
	}
	return value, true
}

// toolChoiceKept reports whether a tool_choice value passes the keep-list: null, the string mode
// auto, none or required, or an object with exactly one type key, spelt "type", whose value the
// keep-list keeps exactly.
func toolChoiceKept(v json.RawMessage, keep gateway.ToolKeep) bool {
	v = bytes.TrimSpace(v)
	if len(v) == 0 || bytes.Equal(v, []byte("null")) {
		return true
	}
	if v[0] == '"' {
		var mode string
		return json.Unmarshal(v, &mode) == nil && (mode == "auto" || mode == "none" || mode == "required")
	}
	m, isObject := membersNamed(v, "type")
	if !isObject {
		return false
	}
	typ, ok := exactString(m["type"], "type", false)
	return ok && typ != nil && keep.Keeps(typ)
}

// member is one key of a JSON object and its value.
type member struct {
	key   string
	value json.RawMessage
}

// membersNamed returns, for each name, the top-level members of the JSON object raw whose key is that
// name in any casing, in order, a key that is in the object more than once included. The map is keyed
// by the names as given. isObject is false when raw is not a well-formed object.
//
// It keeps at most two members for each name (#1836): a rule reads one member, and refuses a name that
// is there more than once, however many times. Two members kept mean "more than once": a third and later
// member never removes one, so a name there three or more times is refused as a name there twice. A later
// member that is not null takes the place of a second one that is null, so nullOnly still finds a value
// that is not null.
func membersNamed(raw json.RawMessage, names ...string) (members map[string][]member, isObject bool) {
	// A key matches a name only with as many characters, and a character is written in at most 12 bytes
	// (an escaped surrogate pair): a longer key is not decoded.
	longest := 0
	for _, n := range names {
		longest = max(longest, len(n))
	}
	members = map[string][]member{}
	// An escaped key is decoded into one buffer, used again for each key: the walk of an object with many
	// escaped keys allocates no memory for each key (#1836).
	var buf []byte
	isObject = eachMember(raw, func(rawKey, value []byte) bool {
		// A plain key is compared as written, with no copy; only a member that is kept needs its key.
		k := rawKey[1 : len(rawKey)-1]
		if !plainKey(rawKey) {
			if len(rawKey) > 2+12*longest {
				return true
			}
			buf = appendKey(buf[:0], rawKey)
			k = buf
		}
		for _, n := range names {
			if bytes.EqualFold(k, []byte(n)) {
				ms := members[n]
				i := len(ms)
				switch {
				case i < 2:
					ms = append(ms, member{})
				case isNull(ms[1].value) && !isNull(value):
					i = 1
				default:
					continue
				}
				ms[i] = member{key: string(k), value: value}
				members[n] = ms
			}
		}
		return true
	})
	if !isObject {
		return nil, false
	}
	return members, true
}

// The refusals of the inline content rule (gateway.Rendering.Content).
const (
	refusedInline      = "refused: file and image content is accepted inline only (data: URL or base64)"
	refusedContentPart = "refused: a content part of this type is not allowed"
)

// maxContentDepth bounds the nesting of content the walk reads: a Messages tool_result that holds a
// document made of blocks is three levels deep. Deeper content is refused.
const maxContentDepth = 4

// contentRefusal returns the refusal text (403) of a body whose messages carry file or image content
// that is not inline, or a content part the gateway cannot read exactly, and "" when it has none. A
// field name is matched in any casing, as a provider may read it; the keys inside a message or a part
// must be spelt exactly and be there once.
func contentRefusal(fields map[string]json.RawMessage, layout gateway.ContentLayout) string {
	for k, v := range fields {
		switch {
		case (layout == gateway.ContentChat || layout == gateway.ContentMessages) && strings.EqualFold(k, "messages"):
			if text := eachItem(v, refusedContentPart, func(msg json.RawMessage) string {
				return memberContentRefusal(msg, "content", layout, 0)
			}); text != "" {
				return text
			}
		case layout == gateway.ContentMessages && strings.EqualFold(k, "system"):
			// A system prompt holds text only.
			if text := textOnly(v); text != "" {
				return text
			}
		case layout == gateway.ContentResponses && strings.EqualFold(k, "instructions"):
			// Instructions are a string; a list of items would be content the input rule does not read.
			if v = bytes.TrimSpace(v); !bytes.Equal(v, []byte("null")) && (len(v) == 0 || v[0] != '"') {
				return refusedContentPart
			}
		case layout == gateway.ContentResponses && strings.EqualFold(k, "input"):
			// The input is a string or a list of items. The rule refuses any other value itself: it
			// does not count on the input rule.
			if v = bytes.TrimSpace(v); len(v) > 0 && v[0] == '"' {
				continue
			}
			if text := eachItem(v, refusedContentPart, func(it json.RawMessage) string {
				m, isObject := membersNamed(it, "type")
				if !isObject {
					return refusedContentPart
				}
				typ, _ := exactString(m["type"], "type", true)
				field := "content" // a message, typed or not
				switch {
				case typ == nil || *typ == "message":
				case *typ == "function_call_output" || *typ == "custom_tool_call_output":
					field = "output"
				default:
					return ""
				}
				return memberContentRefusal(it, field, layout, 0)
			}); text != "" {
				return text
			}
		}
	}
	return ""
}

// memberContentRefusal checks the member named field of the object raw: absent, null or a string
// passes; a list is checked part by part; any other value, or a key in another casing or twice, is
// refused.
func memberContentRefusal(raw json.RawMessage, field string, layout gateway.ContentLayout, depth int) string {
	m, isObject := membersNamed(raw, field)
	if !isObject {
		return refusedContentPart
	}
	c := m[field]
	switch {
	case len(c) == 0:
		return ""
	case len(c) > 1 || c[0].key != field:
		return refusedContentPart
	}
	return partsRefusal(c[0].value, layout, depth)
}

// partsRefusal checks a content value: null or a string passes, a list is checked part by part.
func partsRefusal(v json.RawMessage, layout gateway.ContentLayout, depth int) string {
	v = bytes.TrimSpace(v)
	switch {
	case bytes.Equal(v, []byte("null")) || len(v) > 0 && v[0] == '"':
		return ""
	case !isList(v) || depth >= maxContentDepth:
		return refusedContentPart
	}
	return eachItem(v, refusedContentPart, func(p json.RawMessage) string {
		m, isObject := membersNamed(p, "type")
		if !isObject {
			return refusedContentPart
		}
		typ, ok := exactString(m["type"], "type", false)
		if !ok || typ == nil {
			return refusedContentPart
		}
		var text string
		switch layout {
		case gateway.ContentChat:
			text = chatPartRefusal(p, *typ)
		case gateway.ContentResponses:
			text = responsesPartRefusal(p, *typ)
		default:
			text = messagesBlockRefusal(p, *typ, depth)
		}
		return text
	})
}

// chatPartRefusal checks a chat completions content part of type typ.
func chatPartRefusal(p json.RawMessage, typ string) string {
	switch typ {
	case "text", "refusal", "input_audio": // input_audio holds its data inline
		return ""
	case "image_url":
		v, ok := oneMember(p, "image_url")
		if !ok {
			return refusedContentPart
		}
		if v = bytes.TrimSpace(v); len(v) > 0 && v[0] == '"' {
			return inlineURL(v) // a URL given as a string, as some providers read it
		}
		m, isObject := membersNamed(v, "url")
		if !isObject {
			return refusedContentPart
		}
		u, ok := exactString(m["url"], "url", false)
		if !ok || u == nil {
			return refusedContentPart
		}
		return dataURL(*u)
	case "file":
		v, ok := oneMember(p, "file")
		if !ok {
			return refusedContentPart
		}
		return inlineFile(v, true) // chat completions documents file_data as base64
	}
	return refusedContentPart
}

// responsesPartRefusal checks a Responses content part of type typ.
func responsesPartRefusal(p json.RawMessage, typ string) string {
	switch typ {
	case "input_text", "output_text", "refusal":
		return ""
	case "input_image":
		m, isObject := membersNamed(p, "image_url", "file_id")
		if !isObject {
			return refusedContentPart
		}
		if text := nullOnly(m["file_id"], "file_id"); text != "" {
			return text
		}
		u, ok := exactString(m["image_url"], "image_url", false)
		if !ok || u == nil {
			return refusedContentPart
		}
		return dataURL(*u)
	case "input_file":
		return inlineFile(p, false) // Responses documents no raw base64 for file_data
	}
	return refusedContentPart
}

// messagesBlockRefusal checks a Messages content block of type typ at nesting depth.
func messagesBlockRefusal(p json.RawMessage, typ string, depth int) string {
	switch typ {
	case "text", "thinking", "redacted_thinking", "tool_use":
		return ""
	case "tool_result":
		return memberContentRefusal(p, "content", gateway.ContentMessages, depth+1)
	case "search_result":
		// Its source is a citation label, which the provider does not fetch; its content is text.
		v, ok := oneMember(p, "content")
		if !ok {
			return refusedContentPart
		}
		return textOnly(v)
	case "image", "document":
	default:
		return refusedContentPart
	}
	src, ok := oneMember(p, "source")
	if !ok {
		return refusedContentPart
	}
	m, isObject := membersNamed(src, "type")
	if !isObject {
		return refusedContentPart
	}
	st, ok := exactString(m["type"], "type", false)
	if !ok || st == nil {
		return refusedContentPart
	}
	switch {
	case *st == "base64":
		// The Messages API documents the data of a base64 source as raw base64.
		d, ok := oneMember(src, "data")
		if !ok {
			return refusedContentPart
		}
		var data string
		if json.Unmarshal(d, &data) != nil {
			return refusedContentPart
		}
		if !isBase64(data) {
			return refusedInline
		}
		return ""
	case *st == "url" || *st == "file":
		return refusedInline
	case typ == "document" && *st == "text":
		return ""
	case typ == "document" && *st == "content":
		return memberContentRefusal(src, "content", gateway.ContentMessages, depth+1)
	}
	return refusedContentPart
}

// inlineFile checks a file object: a provider file ID or a file URL, in any casing, is refused; the
// data must be one string member file_data, spelt exactly, that is a base64 data: URL, or raw base64
// when rawBase64 is set (only where the format documents it).
func inlineFile(v json.RawMessage, rawBase64 bool) string {
	m, isObject := membersNamed(v, "file_id", "file_url", "file_data")
	if !isObject {
		return refusedContentPart
	}
	for _, name := range []string{"file_id", "file_url"} {
		if text := nullOnly(m[name], name); text != "" {
			return text
		}
	}
	d, ok := exactString(m["file_data"], "file_data", false)
	if !ok || d == nil || *d == "" {
		return refusedContentPart
	}
	if rawBase64 && isBase64(*d) {
		return ""
	}
	return dataURL(*d)
}

// nullOnly checks the members named name of a field that would name content the provider holds or
// fetches: any value but null is refused as not inline. A null is no value, as clients send it for
// an unset field, but it must be spelt exactly and be there once.
func nullOnly(members []member, name string) string {
	for _, mb := range members {
		if !bytes.Equal(bytes.TrimSpace(mb.value), []byte("null")) {
			return refusedInline
		}
	}
	if len(members) > 1 || len(members) == 1 && members[0].key != name {
		return refusedContentPart
	}
	return ""
}

// isBase64 reports whether d is base64 data: the letters of the standard or the URL alphabet,
// padding, and white space between lines.
func isBase64(d string) bool {
	for _, c := range []byte(d) {
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '+' || c == '/' || c == '-' || c == '_' || c == '=':
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
		default:
			return false
		}
	}
	return d != ""
}

// textOnly checks a value that may hold text only: null, a string, or a list of blocks of type
// "text".
func textOnly(v json.RawMessage) string {
	v = bytes.TrimSpace(v)
	if bytes.Equal(v, []byte("null")) || len(v) > 0 && v[0] == '"' {
		return ""
	}
	return eachItem(v, refusedContentPart, func(b json.RawMessage) string {
		m, isObject := membersNamed(b, "type")
		if !isObject {
			return refusedContentPart
		}
		if typ, ok := exactString(m["type"], "type", false); !ok || typ == nil || *typ != "text" {
			return refusedContentPart
		}
		return ""
	})
}

// inlineURL checks a URL given as a JSON string.
func inlineURL(v json.RawMessage) string {
	var u string
	if json.Unmarshal(v, &u) != nil {
		return refusedContentPart
	}
	return dataURL(u)
}

// dataURL passes a data: URL of the base64 form (RFC 2397), data:[<media type>][;<parameter>];base64,
// with a base64 payload. The scheme and the base64 token are matched in any casing. It refuses any
// other URL, and a data: URL whose payload is not base64.
func dataURL(u string) string {
	if len(u) < len("data:") || !strings.EqualFold(u[:len("data:")], "data:") {
		return refusedInline
	}
	meta, payload, ok := strings.Cut(u[len("data:"):], ",")
	const token = ";base64"
	if !ok || len(meta) < len(token) || !strings.EqualFold(meta[len(meta)-len(token):], token) || !isBase64(payload) {
		return refusedInline
	}
	return ""
}

// oneMember returns the value of the one member named name of the object p, spelt exactly.
func oneMember(p json.RawMessage, name string) (json.RawMessage, bool) {
	m, isObject := membersNamed(p, name)
	if !isObject || len(m[name]) != 1 || m[name][0].key != name {
		return nil, false
	}
	return m[name][0].value, true
}

// isNull reports whether the JSON value v is null.
func isNull(v json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(v), []byte("null"))
}

func isList(v json.RawMessage) bool {
	v = bytes.TrimSpace(v)
	return len(v) > 0 && v[0] == '['
}

// MaxListItems is the most items of one list that the request rules walk (#1836): the messages, the input items, the
// content parts. A 32 MiB body with this many items has 512 bytes an item on average; a conversation that long passes
// the context window of a model first. The cap bounds the work of the walk, and a body over it is refused.
const MaxListItems = 1 << 16

// refusedTooManyItems is the refusal of a list with more than MaxListItems items.
var refusedTooManyItems = "refused: a list in the body has more than " + strconv.Itoa(MaxListItems) + " items"

// eachItem calls check for each item of the JSON list v, in order, and returns the first refusal text that check
// returns, or "". It keeps no list of the items. A value that is not a list gives notList; a list with more than
// MaxListItems items gives refusedTooManyItems.
func eachItem(v json.RawMessage, notList string, check func(it json.RawMessage) string) string {
	var text string
	isList, tooMany := walkItems(v, func(it json.RawMessage) bool {
		text = check(it)
		return text == ""
	})
	switch {
	case !isList:
		return notList
	case tooMany:
		return refusedTooManyItems
	}
	return text
}

// walkItems calls f with each item of the JSON list v, in order, until f returns false. It keeps no list of the items.
// isList is false when v is not a list. tooMany is set when v has more than MaxListItems items: f is not called for
// the items past the cap. The request rules and the tools filter walk a list with it.
func walkItems(v json.RawMessage, f func(it json.RawMessage) bool) (isList, tooMany bool) {
	n := 0
	isList = eachElement(v, func(it []byte) bool {
		if n++; n > MaxListItems {
			tooMany = true
			return false
		}
		return f(it)
	})
	return isList, isList && tooMany
}

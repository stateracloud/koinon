// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/stateracloud/koinon/internal/gateway"
)

// The refusals of a format's request rules beyond Rendering.Reject. Each is final: the request is
// not sent upstream.
const (
	refusedInputItem  = "refused: an input item of this type is not allowed"
	refusedReasoning  = "refused: a reasoning input item needs its encrypted_content"
	refusedToolChoice = "refused: a tool_choice of this type is not allowed"
	refusedToolsCase  = "refused: the field tools is allowed only in this casing"
)

// requestRuleRefusal returns the refusal text (403) for a body that breaks the rendering's input,
// tool_choice or tools rule, or "" when it keeps them. A field name is matched in any casing, as a
// provider may read it. Inside a value, the keys that decide a rule must be spelt exactly and be
// there once: an item whose type key is in another casing or twice is refused, not guessed at.
func requestRuleRefusal(fields map[string]json.RawMessage, r gateway.Rendering) string {
	filtersTools := false
	for _, bf := range r.Body {
		filtersTools = filtersTools || bf.Field == "tools"
	}
	for k, v := range fields {
		switch {
		case filtersTools && k != "tools" && strings.EqualFold(k, "tools"):
			// The tools filter reads the key "tools"; another casing would pass unfiltered.
			return refusedToolsCase
		case r.InputItems != nil && strings.EqualFold(k, "input"):
			if text := inputRefusal(v, *r.InputItems, r.FullReasoning); text != "" {
				return text
			}
		case r.ToolChoice != nil && strings.EqualFold(k, "tool_choice") && !toolChoiceKept(v, *r.ToolChoice):
			return refusedToolChoice
		}
	}
	return ""
}

// inputRefusal checks each item of an input list against the keep-list. An input that is not a list
// (a string) has no items. An item is kept when its type is in the list, or when it has no type
// (a missing or null type key) and the list keeps untyped items and the item has a string role.
// With fullReasoning, a reasoning item needs a non-empty string encrypted_content.
func inputRefusal(input json.RawMessage, keep gateway.ToolKeep, fullReasoning bool) string {
	var items []json.RawMessage
	if json.Unmarshal(input, &items) != nil {
		return ""
	}
	for _, it := range items {
		m, isObject := membersNamed(it, "type", "role", "encrypted_content")
		if !isObject {
			return refusedInputItem
		}
		typ, ok := exactString(m["type"], "type", true)
		if !ok {
			return refusedInputItem
		}
		if typ == nil {
			if role, ok := exactString(m["role"], "role", false); !keep.Untyped || !ok || role == nil {
				return refusedInputItem
			}
			continue
		}
		if !keep.Keeps(typ) {
			return refusedInputItem
		}
		// A message is sent with its role, typed or not: one with only an ID names a stored item.
		if *typ == "message" {
			if role, ok := exactString(m["role"], "role", false); !ok || role == nil {
				return refusedInputItem
			}
		}
		if fullReasoning && *typ == "reasoning" {
			if enc, ok := exactString(m["encrypted_content"], "encrypted_content", false); !ok || enc == nil || *enc == "" {
				return refusedReasoning
			}
		}
	}
	return ""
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

// toolChoiceKept reports whether a tool_choice value passes the keep-list: null or a string mode,
// or an object with exactly one type key, spelt "type", whose value the keep-list keeps exactly.
func toolChoiceKept(v json.RawMessage, keep gateway.ToolKeep) bool {
	v = bytes.TrimSpace(v)
	if len(v) == 0 || bytes.Equal(v, []byte("null")) || v[0] == '"' {
		return true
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

// membersNamed returns, for each name, every top-level member of the JSON object raw whose key is that
// name in any casing, in order, a key that is in the object more than once included. The map is keyed
// by the names as given. isObject is false when raw is not a well-formed object.
func membersNamed(raw json.RawMessage, names ...string) (members map[string][]member, isObject bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	members = map[string][]member{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		k, _ := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, false
		}
		for _, n := range names {
			if strings.EqualFold(k, n) {
				members[n] = append(members[n], member{key: k, value: v})
			}
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, false
	}
	return members, true
}

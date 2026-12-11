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
	refusedItemReference = "refused: an input item of type item_reference is not allowed"
	refusedToolChoice    = "refused: a tool_choice of this type is not allowed"
)

// requestRuleRefusal returns the refusal text (403) for a body that breaks the rendering's input or
// tool_choice rule, or "" when it keeps them. The body is read as a provider may read it: a field
// name in any casing, and every value of a key that is in the object more than once.
func requestRuleRefusal(fields map[string]json.RawMessage, r gateway.Rendering) string {
	for k, v := range fields {
		switch {
		case r.RefuseItemReferences && strings.EqualFold(k, "input") && hasItemReference(v):
			return refusedItemReference
		case r.ToolChoice != nil && strings.EqualFold(k, "tool_choice") && !toolChoiceKept(v, *r.ToolChoice):
			return refusedToolChoice
		}
	}
	return ""
}

// hasItemReference reports whether an input list holds an item reference: an item with the type
// item_reference, or an item without a type and without a role, which the Responses API reads as a
// reference to a stored item (its item_reference type is optional). An input that is not a list
// (a string) holds none. An item that is not an object is left to the provider, which refuses it.
func hasItemReference(input json.RawMessage) bool {
	var items []json.RawMessage
	if json.Unmarshal(input, &items) != nil {
		return false
	}
	for _, it := range items {
		types, isObject := membersNamed(it, "type")
		if !isObject {
			continue
		}
		typed := false
		for _, t := range types {
			var s *string
			if json.Unmarshal(t.value, &s) != nil {
				typed = true // a type that is not a string is not a reference; the provider refuses it
				continue
			}
			if s == nil {
				continue
			}
			typed = true
			if strings.EqualFold(*s, "item_reference") {
				return true
			}
		}
		if roles, _ := membersNamed(it, "role"); !typed && len(roles) == 0 {
			return true
		}
	}
	return false
}

// toolChoiceKept reports whether a tool_choice value passes the keep-list: null or a string mode,
// or an object with exactly one type key, spelt "type", whose value the keep-list keeps exactly.
func toolChoiceKept(v json.RawMessage, keep gateway.ToolKeep) bool {
	v = bytes.TrimSpace(v)
	if len(v) == 0 || bytes.Equal(v, []byte("null")) || v[0] == '"' {
		return true
	}
	types, isObject := membersNamed(v, "type")
	if !isObject || len(types) != 1 || types[0].key != "type" {
		return false
	}
	var s string
	if json.Unmarshal(types[0].value, &s) != nil {
		return false
	}
	return keep.Keeps(&s)
}

// member is one key of a JSON object and its value.
type member struct {
	key   string
	value json.RawMessage
}

// membersNamed returns, in order, every top-level member of the JSON object raw whose key is name in
// any casing, a key that is in the object more than once included. isObject is false when raw is not
// a well-formed object.
func membersNamed(raw json.RawMessage, name string) (members []member, isObject bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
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
		if strings.EqualFold(k, name) {
			members = append(members, member{key: k, value: v})
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, false
	}
	return members, true
}

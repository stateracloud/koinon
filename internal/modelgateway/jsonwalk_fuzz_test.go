// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stateracloud/koinon/internal/gateway"
)

// FuzzJSONWalk checks the walk that the request rules and the body rewrite read (#1836) against encoding/json: on
// any input it never panics, and on valid JSON it finds the same members and items, as the same bytes, as
// json.Decoder and json.Unmarshal do. A different split would let a rule read another value than the provider reads.
// The upstream body made of the members decodes to the same object as the input. The tools filter, which writes the
// kept tools of a list in place, keeps the tools that a filter on what encoding/json reads keeps.
func FuzzJSONWalk(f *testing.F) {
	bs := string(rune(92)) // a backslash
	for _, s := range []string{
		`{}`, `[]`, ` { "a" : 1 , "b":[1,{"c":"]}"}] } `, `[1, "x", {"y":[null,true,false]}, -0.5e+3]`,
		`{"a":"q` + bs + `"","b":"` + bs + bs + `"}`, `{"` + bs + `u0073tore":true,"store":false}`,
		`{"k":1,"k":2}`, `"s"`, `null`, `{"a":{"b":{"c":[[[]]]}}}`, `{"a":1,}`, `[1,]`, `{"a"}`, `{`, `[`,
		"{\"\xff\":1}", `{"t":"` + bs + `ud800"}`,
		`[{"type":"function","name":"f"}, {"type":"mcp"} ,{"name":"u"},{"Type":"function"},{"type":null}]`,
		`[{"type":"mcp","type":"function","name":"twice"},{"a":1, "a" :[2,3],"b":{}}]`,
		`[{"` + bs + `u0061":1,"a":2},{"type":7}]`, "[{\"\xff\":1,\"\xfe\":2}]", `[{},0]`, ` null `,
		`{"` + strings.Repeat("k", MaxKeyBytes) + `":1}`, `{"a":1,"` + strings.Repeat(bs+"n", MaxKeyBytes/2+1) + `":2}`,
		`[{"name":"t","` + strings.Repeat("k", MaxKeyBytes+1) + `":1}]`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		ms, objOK, over := topMembers(b)
		var els []json.RawMessage
		arrOK := eachElement(b, func(el []byte) bool { els = append(els, el); return true })
		if !json.Valid(b) {
			return // only no panic
		}
		first := bytes.TrimLeft(b, " \t\r\n")
		if objOK != (first[0] == '{') {
			t.Fatalf("objectMembers ok %v on %q", objOK, b)
		}
		if arrOK != (first[0] == '[') {
			t.Fatalf("eachElement ok %v on %q", arrOK, b)
		}
		if objOK && over != overMembers {
			// The members as json.Decoder reads them, then the last of each key at the place of the last.
			dec := json.NewDecoder(bytes.NewReader(b))
			_, _ = dec.Token()
			var all []jsonMember
			for dec.More() {
				tok, _ := dec.Token()
				var v json.RawMessage
				if err := dec.Decode(&v); err != nil {
					t.Fatal(err)
				}
				all = append(all, jsonMember{key: tok.(string), value: v})
			}
			if over == overKeyBytes {
				// A decoded byte is written in at most 6 bytes, so a key over the cap decodes to more than a sixth of it.
				if !slices.ContainsFunc(all, func(m jsonMember) bool { return 6*len(m.key) > MaxKeyBytes }) {
					t.Fatalf("%q: a key longer than %d bytes, but no key is that long", b, MaxKeyBytes)
				}
				return
			}
			var want []jsonMember
			for i, m := range all {
				if !slices.ContainsFunc(all[i+1:], func(n jsonMember) bool { return n.key == m.key }) {
					want = append(want, m)
				}
			}
			if !slices.EqualFunc(ms, want, func(a, b jsonMember) bool { return a.key == b.key && bytes.Equal(a.value, b.value) }) {
				t.Fatalf("members of %q: got %v, want %v", b, ms, want)
			}
			for _, m := range ms {
				var k string
				if err := json.Unmarshal(m.rawKey, &k); err != nil || k != m.key || !strings.HasPrefix(string(m.rawKey), `"`) {
					t.Fatalf("raw key %q of %q reads %q, not %q", m.rawKey, b, k, m.key)
				}
			}
			// The upstream body, with no rule to apply, decodes to the object that the input decodes to.
			parts, err := rewriteBody(ms, gateway.Rendering{}, route{}, false)
			if err != nil {
				t.Fatal(err)
			}
			var got, in map[string]any
			if err := json.Unmarshal(bytes.Join(parts, nil), &got); err != nil {
				t.Fatalf("upstream body of %q: %v", b, err)
			}
			if err := json.Unmarshal(b, &in); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, in) {
				t.Fatalf("upstream body of %q decodes to %v, the input to %v", b, got, in)
			}
		}
		if over == overMembers && (!objOK || bytes.Count(b, []byte(":")) <= MaxTopMembers) {
			t.Fatalf("%q: too many members with ok %v", b, objOK)
		}
		if arrOK {
			var want []json.RawMessage
			if err := json.Unmarshal(b, &want); err != nil {
				t.Fatal(err)
			}
			if !slices.EqualFunc(els, want, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }) {
				t.Fatalf("items of %q: got %q, want %q", b, els, want)
			}
			checkToolsFilter(t, b, want)
		}
		if string(bytes.TrimSpace(b)) == "null" {
			checkToolsFilter(t, b, nil) // a null tools value is an empty list
		}
	})
}

// checkToolsFilter checks keepClientTools on the list b, whose items are items, against a filter on what
// encoding/json reads: the kept tools decode to the same values, in order. A list with a tool that is not an object
// or whose type is not a string is refused. The filter may also refuse a tool with too many members or a key over
// MaxKeyBytes, or a tool with a key twice that does not fit in its place. A null list is an empty list.
func checkToolsFilter(t *testing.T, b []byte, items []json.RawMessage) {
	keep := gateway.ToolKeep{Untyped: true, Types: []string{"function"}, StrictType: true}
	var want []any
	refused := false
	for _, it := range items {
		var m map[string]json.RawMessage
		if json.Unmarshal(it, &m) != nil || m == nil {
			refused = true
			break
		}
		var typ *string
		if v, ok := m["type"]; ok && json.Unmarshal(v, &typ) != nil {
			refused = true
			break
		}
		cased := false
		for k := range m {
			cased = cased || k != "type" && strings.EqualFold(k, "type")
		}
		if !keep.Keeps(typ) || cased {
			continue
		}
		var v any
		if err := json.Unmarshal(it, &v); err != nil {
			t.Fatal(err)
		}
		want = append(want, v)
	}
	got, err := keepClientTools(bytes.Clone(bytes.TrimSpace(b)), keep)
	switch {
	case refused && err == nil:
		t.Fatalf("tools %q: kept %q, want a refusal", b, got)
	case refused:
		return
	case errors.Is(err, errToolTooManyMembers) || errors.Is(err, errToolLongKey) ||
		err != nil && strings.Contains(err.Error(), "does not fit"):
		return
	case err != nil:
		t.Fatalf("tools %q: %v", b, err)
	}
	var gotV []any
	if err := json.Unmarshal(got, &gotV); err != nil {
		t.Fatalf("tools %q: kept %q: %v", b, got, err)
	}
	if len(gotV) != len(want) || len(want) > 0 && !reflect.DeepEqual(gotV, want) {
		t.Fatalf("tools %q: kept %v, want %v", b, gotV, want)
	}
	// A kept tool has each key once: a parser that keeps the first value of a key reads what the filter read.
	eachElement(got, func(tool []byte) bool {
		if _, dup, _, _ := objectMembers(tool); dup {
			t.Fatalf("tools %q: kept %q with a key twice", b, tool)
		}
		return true
	})
}

// FuzzDecodeKey checks the key decoder of the walk (#1836) against encoding/json: on any bytes between the quotes it
// never panics, and on a valid JSON string it decodes the same key as json.Unmarshal, also into a buffer that holds
// bytes already.
func FuzzDecodeKey(f *testing.F) {
	bs := string(rune(92)) // a backslash
	for _, s := range []string{
		`content`, `cont` + bs + `u0065nt`, bs + `"` + bs + bs + bs + `/` + bs + `b` + bs + `f` + bs + `n` + bs + `r` + bs + `t`,
		bs + `ud83d` + bs + `ude00`, bs + `ud800`, bs + `ud800x`, bs + `ude00` + bs + `ud800`, bs + `uD83D` + bs + `uDE00`,
		"\xff", "a\xe2\x82", "é", bs, bs + `u12`, bs + `x`, `"`, "\x01",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		raw := append(append([]byte{'"'}, b...), '"')
		got := appendKey(nil, raw)
		prefixed := appendKey([]byte("pre"), raw)
		var want string
		if json.Unmarshal(raw, &want) != nil {
			return // only no panic
		}
		if string(got) != want || string(prefixed) != "pre"+want || decodeKey(raw) != want {
			t.Fatalf("key %q: got %q (into a buffer %q, decodeKey %q), want %q", raw, got, prefixed, decodeKey(raw), want)
		}
	})
}

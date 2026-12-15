// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"bytes"
	"encoding/json"
	"slices"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// The walk reads JSON that json.Valid accepted (the handler checks the whole request body once) and returns parts of
// it, not copies (#1836): a long-context request is read once, and its members and items are slices of the same
// bytes. On bytes that are not valid JSON it returns ok false or a wrong split, never a panic.

// jsonMember is one member of a JSON object: its key as written (with the quotes), the key as JSON decodes it, and
// its value. rawKey and value are parts of the object's bytes.
type jsonMember struct {
	rawKey []byte
	key    string
	value  json.RawMessage
}

// MaxTopMembers is the most top-level members that a request body may have, a key that is there twice counted each
// time (#1836). A request of the model APIs has a few tens of them; the cap bounds the list that the walk keeps.
const MaxTopMembers = 1024

// MaxKeyBytes is the longest member key, as written between its quotes, that a request body or a tool may have
// (#1836). A key of the model APIs has at most about 25 bytes. The cap bounds the keys that the walk decodes and
// keeps: the walk of one object with MaxTopMembers keys at the cap holds at most about 0.6 MiB (MaxCallFixedBytes).
const MaxKeyBytes = 64

// overCap names the cap of an object that the walk refuses.
type overCap int

const (
	withinCaps   overCap = iota
	overMembers          // more than MaxTopMembers members
	overKeyBytes         // a key longer than MaxKeyBytes as written
)

// topMembers returns the members of the JSON object raw that the checks read and the upstream gets: one member for
// each key, the last one, at the place of the last one, as json.Unmarshal into a map keeps it. A key with an escape or
// a byte outside printable ASCII is written again as Go encodes it, so the upstream reads the key that the checks read.
// over is set, and nothing returned, when raw has more than MaxTopMembers members or a key longer than MaxKeyBytes.
func topMembers(raw []byte) (ms []jsonMember, ok bool, over overCap) {
	ms, _, ok, over = objectMembers(raw)
	return ms, ok, over
}

// objectMembers is topMembers, and also reports whether raw has a key more than once (dup).
func objectMembers(raw []byte) (ms []jsonMember, dup, ok bool, over overCap) {
	at := map[string]int{}
	n := 0
	ok = eachMember(raw, func(rawKey, value []byte) bool {
		if n++; n > MaxTopMembers {
			over = overMembers
			return false
		}
		// The length is checked before the key is decoded.
		if len(rawKey)-2 > MaxKeyBytes {
			over = overKeyBytes
			return false
		}
		key := decodeKey(rawKey)
		if i, seen := at[key]; seen {
			ms[i].value = nil // a value is never empty: nil marks a member that a later one replaces
			dup = true
		}
		at[key] = len(ms)
		ms = append(ms, jsonMember{rawKey: rawKey, key: key, value: value})
		return true
	})
	if !ok || over != withinCaps {
		return nil, false, ok, over
	}
	ms = slices.DeleteFunc(ms, func(m jsonMember) bool { return m.value == nil })
	for i := range ms {
		if !plainKey(ms[i].rawKey) {
			ms[i].rawKey, _ = json.Marshal(ms[i].key) // a string always encodes
		}
	}
	return ms, dup, true, withinCaps
}

// eachMember calls f with the key as written and the value of each member of the JSON object raw, in order, until f
// returns false. It reports whether raw is an object.
func eachMember(raw []byte, f func(rawKey, value []byte) bool) bool {
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return false
	}
	i = skipSpace(raw, i+1)
	if i < len(raw) && raw[i] == '}' {
		return skipSpace(raw, i+1) == len(raw)
	}
	for {
		if i >= len(raw) || raw[i] != '"' {
			return false
		}
		ke := stringEnd(raw, i)
		if ke < 0 {
			return false
		}
		rawKey := raw[i:ke]
		if i = skipSpace(raw, ke); i >= len(raw) || raw[i] != ':' {
			return false
		}
		vs := skipSpace(raw, i+1)
		ve := valueEnd(raw, vs)
		if ve < 0 {
			return false
		}
		if !f(rawKey, raw[vs:ve]) {
			return true
		}
		if i = skipSpace(raw, ve); i >= len(raw) {
			return false
		}
		switch raw[i] {
		case '}':
			return skipSpace(raw, i+1) == len(raw)
		case ',':
			i = skipSpace(raw, i+1)
		default:
			return false
		}
	}
}

// eachElement calls f with each element of the JSON array raw, in order, until f returns false. It keeps no list of
// the elements. It reports whether raw is an array; when f stops the walk, the rest of raw is not checked.
func eachElement(raw []byte, f func(el []byte) bool) bool {
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '[' {
		return false
	}
	i = skipSpace(raw, i+1)
	if i < len(raw) && raw[i] == ']' {
		return skipSpace(raw, i+1) == len(raw)
	}
	for {
		e := valueEnd(raw, i)
		if e < 0 {
			return false
		}
		if !f(raw[i:e]) {
			return true
		}
		if i = skipSpace(raw, e); i >= len(raw) {
			return false
		}
		switch raw[i] {
		case ']':
			return skipSpace(raw, i+1) == len(raw)
		case ',':
			i = skipSpace(raw, i+1)
		default:
			return false
		}
	}
}

// plainKey reports whether the key as written (with the quotes) has no escape and only printable ASCII: then its
// bytes are the key as JSON decodes it.
func plainKey(rawKey []byte) bool {
	for _, c := range rawKey[1 : len(rawKey)-1] {
		if c == '\\' || c < 0x20 || c >= 0x80 {
			return false
		}
	}
	return true
}

// decodeKey is the key as JSON decodes it: escapes resolved, and an invalid UTF-8 byte read as U+FFFD, as
// json.Unmarshal reads the key of a map.
func decodeKey(rawKey []byte) string {
	if plainKey(rawKey) {
		return string(rawKey[1 : len(rawKey)-1])
	}
	return string(appendKey(nil, rawKey))
}

// appendKey appends to dst the key as written (with the quotes) as JSON decodes it, as decodeKey does, and returns
// the result. A caller that decodes many keys gives it the same buffer each time, so the walk of an object with many
// escaped keys allocates no memory for each key (#1836). It decodes as encoding/json does: an escaped surrogate pair
// is one character, and a lone surrogate or an invalid UTF-8 byte is U+FFFD. On a key that is not a valid JSON string
// it returns dst with nothing appended, as json.Unmarshal leaves the key empty.
func appendKey(dst, rawKey []byte) []byte {
	start := len(dst)
	s := rawKey[1 : len(rawKey)-1]
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '\\':
			if i+1 >= len(s) {
				return dst[:start]
			}
			switch e := s[i+1]; e {
			case '"', '\\', '/':
				dst = append(dst, e)
			case 'b':
				dst = append(dst, '\b')
			case 'f':
				dst = append(dst, '\f')
			case 'n':
				dst = append(dst, '\n')
			case 'r':
				dst = append(dst, '\r')
			case 't':
				dst = append(dst, '\t')
			case 'u':
				r := hex4(s[i:])
				if r < 0 {
					return dst[:start]
				}
				i += 6
				if utf16.IsSurrogate(r) {
					if d := utf16.DecodeRune(r, hex4(s[i:])); d != unicode.ReplacementChar {
						r = d
						i += 6
					} else {
						r = unicode.ReplacementChar
					}
				}
				dst = utf8.AppendRune(dst, r)
				continue
			default:
				return dst[:start]
			}
			i += 2
		case c == '"' || c < ' ':
			return dst[:start]
		case c < utf8.RuneSelf:
			dst = append(dst, c)
			i++
		default:
			r, size := utf8.DecodeRune(s[i:])
			if r == utf8.RuneError && size == 1 {
				dst = utf8.AppendRune(dst, unicode.ReplacementChar)
			} else {
				dst = append(dst, s[i:i+size]...)
			}
			i += size
		}
	}
	return dst
}

// hex4 is the character of the escape \uXXXX at the start of s, and -1 when s does not start with one.
func hex4(s []byte) rune {
	if len(s) < 6 || s[0] != '\\' || s[1] != 'u' {
		return -1
	}
	var r rune
	for _, c := range s[2:6] {
		switch {
		case '0' <= c && c <= '9':
			c -= '0'
		case 'a' <= c && c <= 'f':
			c = c - 'a' + 10
		case 'A' <= c && c <= 'F':
			c = c - 'A' + 10
		default:
			return -1
		}
		r = r*16 + rune(c)
	}
	return r
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// stringEnd is the index after the JSON string that starts at b[i] (a quote), or -1.
func stringEnd(b []byte, i int) int {
	for j := i + 1; j < len(b); {
		k := bytes.IndexByte(b[j:], '"')
		if k < 0 {
			return -1
		}
		q := j + k
		// The quote ends the string when an even number of backslashes is before it.
		n := 0
		for p := q - 1; p > i && b[p] == '\\'; p-- {
			n++
		}
		if n%2 == 0 {
			return q + 1
		}
		j = q + 1
	}
	return -1
}

// endsLiteral reports whether c ends a number, true, false or null.
func endsLiteral(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', ',', ']', '}', ':':
		return true
	}
	return false
}

// valueEnd is the index after the JSON value that starts at b[i], or -1.
func valueEnd(b []byte, i int) int {
	if i >= len(b) {
		return -1
	}
	switch b[i] {
	case '"':
		return stringEnd(b, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(b); j++ {
			switch b[j] {
			case '"':
				e := stringEnd(b, j)
				if e < 0 {
					return -1
				}
				j = e - 1
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return j + 1
				}
			}
		}
		return -1
	default: // a number, true, false or null
		j := i
		for j < len(b) && !endsLiteral(b[j]) {
			j++
		}
		if j == i {
			return -1
		}
		return j
	}
}

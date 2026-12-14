// SPDX-License-Identifier: Apache-2.0

package gitleaksrules

import (
	"slices"
	"testing"
)

// TestVendorShape checks the criterion of the MCP path's vendor secret check on made-up rules, one bound at a
// time: the prefix, the fixed and the ranged body, an open body, and text before the secret.
func TestVendorShape(t *testing.T) {
	for _, c := range []struct {
		regex string
		group int
		want  bool
		fixed bool // FixedVendorShape, the trace scrubber's no-floor criterion
	}{
		{regex: `abc[0-9]{8}`, want: true, fixed: true},
		{regex: `abc[0-9]{7}`},                                          // a fixed body under 8
		{regex: `abc[0-9]{4}`},                                          // far under 8
		{regex: `ab[0-9]{8}`},                                           // a prefix under 3
		{regex: `[a-z]bc[0-9]{8}`},                                      // a wide class is not a prefix
		{regex: `abc[0-9]{16,40}`, want: true},                          // a ranged body of 16
		{regex: `abc[0-9]{15,40}`},                                      // a ranged body under 16
		{regex: `abc[0-9]{8}(?:-[0-9]{8})?`},                            // a ranged body under 16, from an optional part
		{regex: `abc[0-9]{16,}`},                                        // an open body
		{regex: `abc[0-9]+`},                                            // an open body
		{regex: `key=(abc[0-9]{8})`, group: 1, fixed: true},             // a key name before the secret
		{regex: `(?i)token.{0,20}(abc[0-9]{8})`, group: 1, fixed: true}, // a keyword before the secret
		{regex: `\b(abc[0-9]{8})(?:['"]|$)`, want: true, fixed: true},
		{regex: `\b((?:abc|xyz)_[0-9]{8})\b`, want: true, fixed: true},
	} {
		r := Rule{ID: c.regex, Regex: c.regex, SecretGroup: c.group}
		if _, got := r.VendorShape(); got != c.want {
			t.Errorf("%s: vendor shape %v, want %v", c.regex, got, c.want)
		}
		if got := r.FixedVendorShape(); got != c.fixed {
			t.Errorf("%s: fixed vendor shape %v, want %v", c.regex, got, c.fixed)
		}
	}
}

// TestVendorShapeBounds: the lengths and the prefixes the check's tries rely on.
func TestVendorShapeBounds(t *testing.T) {
	for _, c := range []struct {
		regex               string
		secretMax, matchMax int
		anchors             []string
		wordStart           bool
	}{
		{`\b(abc[0-9]{8})(?:['"]|\\n|$)`, 11, 13, []string{"abc"}, true},
		{`abc[0-9]{16,40}`, 43, 43, []string{"abc"}, false},
		{`ABC_[a-z]{8}`, 12, 12, []string{"abc_"}, false},
		{`(?i)ABC_[a-z]{8}`, 28, 28, []string{"abc_"}, false}, // folded, [a-z] holds the 3-byte Kelvin sign
		{`gh[su]_[0-9a-zA-Z]{36}`, 40, 40, []string{"ghs_", "ghu_"}, false},
		{`\b((?:A3T[A-Z0-9]|AKIA)[A-Z2-7]{16})\b`, 20, 20, []string{"a3t", "aki"}, true}, // the prefix ends at a wide class
		{`(abc[0-9]{8})x+`, 11, 0, []string{"abc"}, false},                               // a match of no bound
	} {
		sh, ok := Rule{ID: c.regex, Regex: c.regex}.VendorShape()
		if !ok {
			t.Errorf("%s: not a vendor shape", c.regex)
			continue
		}
		if sh.SecretMax != c.secretMax || sh.MatchMax != c.matchMax || sh.WordStart != c.wordStart {
			t.Errorf("%s: secret %d, match %d, word start %v; want %d, %d, %v", c.regex, sh.SecretMax, sh.MatchMax, sh.WordStart, c.secretMax, c.matchMax, c.wordStart)
		}
		if c.anchors != nil && !slices.Equal(sh.Anchors, c.anchors) {
			t.Errorf("%s: prefixes %q, want %q", c.regex, sh.Anchors, c.anchors)
		}
	}
	// More prefixes than the bound: none, so the rule scans the whole text.
	if sh, ok := (Rule{Regex: `ab[0-3][0-3][0-3][0-3]_[0-9]{8}`}).VendorShape(); !ok || sh.Anchors != nil {
		t.Errorf("256 prefixes: a vendor shape %v, spelled out %d", ok, len(sh.Anchors))
	}
}

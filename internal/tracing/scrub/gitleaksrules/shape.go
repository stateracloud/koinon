// SPDX-License-Identifier: Apache-2.0

package gitleaksrules

import (
	"regexp/syntax"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FixedVendorShape reports whether the rule's secret is a literal vendor prefix of at least three
// characters followed by a body of one fixed length of at least eight characters: no open or ranged
// repeat, no optional part. Such a match is that vendor's key format, not prose or a hash. The
// generic rule (a value after a key name) and the rules that find a key by a keyword near it are
// never of this shape.
//
// The trace scrubber uses it to keep its list of rules applied without an entropy floor in step
// with the pinned set; the MCP path's vendor secret check takes its rules from it (ADR 0091,
// amendment 2026-12-13).
func (r Rule) FixedVendorShape() bool {
	_, ok := r.fixedShape()
	return ok
}

// Vendor is the shape of a rule of the MCP path's vendor secret check (ADR 0091, amendment 2026-12-13).
type Vendor struct {
	// SecretMax is the length in bytes of the longest secret the rule finds.
	SecretMax int
	// MatchMax is the length in bytes of the longest match of the whole expression, or 0 when it has no bound.
	MatchMax int
	// Anchors are the lower-case texts that every match starts with: the vendor prefix, with each choice of a
	// small class spelled out. It is nil when there are more than maxAnchors of them.
	Anchors []string
	// WordStart is set when the expression starts with a word boundary.
	WordStart bool
}

// maxAnchors bounds the spelled-out prefixes of one rule.
const maxAnchors = 64

// VendorShape reports whether the rule is a vendor shape: its whole expression starts with the secret (only
// zero-width assertions come before it, never a key name, a keyword or other text), and the secret is a literal
// vendor prefix of at least three characters followed by a body of either one fixed length of at least eight
// characters, or a bounded range of lengths of at least sixteen characters. An open body (no upper bound) is
// never a vendor shape. The MCP path's vendor secret check is built from these rules.
func (r Rule) VendorShape() (Vendor, bool) {
	re, err := syntax.Parse(r.Regex, syntax.Perl)
	if err != nil {
		return Vendor{}, false
	}
	re = re.Simplify()
	secret := secretNode(re, r.SecretGroup)
	if secret != nil && !startsWith(re, secret) {
		return Vendor{}, false
	}
	n := secret
	if n == nil {
		n = re // no capture group: the whole match is the secret
	}
	n = trimAssertions(n)
	p, ok := vendorBody(n)
	if !ok {
		return Vendor{}, false
	}
	_, hi, _ := lenRange(n, true)
	v := Vendor{SecretMax: hi}
	if _, mhi, bounded := lenRange(re, true); bounded {
		v.MatchMax = mhi
	}
	v.Anchors = anchors(n, p)
	v.WordStart = wordStart(re)
	return v, true
}

// wordStart reports whether every match of re starts with a word boundary: the first element of re is one.
func wordStart(re *syntax.Regexp) bool {
	for n := re; ; {
		switch {
		case n.Op == syntax.OpWordBoundary:
			return true
		case n.Op == syntax.OpCapture, n.Op == syntax.OpConcat && len(n.Sub) > 0:
			n = n.Sub[0]
		default:
			return false
		}
	}
}

// startsWith reports whether walking down the first element of re reaches the capture group whose content is
// secret.
func startsWith(re, secret *syntax.Regexp) bool {
	for n := re; ; {
		n = trimAssertions(n)
		switch {
		case n.Op == syntax.OpCapture && n.Sub[0] == secret:
			return true
		case n.Op == syntax.OpCapture:
			n = n.Sub[0] // a group around the secret's group
		case n.Op == syntax.OpConcat && len(n.Sub) > 0:
			n = n.Sub[0]
		default:
			return false
		}
	}
}

// vendorBody returns the length of the literal prefix of the secret n when n is a vendor shape: a prefix of at
// least 3 characters, then a body of one fixed length of at least 8 characters or of a bounded range of lengths
// of at least 16 characters.
func vendorBody(n *syntax.Regexp) (int, bool) {
	lo, hi, bounded := lenRange(n, false)
	p := literalPrefix(n)
	switch {
	case p < 3 || !bounded:
		return 0, false
	case lo == hi:
		return p, lo-p >= 8
	default:
		return p, lo-p >= 16
	}
}

// fixedShape returns the length of the rule's secret when it is a fixed vendor shape.
func (r Rule) fixedShape() (int, bool) {
	re, err := syntax.Parse(r.Regex, syntax.Perl)
	if err != nil {
		return 0, false
	}
	re = re.Simplify()
	n := secretNode(re, r.SecretGroup)
	if n == nil {
		n = re
	}
	n = trimAssertions(n)
	l, ok := fixedLen(n)
	p := literalPrefix(n)
	if !ok || p < 3 || l-p < 8 {
		return 0, false
	}
	return l, true
}

// secretNode returns the capture group that holds the secret: group, or the first one when group
// is zero (the way the scrubber and gitleaks pick it).
func secretNode(re *syntax.Regexp, group int) *syntax.Regexp {
	var found *syntax.Regexp
	var walk func(*syntax.Regexp)
	walk = func(n *syntax.Regexp) {
		if found != nil {
			return
		}
		if n.Op == syntax.OpCapture && (n.Cap == group || group == 0) {
			found = n.Sub[0]
			return
		}
		for _, s := range n.Sub {
			walk(s)
		}
	}
	walk(re)
	return found
}

func isAssertion(n *syntax.Regexp) bool {
	switch n.Op {
	case syntax.OpBeginText, syntax.OpEndText, syntax.OpBeginLine, syntax.OpEndLine,
		syntax.OpWordBoundary, syntax.OpEmptyMatch:
		return true
	}
	return false
}

// trimAssertions drops the zero-width assertions at both ends of a concatenation.
func trimAssertions(n *syntax.Regexp) *syntax.Regexp {
	if n.Op != syntax.OpConcat {
		return n
	}
	sub := n.Sub
	for len(sub) > 0 && isAssertion(sub[0]) {
		sub = sub[1:]
	}
	for len(sub) > 0 && isAssertion(sub[len(sub)-1]) {
		sub = sub[:len(sub)-1]
	}
	if len(sub) == 1 {
		return sub[0]
	}
	c := *n
	c.Sub = sub
	return &c
}

// fixedLen returns the one length in characters every match of n has, if there is one.
func fixedLen(n *syntax.Regexp) (int, bool) {
	lo, hi, bounded := lenRange(n, false)
	return lo, bounded && lo == hi
}

// lenRange returns the least and the most characters a match of n has, or with bytes set the least and the most
// bytes of its UTF-8 form. bounded is false when a match can be of any length.
func lenRange(n *syntax.Regexp, bytes bool) (lo, hi int, bounded bool) {
	switch n.Op {
	case syntax.OpLiteral:
		for _, c := range n.Rune {
			w := 1
			if bytes {
				w = utf8.RuneLen(c)
			}
			lo, hi = lo+w, hi+w
		}
		return lo, hi, true
	case syntax.OpCharClass:
		if !bytes || len(n.Rune) == 0 {
			return 1, 1, true
		}
		return utf8.RuneLen(n.Rune[0]), utf8.RuneLen(n.Rune[len(n.Rune)-1]), true
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		if bytes {
			return 1, utf8.UTFMax, true
		}
		return 1, 1, true
	case syntax.OpCapture:
		return lenRange(n.Sub[0], bytes)
	case syntax.OpQuest:
		_, h, b := lenRange(n.Sub[0], bytes)
		return 0, h, b
	case syntax.OpRepeat:
		l, h, b := lenRange(n.Sub[0], bytes)
		if n.Max < 0 {
			return l * n.Min, 0, false
		}
		return l * n.Min, h * n.Max, b
	case syntax.OpConcat:
		bounded = true
		for _, s := range n.Sub {
			l, h, b := lenRange(s, bytes)
			lo, hi, bounded = lo+l, hi+h, bounded && b
		}
		return lo, hi, bounded
	case syntax.OpAlternate:
		bounded = true
		for i, s := range n.Sub {
			l, h, b := lenRange(s, bytes)
			if i == 0 || l < lo {
				lo = l
			}
			hi, bounded = max(hi, h), bounded && b
		}
		return lo, hi, bounded
	case syntax.OpBeginText, syntax.OpEndText, syntax.OpBeginLine, syntax.OpEndLine,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary, syntax.OpEmptyMatch:
		return 0, 0, true
	}
	return 0, 0, false // OpStar, OpPlus, OpNoMatch
}

// anchors spells out the first p characters of every match of n in lower case, or returns nil when there are
// more than maxAnchors of them or a character is not ASCII.
func anchors(n *syntax.Regexp, p int) []string {
	out, ok := spell([]*syntax.Regexp{n}, p)
	if !ok {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// spell returns the texts of the first need characters of the sequence seq, in lower case.
func spell(seq []*syntax.Regexp, need int) ([]string, bool) {
	if need == 0 {
		return []string{""}, true
	}
	if len(seq) == 0 {
		return nil, false
	}
	s, rest := seq[0], seq[1:]
	// then joins each of heads to each text of the next need-k characters after s.
	then := func(heads []string, k int, after []*syntax.Regexp) ([]string, bool) {
		tails, ok := spell(after, need-k)
		if !ok || len(heads)*len(tails) > maxAnchors {
			return nil, false
		}
		var out []string
		for _, h := range heads {
			for _, t := range tails {
				out = append(out, h+t)
			}
		}
		return out, true
	}
	switch s.Op {
	case syntax.OpLiteral:
		k := min(len(s.Rune), need)
		var b strings.Builder
		for _, c := range s.Rune[:k] {
			if c > unicode.MaxASCII {
				return nil, false
			}
			b.WriteRune(unicode.ToLower(c))
		}
		if k < len(s.Rune) {
			return []string{b.String()}, true
		}
		return then([]string{b.String()}, k, rest)
	case syntax.OpCharClass:
		var heads []string
		for i := 0; i+1 < len(s.Rune); i += 2 {
			for c := s.Rune[i]; c <= s.Rune[i+1]; c++ {
				if c > unicode.MaxASCII || len(heads) >= maxAnchors {
					return nil, false
				}
				heads = append(heads, string(unicode.ToLower(c)))
			}
		}
		return then(heads, 1, rest)
	case syntax.OpCapture, syntax.OpConcat:
		return spell(append(slices.Clone(s.Sub), rest...), need)
	case syntax.OpRepeat:
		next := make([]*syntax.Regexp, 0, s.Min+len(rest))
		for range s.Min {
			next = append(next, s.Sub[0])
		}
		if s.Max == s.Min {
			next = append(next, rest...)
		}
		return spell(next, need)
	case syntax.OpAlternate:
		var out []string
		for _, br := range s.Sub {
			o, ok := spell(append([]*syntax.Regexp{br}, rest...), need)
			if !ok || len(out)+len(o) > maxAnchors {
				return nil, false
			}
			out = append(out, o...)
		}
		return out, true
	}
	if isAssertion(s) {
		return spell(rest, need)
	}
	return nil, false
}

// literalPrefix returns how many leading characters of every match of n are fixed: a literal,
// or a class of at most four characters (the parser turns ghu|ghs into gh[su]).
func literalPrefix(n *syntax.Regexp) int {
	switch n.Op {
	case syntax.OpLiteral:
		return len(n.Rune)
	case syntax.OpCharClass:
		w := 0
		for i := 0; i+1 < len(n.Rune); i += 2 {
			w += int(n.Rune[i+1]-n.Rune[i]) + 1
		}
		if w <= 4 {
			return 1
		}
		return 0
	case syntax.OpCapture:
		return literalPrefix(n.Sub[0])
	case syntax.OpConcat:
		t := 0
		for _, s := range n.Sub {
			if isAssertion(s) {
				continue
			}
			p := literalPrefix(s)
			t += p
			if l, ok := fixedLen(s); !ok || p < l {
				return t
			}
		}
		return t
	case syntax.OpAlternate:
		least := -1
		for _, s := range n.Sub {
			if p := literalPrefix(s); least < 0 || p < least {
				least = p
			}
		}
		return least
	}
	return 0
}

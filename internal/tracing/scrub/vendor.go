// SPDX-License-Identifier: Apache-2.0

package scrub

import (
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/stateracloud/koinon/internal/tracing/scrub/gitleaksrules"
)

// Vendor credential shapes for the MCP path (ADR 0091, amendment 2026-12-13). koinon-gateway masks them in tool
// results and the leak guard refuses a call out of the org whose arguments hold one. The set is the rules of the
// pinned gitleaks set that the trace scrubber applies too, chosen by one criterion: the rule's whole expression
// starts with a literal vendor prefix of at least three characters, then a body of one fixed length of at least
// eight characters or of a bounded range of lengths of at least sixteen (gitleaksrules.Rule.VendorShape). That
// leaves out the generic rule, every rule that finds a key by a key name or keyword before it, and every rule with
// an open body. The rules that need their entropy floor to tell a key from text (gitleaksKeepFloor) and the rules
// whose prefix is not a vendor marker (vendorWeakPrefix) are left out too, and the others are applied with no
// floor: a match is that vendor's key format. The rules' own allowlists and the global allowlists still apply. The
// trace scrubber's own shapes (ownedShapes) are not in the set.
//
// Cost. A rule runs only when one of its keywords is in the text, as in the trace scrubber. Then it does not scan
// the whole text: every match starts with the rule's vendor prefix, so the rule is tried only where the prefix
// occurs, on the bytes its longest match can span. A rule whose prefixes cannot be spelled out, or whose match has
// no upper bound, scans the whole text. The tries are counted: a text that needs more work than [VendorBudget] is
// not checked, and the caller fails closed.
//
// A bump of the pinned gitleaks set changes the set; TestVendorShapeRules lists it, so the bump shows the change.

// vendorWeakPrefix lists the rules of the vendor shape that the check leaves out: their prefix is not a vendor
// marker.
var vendorWeakPrefix = map[string]struct{}{
	"octopus-deploy-api-key":          {}, // the prefix API- is an ordinary word
	"clickhouse-cloud-api-secret-key": {}, // the prefix 4b1d is four hex digits, which any hex or alphanumeric ID can start with
	// The prefix eyJrIjoi is the base64 of {"k":" : any base64 of a JSON object whose first key is k starts with it.
	"grafana-api-key": {},
	// The prefix api_org_ starts ordinary identifiers, and the body is 34 letters: a long snake_case name has the
	// shape.
	"huggingface-organization-api-token": {},
}

type vendorSet struct {
	g      *glSet
	ids    []string // sorted
	maxLen int      // the longest secret
	// Per rule of g (the anchor matcher's rules are the indices of g.rules): plen is the length of the rule's
	// prefixes, span the bytes from the start of a match to one byte past its longest end, and at and after the
	// rule anchored at the start of a text and after its first byte, which gives the context of a word boundary.
	// prog is the number of instructions of after's program, and window is set for a rule whose program is small
	// enough for the backtracking engine, which clears a bit per instruction and byte of the whole window it is
	// given; the other rules run on the NFA, which stops at the first byte that no match of the rule holds (bytes).
	// wordStart is set when the rule starts with a word boundary, so a prefix after a word character cannot start
	// a match.
	anchors   *kwMatcher
	plen      []int
	span      []int
	prog      []int
	window    []bool
	bytes     []byteSet
	wordStart []bool
	at, after []*regexp.Regexp
	full      []int            // rules that scan the whole text
	ctx       []*regexp.Regexp // per rule that scans the whole text: its expression after any one character
}

var (
	vendorOnce sync.Once
	vendorAll  *vendorSet
)

func vendorShapes() *vendorSet {
	vendorOnce.Do(func() {
		set, err := gitleaksrules.Load()
		if err != nil {
			panic(err) // the embedded file is checked by a test
		}
		v := &vendorSet{}
		var shapes []gitleaksrules.Vendor
		v.g = compileRules(set, func(r gitleaksrules.Rule) (float64, bool) {
			if _, ok := gitleaksKeepFloor[r.ID]; ok {
				return 0, false
			}
			if _, ok := gitleaksExcluded[r.ID]; ok {
				return 0, false
			}
			if _, ok := vendorWeakPrefix[r.ID]; ok {
				return 0, false
			}
			sh, ok := r.VendorShape()
			if !ok {
				return 0, false
			}
			v.maxLen = max(v.maxLen, sh.SecretMax)
			v.ids = append(v.ids, r.ID)
			shapes = append(shapes, sh)
			return 0, true
		})
		if len(shapes) != len(v.g.rules) {
			panic("scrub: a vendor shape rule did not compile") // TestVendorShapeRules checks every rule compiles
		}
		kws := make([][]string, len(shapes))
		v.plen, v.span, v.prog = make([]int, len(shapes)), make([]int, len(shapes)), make([]int, len(shapes))
		v.window, v.bytes = make([]bool, len(shapes)), make([]byteSet, len(shapes))
		v.wordStart = make([]bool, len(shapes))
		v.at, v.after = make([]*regexp.Regexp, len(shapes)), make([]*regexp.Regexp, len(shapes))
		v.ctx = make([]*regexp.Regexp, len(shapes))
		for i, sh := range shapes {
			if sh.Anchors == nil || sh.MatchMax == 0 {
				v.full = append(v.full, i)
				v.ctx[i] = contextExpr(v.g.rules[i].re)
				continue
			}
			expr := v.g.rules[i].re.String()
			v.at[i] = regexp.MustCompile(`\A(?:` + expr + `)`)
			v.after[i] = regexp.MustCompile(`\A(?s:.)(?:` + expr + `)`)
			kws[i] = sh.Anchors
			v.plen[i] = len(sh.Anchors[0])
			v.span[i] = sh.MatchMax + 1
			v.prog[i] = progLen(v.after[i].String())
			v.window[i] = v.prog[i] <= maxBacktrackProg
			v.bytes[i] = bytesOf(expr)
			v.wordStart[i] = sh.WordStart
		}
		v.anchors = newKwMatcher(kws)
		slices.Sort(v.ids)
		vendorAll = v
	})
	return vendorAll
}

// progLen is the number of instructions of the program of expr, which must compile.
func progLen(expr string) int {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		panic(err)
	}
	p, err := syntax.Compile(re.Simplify())
	if err != nil {
		panic(err)
	}
	return len(p.Inst)
}

// maxBacktrackProg is the largest program the regexp package runs on its backtracking engine (regexp/backtrack.go).
const maxBacktrackProg = 500

// byteSet is a set of bytes.
type byteSet [4]uint64

func (b *byteSet) has(c byte) bool { return b[c/64]&(1<<(c%64)) != 0 }

func (b *byteSet) add(lo, hi rune) {
	for c := lo; c <= min(hi, unicode.MaxASCII); c++ {
		b[c/64] |= 1 << (c % 64)
	}
	if hi > unicode.MaxASCII {
		for c := 0x80; c <= 0xff; c++ { // any byte of the UTF-8 form of a rune past ASCII
			b[c/64] |= 1 << (c % 64)
		}
	}
}

// bytesOf returns the bytes that a match of expr, which must compile, can hold.
func bytesOf(expr string) byteSet {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		panic(err)
	}
	var b byteSet
	var walk func(n *syntax.Regexp)
	walk = func(n *syntax.Regexp) {
		switch n.Op {
		case syntax.OpLiteral:
			for _, c := range n.Rune {
				b.add(c, c)
				if n.Flags&syntax.FoldCase != 0 {
					for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
						b.add(f, f)
					}
				}
			}
		case syntax.OpCharClass:
			for i := 0; i+1 < len(n.Rune); i += 2 {
				b.add(n.Rune[i], n.Rune[i+1])
			}
		case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
			b.add(0, unicode.MaxRune)
		}
		for _, s := range n.Sub {
			walk(s)
		}
	}
	walk(re)
	return b
}

// tryCost is the work of the try of rule i at start on in[start:to]: the bytes the engine reads, times the
// instructions of the rule's program, over 64. The backtracking engine is charged the whole window (it clears its
// state for all of it); the NFA reads up to the first byte no match of the rule holds, and that byte.
func (v *vendorSet) tryCost(i int, in string, start, to int) int {
	end := to
	if !v.window[i] {
		k := start
		for k < to && v.bytes[i].has(in[k]) {
			k++
		}
		end = min(to, k+1)
	}
	return max(1, (end-start)*v.prog[i]/64)
}

// VendorShapeRules returns the IDs of the gitleaks rules of the vendor shape check, sorted.
func VendorShapeRules() []string { return slices.Clone(vendorShapes().ids) }

// VendorShapeMaxLen is the length of the longest key the vendor shape check finds. A text cut before the check
// can hold the start of a key in its last VendorShapeMaxLen bytes only.
func VendorShapeMaxLen() int { return vendorShapes().maxLen }

// VendorBudget is the work the vendor shape check may do on a text of n bytes. A try costs the bytes the regular
// expression engine reads from the prefix (at most to one byte past the longest match of its rule), times the
// instructions of the rule's program, over 64: a bound on the work of the engine (tryCost). A match costs
// vendorMatchCost more, for the allowlists. The budget is eight times the text, and at least 1 Mi.
// Ordinary text, code and JSON need a small part of it.
func VendorBudget(n int) int { return max(8*n, 1<<20) }

// eachVendorMatch calls f with each match of the vendor shape check in in, in no fixed order, until f returns
// false. It returns false when in needs more tries than [VendorBudget]: then in is not fully checked.
//
// A text that holds a backslash is read twice: as it is, and as a copy of the same length with each escape blanked
// (escapeBlanked), so a key next to an escape in JSON text is read with a boundary on each side. A key body holds
// no backslash, so a match in the copy is at the same bytes of in. Both reads share the one budget, and f gets the
// matches of both, so a span can come twice.
func eachVendorMatch(in string, f func(r *glRule, sp span) bool) bool {
	stopped := false
	g := func(r *glRule, sp span) bool {
		if !f(r, sp) {
			stopped = true
			return false
		}
		return true
	}
	budget := VendorBudget(len(in))
	used, ok := vendorTries(in, budget, g)
	if !ok || stopped {
		return ok
	}
	if blanked, esc := escapeBlanked(in); esc {
		_, ok = vendorTries(blanked, budget-used, g)
	}
	return ok
}

// escapeBlanked returns in with each escape replaced by spaces of the same length, and whether in held a
// backslash: a backslash and the byte after it, or a \u escape with its four hex digits. An escaped backslash is one
// escape, so the byte after it is kept.
func escapeBlanked(in string) (string, bool) {
	i := strings.IndexByte(in, '\\')
	if i < 0 {
		return in, false
	}
	b := []byte(in)
	for ; i < len(b); i++ {
		if b[i] != '\\' {
			continue
		}
		n := 2
		if i+6 <= len(b) && b[i+1] == 'u' && isHex(b[i+2]) && isHex(b[i+3]) && isHex(b[i+4]) && isHex(b[i+5]) {
			n = 6
		}
		end := min(len(b), i+n)
		for k := i; k < end; k++ {
			b[k] = ' '
		}
		i = end - 1
	}
	return string(b), true
}

// vendorTries is eachVendorMatch with the budget given; it also returns the work the tries took.
func vendorTries(in string, budget int, f func(r *glRule, sp span) bool) (used int, ok bool) {
	limit := budget
	v := vendorShapes()
	g := v.g
	var small [8]uint64
	cand := g.kw.scan(in, small[:0])
	has := func(i int) bool { return cand[i/64]&(1<<(i%64)) != 0 }
	if !slices.ContainsFunc(cand, func(w uint64) bool { return w != 0 }) {
		return 0, true
	}
	// Rules that scan the whole text. The pinned set has none (TestVendorShapeRules); this path is not budgeted.
	for _, i := range v.full {
		if !has(i) {
			continue
		}
		r := &g.rules[i]
		if !r.eachSpan(g, v.ctx[i], in, func(sp span) bool { return f(r, sp) }) {
			return 0, true
		}
	}
	// The other rules: a try where a prefix starts, anchored there, with the byte before it as the context of a
	// word boundary, on the bytes up to one past the longest match (the context of the end assertion). The tries
	// of a rule go left to right and the next one starts where eachSpan's next search starts: so they find the
	// matches eachSpan finds. Every match starts with a prefix, so the first try that matches at or after that
	// point is at the leftmost match there, and an anchored match at a start is the match a search finds there.
	next := make([]int, len(g.rules)) // per rule: where its next search starts (resume); a prefix before it is skipped
	ok = true
	v.anchors.each(in, func(end int, rules []int32) bool {
		for _, ri := range rules {
			i := int(ri)
			start := end + 1 - v.plen[i]
			if !has(i) || start < next[i] || v.wordStart[i] && start > 0 && isWord(in[start-1]) && isWord(in[start]) {
				continue
			}
			to := min(len(in), start+v.span[i])
			if budget -= v.tryCost(i, in, start, to); budget < 0 {
				ok = false
				return false
			}
			var m []int
			if start == 0 {
				m = v.at[i].FindStringSubmatchIndex(in[:to])
			} else if m = v.after[i].FindStringSubmatchIndex(in[start-1 : to]); m != nil {
				for k := range m {
					if m[k] >= 0 {
						m[k] += start - 1
					}
				}
				m[0] = start
			}
			if m == nil {
				continue
			}
			if budget -= vendorMatchCost; budget < 0 {
				ok = false
				return false
			}
			r := &g.rules[i]
			sp, found := r.span(g, in, m)
			next[i] = resume(m, sp, found)
			if found && !f(r, sp) {
				return false
			}
		}
		return true
	})
	return limit - budget, ok
}

// resume returns where the search for the next match of a rule starts after the match m: at the end of its secret
// span, or at the end of the match when the rule dropped the secret. The end of a match can hold the byte after a
// key (two for \\[nr]), and the next key can start there.
func resume(m []int, sp span, found bool) int {
	if found {
		return sp.end
	}
	return m[1]
}

// contextExpr returns re's expression after any one character: a search from a point with this expression, on the
// text from the byte before the point, gives that byte as the context of the expression's start.
func contextExpr(re *regexp.Regexp) *regexp.Regexp {
	return regexp.MustCompile(`(?s:.)(?:` + re.String() + `)`)
}

// eachSpan calls f with each span of r in in, left to right, until f returns false; it returns false then. A
// search starts at resume of the last match, with the byte before it as the context of the expression's start
// (ctx is contextExpr(r.re)): a search for the leftmost match of r at or after that point.
func (r *glRule) eachSpan(g *glSet, ctx *regexp.Regexp, in string, f func(span) bool) bool {
	for from := 0; from < len(in); {
		var m []int
		if from == 0 {
			m = r.re.FindStringSubmatchIndex(in)
		} else if m = ctx.FindStringSubmatchIndex(in[from-1:]); m != nil {
			_, w := utf8.DecodeRuneInString(in[from-1+m[0]:])
			for k := range m {
				if m[k] >= 0 {
					m[k] += from - 1
				}
			}
			m[0] += w // the context character is not part of the match
		}
		if m == nil {
			return true
		}
		sp, found := r.span(g, in, m)
		if found && !f(sp) {
			return false
		}
		next := resume(m, sp, found)
		if next <= from { // an empty match that was dropped: step past one character
			_, w := utf8.DecodeRuneInString(in[from:])
			next = from + w
		}
		from = next
	}
	return true
}

// vendorMatchCost is the work of a match on top of its try: the rule's allowlists and the global allowlists.
const vendorMatchCost = 256

// isWord reports whether b is a word character of a word boundary: an ASCII letter, digit or underscore.
func isWord(b byte) bool {
	return b == '_' || '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

// HasVendorKeyword reports whether in holds a keyword of a rule of the vendor shape check. A text without one has
// no match: a caller can skip the work of reading a structure apart.
func HasVendorKeyword(in string) bool {
	var small [8]uint64
	return slices.ContainsFunc(vendorShapes().g.kw.scan(in, small[:0]), func(w uint64) bool { return w != 0 })
}

// FindVendorShape returns the ID of a gitleaks rule of the vendor shape check that matches in, or "" when none
// does. It never returns the match. ok is false when in needs more tries than [VendorBudget]: in is not fully
// checked, and the caller fails closed.
func FindVendorShape(in string) (id string, ok bool) {
	if in == "" {
		return "", true
	}
	ok = eachVendorMatch(in, func(r *glRule, _ span) bool {
		id = r.id
		return false
	})
	return id, ok
}

// MaskVendorShapes returns in with each vendor credential shape replaced by [Replacement]([KindAPIKey]), the mask
// the trace scrubber uses for a vendor key. A text with no match is returned as it is. ok is false when in needs
// more tries than [VendorBudget]: in is not fully checked, and the caller fails closed.
func MaskVendorShapes(in string) (string, bool) {
	if in == "" {
		return in, true
	}
	var spans []span
	if !eachVendorMatch(in, func(_ *glRule, sp span) bool {
		spans = append(spans, sp)
		return true
	}) {
		return "", false
	}
	if len(spans) == 0 {
		return in, true
	}
	return (&Scrubber{}).apply(in, spans), true
}

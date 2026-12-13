// SPDX-License-Identifier: Apache-2.0

package scrub

import (
	"regexp"
	"slices"
	"sync"

	"github.com/stateracloud/koinon/internal/tracing/scrub/gitleaksrules"
)

// GitleaksSkipped lists the gitleaks rules that did not compile; a test requires none.
func GitleaksSkipped() []string { return gitleaks().skipped }

// GitleaksExcluded is the set of gitleaks rules the scrubber does not apply.
func GitleaksExcluded() map[string]string { return gitleaksExcluded }

// GitleaksMatches returns the IDs of the gitleaks rules that match in alone (the rule's keywords
// must occur, as in gitleaks), and the IDs of rules whose expression matches although the keyword
// pre-filter skipped them. A rule with a loose expression and a keyword (sourcegraph's 40 hex
// digits) is in the second list for text without the keyword; that is gitleaks' own behaviour.
func GitleaksMatches(in string) (ids, skipped []string) {
	g := gitleaks()
	var small [8]uint64
	cand := g.kw.scan(in, small[:0])
	for i := range g.rules {
		if len(g.rules[i].find(g, in, nil)) == 0 {
			continue
		}
		if cand[i/64]&(1<<(i%64)) == 0 {
			skipped = append(skipped, g.rules[i].id)
		} else {
			ids = append(ids, g.rules[i].id)
		}
	}
	return ids, skipped
}

// GitleaksPrefilterSkips reports whether rule id matches in on its own although the keyword
// pre-filter would skip it.
func GitleaksPrefilterSkips(id, in string) bool {
	g := gitleaks()
	var small [8]uint64
	cand := g.kw.scan(in, small[:0])
	for i := range g.rules {
		if g.rules[i].id == id {
			return cand[i/64]&(1<<(i%64)) == 0 && len(g.rules[i].find(g, in, nil)) > 0
		}
	}
	return false
}

// Counting returns a copy of s that adds the length of every text its detectors read to *n, so a
// test can bound the work a scrub does without timing it.
func Counting(s *Scrubber, n *int) *Scrubber {
	c := *s
	c.work = func(l int) { *n += l }
	return &c
}

// GitleaksKeepFloor is the set of fixed-shape gitleaks rules the scrubber applies with their entropy floor.
func GitleaksKeepFloor() map[string]struct{} { return gitleaksKeepFloor }

// GitleaksNoFloor is the set of gitleaks rules the scrubber applies without their entropy floor.
func GitleaksNoFloor() map[string]struct{} { return gitleaksNoFloor }

// OwnedShape describes one hand-matched credential shape for the test that checks the table.
type OwnedShape struct{ Name, Prefix, Reason string }

// OwnedShapes lists the shapes the scrubber matches itself.
func OwnedShapes() []OwnedShape {
	out := make([]OwnedShape, len(ownedShapes))
	for i, o := range ownedShapes {
		out[i] = OwnedShape{o.name, o.prefix, o.reason}
	}
	return out
}

// VendorWeakPrefix is the set of vendor shape rules the MCP path's check leaves out for a weak prefix.
func VendorWeakPrefix() map[string]struct{} { return vendorWeakPrefix }

// VendorFullScan masks the vendor shapes of in as each rule's search of the whole text finds them, with no prefix
// tries and no budget, in in and in its copy with the escapes blanked: the reference the check's tries must agree
// with. A rule's matches are found by eachSpan: each search starts at resume of the last match.
func VendorFullScan(in string) string {
	v := vendorShapes()
	ctx := vendorContextExprs()
	var spans []span
	reads := []string{in}
	if blanked, esc := escapeBlanked(in); esc {
		reads = append(reads, blanked)
	}
	for _, r := range reads {
		var small [8]uint64
		cand := v.g.kw.scan(r, small[:0])
		for i := range v.g.rules {
			if cand[i/64]&(1<<(i%64)) != 0 {
				v.g.rules[i].eachSpan(v.g, ctx[i], r, func(sp span) bool {
					spans = append(spans, sp)
					return true
				})
			}
		}
	}
	if len(spans) == 0 {
		return in
	}
	return (&Scrubber{}).apply(in, spans)
}

var vendorContextExprs = sync.OnceValue(func() []*regexp.Regexp {
	v := vendorShapes()
	out := make([]*regexp.Regexp, len(v.g.rules))
	for i := range v.g.rules {
		out[i] = contextExpr(v.g.rules[i].re)
	}
	return out
})

// VendorFullScanRules lists the rules of the vendor shape check that scan the whole text.
func VendorFullScanRules() []string {
	v := vendorShapes()
	out := make([]string, 0, len(v.full))
	for _, i := range v.full {
		out = append(out, v.g.rules[i].id)
	}
	return out
}

// VendorWork returns the work the vendor shape check does on in with no budget, in the units of [VendorBudget]:
// both reads of eachVendorMatch.
func VendorWork(in string) int {
	all := func(*glRule, span) bool { return true }
	used, _ := vendorTries(in, 1<<62, all)
	if blanked, esc := escapeBlanked(in); esc {
		more, _ := vendorTries(blanked, 1<<62, all)
		used += more
	}
	return used
}

// VendorAnchors returns the first prefix of each rule of the vendor shape check that has prefixes.
func VendorAnchors() map[string]string {
	v := vendorShapes()
	set, _ := gitleaksrules.Load()
	out := map[string]string{}
	for _, r := range set.Rules {
		if i := slices.Index(v.ids, r.ID); i >= 0 {
			if sh, ok := r.VendorShape(); ok && sh.Anchors != nil {
				out[r.ID] = sh.Anchors[0]
			}
		}
	}
	return out
}

// GitleaksKeyGroupRules lists the rules of the pinned set whose expression gets a group around the key, before a
// delimiter at its end (keyGroup).
func GitleaksKeyGroupRules() []string {
	set, _ := gitleaksrules.Load()
	var out []string
	for _, r := range set.Rules {
		if _, ok := keyGroup(r.Regex); ok {
			out = append(out, r.ID)
		}
	}
	return out
}

// KeyGroup is keyGroup for tests: the expression with a group around the key before a trailing delimiter.
func KeyGroup(expr string) (string, bool) { return keyGroup(expr) }

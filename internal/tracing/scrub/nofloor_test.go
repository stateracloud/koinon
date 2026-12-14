// SPDX-License-Identifier: Apache-2.0

package scrub_test

import (
	"sort"
	"strings"
	"testing"

	"github.com/stateracloud/koinon/internal/tracing/scrub"
	"github.com/stateracloud/koinon/internal/tracing/scrub/gitleaksrules"
)

// TestNoFloorRulesAreFixedVendorShapes keeps the list of rules applied without an entropy floor
// in step with the pinned gitleaks set: it fails when a bump renames or drops a listed rule, takes
// its floor away, or changes its expression so the secret is no longer a fixed vendor shape, and
// when a bump adds a fixed-shape rule with a floor that is not listed (review it, then list it).
func TestNoFloorRulesAreFixedVendorShapes(t *testing.T) {
	set, err := gitleaksrules.Load()
	if err != nil {
		t.Fatal(err)
	}
	listed := scrub.GitleaksNoFloor()
	keepFloor := scrub.GitleaksKeepFloor()
	byID := map[string]gitleaksrules.Rule{}
	for _, r := range set.Rules {
		byID[r.ID] = r
	}
	check := func(id string) {
		r, ok := byID[id]
		switch {
		case !ok:
			t.Errorf("%s: listed but not in gitleaks %s: renamed or dropped", id, set.Version)
		case r.Entropy == 0:
			t.Errorf("%s: has no entropy floor in gitleaks %s: remove it from its list", id, set.Version)
		case !r.FixedVendorShape():
			t.Errorf("%s: no longer a fixed vendor prefix with a fixed-length body: %s", id, r.Regex)
		}
	}
	for id := range listed {
		check(id)
	}
	for id := range keepFloor {
		if _, ok := listed[id]; ok {
			t.Errorf("%s: both listed without a floor and in keepFloor", id)
		}
		check(id) // a stale keepFloor entry fails like a stale list entry
	}
	var missing []string
	for _, r := range set.Rules {
		if _, ok := listed[r.ID]; ok || r.Entropy == 0 || !r.FixedVendorShape() {
			continue
		}
		if _, ok := scrub.GitleaksExcluded()[r.ID]; ok {
			continue
		}
		if _, ok := keepFloor[r.ID]; ok {
			continue
		}
		missing = append(missing, r.ID)
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("fixed vendor shapes with an entropy floor that are not listed: %s", strings.Join(missing, ", "))
	}
}

// TestFixedVendorShapesBelowTheFloor: a key of a fixed vendor shape whose characters repeat
// enough to fall under the rule's entropy floor is still a key in a trace. FuzzAlwaysShapesNeverSurvive
// found an AWS key ID of that kind.
func TestFixedVendorShapesBelowTheFloor(t *testing.T) {
	s := scrub.New(scrub.Config{Level: scrub.LevelFull})
	for name, key := range map[string]string{
		"aws key id, two letters": "AKIA" + strings.Repeat("QZ", 8),
		// Issue 677: a plain test run once drew this ID, with many repeats, and it survived.
		// Decision: the scrubber keeps no entropy floor for the AWS key ID shape.
		"aws key id, issue 677":  "AKIAUAAA22VFXVVVRV2J",
		"aws key id, one letter": "AKIA" + strings.Repeat("Q", 16),
		"github pat":             "ghp_" + strings.Repeat("ab", 18),
		"github app":             "ghs_" + strings.Repeat("z", 36),
		"gitlab pat":             "glpat-" + strings.Repeat("x", 20),
		"npm":                    "npm_" + strings.Repeat("a", 36),
	} {
		for _, in := range []string{key, "id " + key + " ok", `{"k":"` + key + `"}`, "x/" + key} {
			if out := s.Text(in); strings.Contains(out, key) {
				t.Errorf("%s: survived in %q: %q", name, in, out)
			}
		}
	}
}

// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestGhcrprune(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "ghcrprune")
}

var now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

// dg is a fake, low-entropy digest: sha256 and the number n in hex.
func dg(n int) string { return fmt.Sprintf("sha256:%064x", n) }

// cosignTag is the cosign tag of digest d with suffix sfx (".sig", ".att", ".sbom" or "").
func cosignTag(d, sfx string) string { return "sha256-" + d[len("sha256:"):] + sfx }

func days(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }

func ver(pkg string, n, age int, tags ...string) Version {
	return Version{Package: pkg, ID: int64(n), Digest: dg(n), Tags: tags, Created: days(age)}
}

// verdicts returns, per version id, "delete: <reason>" or "keep: <reason>".
func verdicts(in Input) map[int64]Decision {
	out := map[int64]Decision{}
	for _, d := range Plan(in) {
		out[d.ID] = d
	}
	return out
}

type want struct {
	id     int64
	delete bool
	reason string // a part of the reason
}

func expect(in Input, wants ...want) {
	got := verdicts(in)
	Expect(got).To(HaveLen(len(in.Versions)), "one decision per version")
	for _, w := range wants {
		d, ok := got[w.id]
		Expect(ok).To(BeTrue(), "version %d has a decision", w.id)
		Expect(d.Delete).To(Equal(w.delete), "version %d: %s", w.id, d.Reason)
		Expect(d.Reason).To(ContainSubstring(w.reason), "version %d", w.id)
	}
}

// fillers returns n untagged versions of pkg, ids from base up, younger than every version of
// a case, so that they take the "newest 10 untagged" places.
func fillers(pkg string, base, n int) []Version {
	var out []Version
	for i := range n {
		out = append(out, ver(pkg, base+i, 20))
	}
	return out
}

var _ = Describe("Plan", func() {
	It("keeps a final release tag and an rc tag however old", func() {
		expect(Input{Now: now, Versions: []Version{
			ver("api", 1, 400, "0.1.0"),
			ver("api", 2, 300, "0.1.0-rc.3"),
			ver("api", 3, 300, "v0.2.0-rc.1"),
		}}, want{1, false, "release tag 0.1.0"}, want{2, false, "release tag 0.1.0-rc.3"}, want{3, false, "release tag v0.2.0-rc.1"})
	})

	It("keeps the children of a kept rc index and the cosign artifacts and referrers of the rc and its children", func() {
		idx, amd, arm, att := dg(1), dg(2), dg(3), dg(4)
		vs := append(fillers("sandbox", 100, 10),
			ver("sandbox", 1, 200, "0.1.0-rc.2"),
			ver("sandbox", 2, 200), // linux/amd64 child, untagged
			ver("sandbox", 3, 200), // linux/arm64 child, untagged
			ver("sandbox", 4, 200), // BuildKit attestation manifest, a child of the index
			ver("sandbox", 5, 200, cosignTag(idx, ".sig")),
			ver("sandbox", 6, 200, cosignTag(idx, ".att")),
			ver("sandbox", 7, 200, cosignTag(idx, ".sbom")),
			ver("sandbox", 8, 200), // an OCI referrer: subject is the index
			ver("sandbox", 9, 200, cosignTag(amd, ".sig")),
			ver("sandbox", 10, 200, cosignTag(idx, "")), // the OCI referrers fallback tag
		)
		expect(Input{Now: now, Versions: vs, Manifests: map[Key]Manifest{
			{"sandbox", idx}:   {Children: []string{amd, arm, att}},
			{"sandbox", dg(8)}: {Subject: idx},
		}},
			want{1, false, "release tag"},
			want{2, false, "child manifest of kept index " + idx},
			want{3, false, "child manifest of kept index " + idx},
			want{4, false, "child manifest of kept index " + idx},
			want{5, false, "cosign artifact of kept " + idx},
			want{6, false, "cosign artifact of kept " + idx},
			want{7, false, "cosign artifact of kept " + idx},
			want{8, false, "referrer of kept " + idx},
			want{9, false, "cosign artifact of kept " + amd},
			want{10, false, "cosign artifact of kept " + idx},
		)
	})

	It("keeps a sandbox digest that a kept chart pins", func() {
		vs := append(fillers("sandbox-substrate", 100, 10), ver("sandbox-substrate", 1, 200), ver("sandbox-substrate", 2, 200))
		expect(Input{Now: now, Versions: vs, Pinned: map[string]bool{dg(1): true}},
			want{1, false, "a kept chart pins this digest"},
			want{2, true, "untagged, older than 14 days"})
	})

	It("keeps the newest 10 untagged versions and deletes the older ones past 14 days", func() {
		var vs []Version
		for i := 1; i <= 12; i++ {
			vs = append(vs, ver("api", i, 20+i)) // id 1 is the newest
		}
		expect(Input{Now: now, Versions: vs},
			want{1, false, "one of the newest 10 untagged"},
			want{10, false, "one of the newest 10 untagged"},
			want{11, true, "untagged, older than 14 days, and no kept version names it"},
			want{12, true, "untagged"})
	})

	It("keeps every version younger than 14 days, past the newest 10", func() {
		var vs []Version
		for i := 1; i <= 12; i++ {
			vs = append(vs, ver("api", i, i)) // 1 to 12 days old
		}
		expect(Input{Now: now, Versions: vs}, want{11, false, "younger than 14 days"}, want{12, false, "younger than 14 days"})
	})

	It("deletes an old untagged child of a deleted index, and keeps one that a kept index also names", func() {
		vs := append(fillers("api", 100, 10),
			ver("api", 1, 60, "dev-aaa"), // deleted dev index
			ver("api", 2, 60),            // its child only
			ver("api", 3, 60),            // shared with the release index
			ver("api", 4, 60, "0.1.0"),
		)
		for i := range 5 {
			vs = append(vs, ver("api", 200+i, 40, fmt.Sprintf("dev-new%d", i))) // the newest 5 dev tags
		}
		expect(Input{Now: now, Versions: vs, Manifests: map[Key]Manifest{
			{"api", dg(1)}: {Children: []string{dg(2), dg(3)}},
			{"api", dg(4)}: {Children: []string{dg(3)}},
		}},
			want{1, true, "dev, probe or go tag older than 30 days"},
			want{2, true, "untagged"},
			want{3, false, "child manifest of kept index " + dg(4)})
	})

	It("deletes dev, probe and go tags older than 30 days, except the newest 5, the young ones and those main references", func() {
		vs := []Version{
			ver("api", 1, 31, "dev-1"), ver("api", 2, 32, "probe-2"), ver("api", 3, 33, "go1.27.4-abcdef1"),
			ver("api", 4, 34, "dev-4"), ver("api", 5, 35, "dev-5"), // ids 1-5: the newest 5
			ver("api", 6, 40, "dev-6"),
			ver("api", 7, 41, "probe-7"),
			ver("api", 8, 42, "go1.26-0123456789abcdef"),
			ver("api", 9, 43, "dev-main"),
			ver("api", 10, 44, "go1.27.4-0123abcd-web-4567ef89"), // an e2e-toolchain-web tag
		}
		expect(Input{Now: now, Versions: vs, MainTags: map[string]bool{"dev-main": true}},
			want{1, false, "one of the newest 5"}, want{5, false, "one of the newest 5"},
			want{6, true, "older than 30 days"}, want{7, true, "older than 30 days"}, want{8, true, "older than 30 days"},
			want{10, true, "older than 30 days"},
			want{9, false, "main references tag dev-main"})
	})

	It("keeps a dev tag younger than 30 days past the newest 5", func() {
		var vs []Version
		for i := 1; i <= 6; i++ {
			vs = append(vs, ver("api", i, 15+i, fmt.Sprintf("dev-%d", i)))
		}
		expect(Input{Now: now, Versions: vs}, want{6, false, "younger than 30 days"})
	})

	It("keeps the sandbox build cache tags", func() {
		expect(Input{Now: now, Versions: []Version{ver("sandbox", 1, 300, "buildcache-amd64")}},
			want{1, false, "sandbox build cache tag buildcache-amd64"})
	})

	It("does not touch the packages that are pinned by digest", func() {
		var vs []Version
		for i, p := range []string{"harness-base", "harness-base-fetch", "base/distroless-static"} {
			vs = append(vs, fillers(p, 100*(i+1), 10)...)
			vs = append(vs, ver(p, i+1, 300), ver(p, 10+i, 300, "dev-old"))
		}
		expect(Input{Now: now, Versions: vs},
			want{1, false, "pinned by digest"}, want{2, false, "pinned by digest"}, want{3, false, "pinned by digest"},
			want{10, false, "pinned by digest"})
	})

	It("keeps an old cosign artifact whose subject is deleted or gone: no delete line names it", func() {
		vs := append(fillers("api", 100, 10),
			ver("api", 1, 60), // old untagged, deleted
			ver("api", 2, 60, cosignTag(dg(1), ".sig")),
			ver("api", 3, 60, cosignTag(dg(99), ".att")), // subject not in the package
		)
		expect(Input{Now: now, Versions: vs},
			want{1, true, "untagged"},
			want{2, false, "cosign artifact of a version that is not kept; the rule names no delete for it"},
			want{3, false, "cosign artifact of a version that is not kept; the rule names no delete for it"})
	})

	It("keeps a tag that no delete line names", func() {
		expect(Input{Now: now, Versions: []Version{ver("api", 1, 300, "latest"), ver("api", 2, 300, "dev-x", "main")}},
			want{1, false, "tag latest is not named by a delete line"},
			want{2, false, "tag main is not named by a delete line"})
	})
})

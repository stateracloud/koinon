// SPDX-License-Identifier: Apache-2.0

package scrub_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stateracloud/koinon/internal/tracing/scrub"
	"github.com/stateracloud/koinon/internal/tracing/scrub/gitleaksrules"
)

// chatJSON builds a gen_ai.input.messages-shaped value of about size bytes: prose with the odd
// email, path, hash and URL, as a coding agent's context looks.
func chatJSON(size int) []byte {
	para := "Please look at internal/tracing/scrub/scrub.go (commit 3f2b8c1e9a4d4e7b8c215d6f7a8b9c0d1e2f3a4b) " +
		"and fix the failing test; see https://example.com/search?q=go+test&page=2 and mail jane.doe@example.com. " +
		"The run took 1234 ms and used 56789 tokens at $0.0123. "
	var msgs []map[string]any
	total := 0
	for i := 0; total < size; i++ {
		text := strings.Repeat(para, 3)
		msgs = append(msgs, map[string]any{"role": []string{"user", "assistant", "tool"}[i%3], "content": fmt.Sprintf("%d: %s", i, text)})
		total += len(text) + 40
	}
	b, _ := json.Marshal(msgs)
	return b
}

func benchSecrets() *scrub.Secrets {
	var v []string
	for i := 0; i < 50; i++ {
		v = append(v, fmt.Sprintf("koinon_test_not-a-real-secret-%02d", i))
	}
	return scrub.NewSecrets(v...)
}

func BenchmarkJSON16KiB(b *testing.B) {
	in := chatJSON(16 << 10)
	for _, lvl := range []scrub.Level{scrub.LevelFull, scrub.LevelRedacted} {
		b.Run(lvl.String(), func(b *testing.B) {
			s := scrub.New(scrub.Config{Level: lvl, Secrets: benchSecrets()})
			b.SetBytes(int64(len(in)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := s.JSON(in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkContent16KiB(b *testing.B) {
	in := string(chatJSON(64 << 10)) // scrub, then cut to the default limit
	s := scrub.New(scrub.Config{Level: scrub.LevelRedacted, Secrets: benchSecrets()})
	b.SetBytes(int64(len(in)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		s.Content(in, 0)
	}
}

func BenchmarkTextShortAttribute(b *testing.B) {
	s := scrub.New(scrub.Config{Level: scrub.LevelRedacted, Secrets: benchSecrets()})
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		s.Text("gen_ai.request.model")
	}
}

func BenchmarkTruncateJSON16KiB(b *testing.B) {
	in := chatJSON(64 << 10)
	b.SetBytes(int64(len(in)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, _, err := scrub.TruncateJSON(in, 0); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkVendorShapes1MiB is the cost of the MCP path's vendor shape check on a 1 MiB text (ADR 0091, amendment
// 2026-12-13): prose with no vendor keyword; prose with the keywords of a few rules; a key every 4 KiB; every
// keyword of every rule of the check, packed; and vendor prefixes packed so that each try reads the longest match
// of its rule, which goes over the budget: the work stops at the budget.
func BenchmarkVendorShapes1MiB(b *testing.B) {
	const size = 1 << 20
	set, err := gitleaksrules.Load()
	if err != nil {
		b.Fatal(err)
	}
	var all strings.Builder
	for _, r := range set.Rules {
		if slices.Contains(scrub.VendorShapeRules(), r.ID) {
			for _, k := range r.Keywords {
				all.WriteString(k + " ")
			}
		}
	}
	prose := string(chatJSON(size))
	keywords := strings.Repeat("ghp_ glpat- npm_ AKIA hf_ sk-ant- dop_v1_ xoxe- lin_api_ "+strings.Repeat("x", 4000), size/4060)
	keys := strings.Repeat(strings.Repeat("y", 4000)+" ghp_"+strings.Repeat("ab", 18)+"\n", size/4042)
	packed := strings.Repeat(all.String(), size/all.Len())
	tries := strings.Repeat("glpat-", size/6)
	for _, c := range []struct{ name, in string }{
		{"prose", prose}, {"keywords", keywords}, {"keys", keys}, {"packed", packed}, {"overbudget", tries},
	} {
		b.Run("mask/"+c.name, func(b *testing.B) {
			b.SetBytes(int64(len(c.in)))
			for b.Loop() {
				scrub.MaskVendorShapes(c.in)
			}
		})
		b.Run("find/"+c.name, func(b *testing.B) {
			b.SetBytes(int64(len(c.in)))
			for b.Loop() {
				scrub.FindVendorShape(c.in)
			}
		})
	}
}

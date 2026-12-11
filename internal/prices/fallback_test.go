// SPDX-License-Identifier: Apache-2.0

package prices_test

import (
	"strings"
	"testing"

	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/pricing"
)

// ADR 0097: the fallback price for unpriced models is never zero and has a max_output. A value that
// breaks that stops koinon-api at start, so no request is charged $0 by mistake.
func TestParseUnpricedFallbackRefusesZeroAndUnbounded(t *testing.T) {
	for value, want := range map[string]string{
		"input=0,output=2,max_output=100":              "input must be above zero",
		"input=1,output=0,max_output=100":              "output must be above zero",
		"input=1,output=2,cache_read=0,max_output=100": "cache_read must be above zero",
		"input=1,max_output=100":                       "output is required",
		"output=2,max_output=100":                      "input is required",
		"input=1,output=2":                             "max_output is required",
		"input=1,output=2,max_output=0":                "max_output is required",
		"input=1,output=2,max_output=x":                "max_output",
		"input=1,output=2,max_output=100,tier=1":       `unknown key "tier"`,
		"input=1,input=2,output=2,max_output=100":      `"input" is set twice`,
		"input=1.1234567,output=2,max_output=100":      "input",
		"input": "key=value",
	} {
		if _, err := prices.ParseUnpricedFallback(value); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseUnpricedFallback(%q) = %v, want an error with %q", value, err, want)
		}
	}
}

func TestParseUnpricedFallbackReportsABadMaxOutputOnce(t *testing.T) {
	_, err := prices.ParseUnpricedFallback("input=1,output=2,max_output=x")
	if err == nil || !strings.Contains(err.Error(), "not a number") || strings.Contains(err.Error(), "is required") {
		t.Errorf("err = %v, want only that max_output is not a number", err)
	}
}

func TestParseUnpricedFallbackPricesEveryBucket(t *testing.T) {
	f, err := prices.ParseUnpricedFallback(" input=3, output=15 ,cache_write=3.75,max_output=64000")
	if err != nil {
		t.Fatal(err)
	}
	res, err := prices.NewResolver(pricing.Embedded()).WithUnpricedFallback(f).UnpricedFallback()
	if err != nil {
		t.Fatal(err)
	}
	if res.Ref != "fallback@flag#unpriced" || res.Source != prices.SourceFallback || res.Entry.MaxOutput != 64000 {
		t.Fatalf("resolution = %+v", res)
	}
	got, err := (prices.Quote{Resolution: res}).Price(pricing.Usage{Input: 1_000_000, CacheRead: 1_000_000, CacheWrite: 1_000_000, Output: 1_000_000, Reasoning: 1_000_000})
	if err != nil {
		t.Fatal(err)
	}
	// Cache reads bill at the input rate and reasoning at the output rate, as for any price without
	// their own rate: 3 + 3 + 3.75 + 15 + 15.
	if got.Cost.String() != "39.75" {
		t.Errorf("cost = %s, want 39.75", got.Cost)
	}
}

// Without a configured value the fallback is the highest rate of each bucket in the default list,
// tiers included, with the max_output of the entry with the highest output rate: it never charges
// less than any listed model would.
func TestDefaultUnpricedFallbackIsTheListsHighestRates(t *testing.T) {
	l, rs, err := pricing.ParseList([]byte(`
version: "2000-01-01.1"
entries:
  - id: cheap
    provider: openai
    match: {glob: "a/cheap"}
    valid_from: 2000-01-01
    prices: {input: "0.5", output: "1", cache_read: "0.05"}
    tokenizer: bytes
    ratio: "3.0"
    max_output: 900000
    source: {url: "https://example.com/p", accessed: 2000-01-01}
  - id: tiered
    provider: openai
    match: {glob: "a/tiered"}
    valid_from: 2000-01-01
    prices: {input: "2", output: "8", cache_write: "2.5"}
    tiers:
      - context_over: 200000
        prices: {input: "4", output: "12"}
    tokenizer: bytes
    ratio: "3.0"
    max_output: 64000
    source: {url: "https://example.com/p", accessed: 2000-01-01}
  - id: free
    provider: ollama
    match: {glob: "*"}
    valid_from: 2000-01-01
    prices: {input: "0", output: "0"}
    tokenizer: bytes
    ratio: "3.0"
    max_output: 4096
    source: {url: "https://example.com/p", accessed: 2000-01-01}
`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := prices.NewResolver(pricing.Static(l, rs)).UnpricedFallback()
	if err != nil {
		t.Fatal(err)
	}
	// max_output is the one of the entry with the highest output rate (the tier's 12), not the
	// largest of the list (900000): the rates and their bound come from one model.
	if res.Ref != "fallback@list:2000-01-01.1#unpriced" || res.Entry.MaxOutput != 64000 {
		t.Fatalf("resolution = %+v", res)
	}
	// A bucket without its own rate bills at the input or output rate: the tier's input 4 prices
	// cache reads, and its output 12 prices reasoning. The tier names no cache write, so the base 2.5
	// stays in it.
	want := pricing.Wire{Input: "4", Output: "12", CacheRead: "4", CacheWrite: "2.5", Reasoning: "12"}
	if res.Entry.Prices != want {
		t.Errorf("rates = %+v, want %+v", res.Entry.Prices, want)
	}

	// The free entry has a max_output, so the zero rates alone refuse it.
	if _, err := prices.NewResolver(pricing.Static(l, rs[2:])).UnpricedFallback(); err == nil || !strings.Contains(err.Error(), "no non-zero") {
		t.Errorf("a list with only free entries gives a fallback of zero: err = %v, want the zero-rate refusal", err)
	}
}

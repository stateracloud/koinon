// SPDX-License-Identifier: Apache-2.0

package prices

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/pricing"
)

// SourceFallback is the layer of the fallback price for unpriced models.
const SourceFallback = "fallback"

// fallbackID is the id in the price ref of a request charged the fallback price.
const fallbackID = "unpriced"

// The fallback price for unpriced models (ADR 0041 decision 7, ADR 0097 "Unpriced models: refuse by
// default", ADR 0056 amendment of 2026-12-10, #1755). The ledger charges it to a usage record that no
// Koinon price matched at the request's time or now, and flags the entry unpriced_fallback. It is never
// zero and always has a max_output, so an estimate of a response without usage stays bounded.
// koinon-gateway still refuses a model without a price: the fallback does not make one served.
//
// koinon-api's --unpriced-fallback-price sets it. Without that flag it is the highest rate of each
// bucket in the default list, tiers included, so it never charges less than a listed model would. Its
// max_output is the one of the entry with the highest output rate.

// UnpricedFallback is a configured fallback price: rates and a max_output.
type UnpricedFallback struct {
	rates     pricing.Wire
	maxOutput int
}

// ParseUnpricedFallback reads "input=<rate>,output=<rate>,max_output=<tokens>", with the optional
// keys cache_read, cache_write and reasoning. Rates are USD per million tokens. Input, output and
// max_output are required, and every rate must be above zero (ADR 0097: never zero).
func ParseUnpricedFallback(s string) (UnpricedFallback, error) {
	var f UnpricedFallback
	seen := map[string]bool{}
	var errs []error
	badMax := false
	for part := range strings.SplitSeq(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return UnpricedFallback{}, fmt.Errorf("unpriced fallback price: %q is not key=value", part)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if seen[k] {
			errs = append(errs, fmt.Errorf("%q is set twice", k))
			continue
		}
		seen[k] = true
		switch k {
		case "input":
			f.rates.Input = v
		case "output":
			f.rates.Output = v
		case "cache_read":
			f.rates.CacheRead = v
		case "cache_write":
			f.rates.CacheWrite = v
		case "reasoning":
			f.rates.Reasoning = v
		case "max_output":
			n, err := strconv.Atoi(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("max_output %q is not a number of tokens", v))
				badMax = true
			}
			f.maxOutput = n
		default:
			errs = append(errs, fmt.Errorf("unknown key %q (input, output, cache_read, cache_write, reasoning, max_output)", k))
		}
	}
	if f.rates.Input == "" {
		errs = append(errs, errors.New("input is required"))
	}
	if f.rates.Output == "" {
		errs = append(errs, errors.New("output is required"))
	}
	if !badMax && f.maxOutput <= 0 {
		errs = append(errs, errors.New("max_output is required and must be above zero"))
	}
	if len(errs) == 0 {
		errs = append(errs, nonZero(f.rates)...)
	}
	if len(errs) == 0 {
		if _, err := f.entry("flag", pricing.Entry{Tokenizer: pricing.TokenizerBytes, Ratio: "3.0"}).Resolve(true); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return UnpricedFallback{}, fmt.Errorf("unpriced fallback price: %w", errors.Join(errs...))
	}
	return f, nil
}

// nonZero reports every rate of w that is set and not above zero.
func nonZero(w pricing.Wire) []error {
	var errs []error
	for _, b := range []struct{ name, rate string }{
		{"input", w.Input}, {"output", w.Output}, {"cache_read", w.CacheRead}, {"cache_write", w.CacheWrite}, {"reasoning", w.Reasoning},
	} {
		if b.rate == "" {
			continue
		}
		r, err := money.ParseRate(b.rate)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", b.name, err))
		case r <= 0:
			errs = append(errs, fmt.Errorf("%s must be above zero", b.name))
		}
	}
	return errs
}

// String is the value as ParseUnpricedFallback reads it.
func (f UnpricedFallback) String() string {
	parts := []string{"input=" + f.rates.Input, "output=" + f.rates.Output}
	for _, b := range []struct{ name, rate string }{{"cache_read", f.rates.CacheRead}, {"cache_write", f.rates.CacheWrite}, {"reasoning", f.rates.Reasoning}} {
		if b.rate != "" {
			parts = append(parts, b.name+"="+b.rate)
		}
	}
	return strings.Join(append(parts, "max_output="+strconv.Itoa(f.maxOutput)), ",")
}

// entry is f as a price entry that matches any model, with the estimate settings of est.
func (f UnpricedFallback) entry(origin string, est pricing.Entry) pricing.Entry {
	return pricing.Entry{
		ID: fallbackID, Provider: "*", Match: pricing.Match{Glob: "*"}, ValidFrom: "2000-01-01",
		Spec:      pricing.Spec{Prices: f.rates},
		Tokenizer: est.Tokenizer, Ratio: est.Ratio, ToolOverheadTokens: est.ToolOverheadTokens, HiddenThinking: est.HiddenThinking,
		MaxOutput: f.maxOutput,
		Note:      "the fallback price for unpriced models (" + origin + ")",
	}
}

// resolution is f as the price of a request, with the estimate settings of est.
func (f UnpricedFallback) resolution(origin string, est pricing.Entry) (Resolution, error) {
	e := f.entry(origin, est)
	r, err := e.Resolve(true)
	if err != nil {
		return Resolution{}, bad(fmt.Errorf("unpriced fallback price: %w", err))
	}
	return Resolution{Ref: FallbackRef(origin), Source: SourceFallback, Entry: r.Entry, Price: r.Price}, nil
}

// FallbackRef is the price ref of a request charged the fallback price: "fallback@flag#unpriced" for
// the configured one, "fallback@list:<version>#unpriced" for the one taken from the default list.
func FallbackRef(origin string) string { return SourceFallback + "@" + origin + "#" + fallbackID }

// WithUnpricedFallback returns rv with f as its fallback price for unpriced models.
func (rv Resolver) WithUnpricedFallback(f UnpricedFallback) Resolver {
	rv.fallback = &f
	return rv
}

// UnpricedFallback returns the price that charges a request no Koinon price matched: the configured
// one, else the highest rates of the default list. Its estimate settings are the list's most
// conservative ones (the fewest bytes per token, the most tool overhead). The error is a
// *[BadPriceError] when the list gives no usable non-zero price.
func (rv Resolver) UnpricedFallback() (Resolution, error) {
	if rv.src == nil {
		return Resolution{}, errors.New("prices: the Resolver has no pricing.ListSource")
	}
	list, rs := rv.src.Current()
	est, highest := listBounds(rs)
	if rv.fallback != nil {
		return rv.fallback.resolution("flag", est)
	}
	if len(nonZero(highest.rates)) > 0 || highest.maxOutput <= 0 {
		return Resolution{}, bad(fmt.Errorf("unpriced fallback price: the default list %s has no non-zero input and output rate with a max_output", list.Version))
	}
	return highest.resolution("list:"+list.Version, est)
}

// listBounds returns the most conservative estimate settings of rs and its highest rate of each
// bucket, tiers included, with the max_output of the entry with the highest output rate (the larger
// one on a tie), so the rates and their bound come from one model where they can. A bucket without its
// own rate counts at the rate it bills at (cache reads and writes at the input rate, reasoning at the
// output rate).
func listBounds(rs []pricing.Resolved) (pricing.Entry, UnpricedFallback) {
	est := pricing.Entry{Tokenizer: pricing.TokenizerBytes, Ratio: "3.0"}
	ratio := 0.0
	var top [5]money.Rate
	var f UnpricedFallback
	for _, r := range rs {
		if ratio == 0 || r.RatioValue < ratio {
			ratio, est.Ratio = r.RatioValue, r.Entry.Ratio
		}
		est.ToolOverheadTokens = max(est.ToolOverheadTokens, r.Entry.ToolOverheadTokens)
		est.HiddenThinking = est.HiddenThinking || r.Entry.HiddenThinking
		contexts := []int64{0}
		for _, t := range r.Price.Tiers {
			contexts = append(contexts, t.ContextOver+1)
		}
		for _, c := range contexts {
			e := r.Price.Effective(c)
			if e.Input == nil || e.Output == nil {
				continue
			}
			if *e.Output > top[3] || (*e.Output == top[3] && r.Entry.MaxOutput > f.maxOutput) {
				f.maxOutput = r.Entry.MaxOutput
			}
			for i, v := range []money.Rate{*e.Input, or(e.CacheRead, *e.Input), or(e.CacheWrite, *e.Input), *e.Output, or(e.Reasoning, *e.Output)} {
				top[i] = max(top[i], v)
			}
		}
	}
	f.rates = pricing.Rates{Input: &top[0], CacheRead: &top[1], CacheWrite: &top[2], Output: &top[3], Reasoning: &top[4]}.Wire()
	return est, f
}

func or(r *money.Rate, fallback money.Rate) money.Rate {
	if r != nil {
		return *r
	}
	return fallback
}

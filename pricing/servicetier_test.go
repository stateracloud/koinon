// SPDX-License-Identifier: Apache-2.0

package pricing_test

import (
	"math"
	"testing"

	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/pricing"
)

// The factor of each OpenAI service tier over the default price (ADR 0069, amendment of 2026-12-11).
// The safety net never lowers a price, and a tier it does not know is priced at the highest factor.
func TestServiceTierFactor(t *testing.T) {
	for tier, want := range map[string]int64{
		"":                           1, // not reported
		"default":                    1,
		"auto":                       1,
		"scale":                      1, // prepaid units, not a higher token price
		"flex":                       1, // half the price, but the safety net never lowers one
		"priority":                   2,
		"fast":                       2,
		"ultrafast":                  6,
		"Priority":                   6, // tier names are exact: another casing is not a known tier
		"turbo":                      6,
		pricing.UnknownServiceTier:   6,
		"a tier the table never had": 6,
	} {
		if got := pricing.ServiceTierFactor(tier); got != want {
			t.Errorf("ServiceTierFactor(%q) = %d, want %d", tier, got, want)
		}
	}
	if pricing.MaxServiceTierFactor != 6 {
		t.Errorf("MaxServiceTierFactor = %d, want 6", pricing.MaxServiceTierFactor)
	}
}

func TestServiceTierCost(t *testing.T) {
	c, err := pricing.ServiceTierCost(money.MustParse("0.01"), "priority")
	if err != nil || c != money.MustParse("0.02") {
		t.Fatalf("priority: got %v %v, want 0.02", c, err)
	}
	c, err = pricing.ServiceTierCost(money.MustParse("0.01"), "")
	if err != nil || c != money.MustParse("0.01") {
		t.Fatalf("no tier: got %v %v, want 0.01", c, err)
	}
	if _, err = pricing.ServiceTierCost(money.USD(math.MaxInt64/2), "ultrafast"); err == nil {
		t.Fatal("a cost that does not fit must fail, not wrap")
	}
}

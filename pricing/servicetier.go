// SPDX-License-Identifier: Apache-2.0

package pricing

import (
	"math"

	"github.com/stateracloud/koinon/internal/money"
)

// The service tier is the processing tier an OpenAI response reports in its service_tier field (ADR
// 0069, amendment of 2026-12-11, #1863). koinon-gateway removes the field from each request on the
// OpenAI formats, so the provider serves its default tier. The tier the provider reports is still
// priced, as a safety net: a price list holds the default tier's prices only, and a higher tier
// would make the ledger count less than the provider bills.
const (
	// UnknownServiceTier is the tier recorded for a reported tier that is too long to be a tier name.
	// It is not a name of the table, so it is priced at MaxServiceTierFactor.
	UnknownServiceTier = "unknown"
	// MaxServiceTierFactor is the factor of the most expensive tier the table knows, and of every
	// tier it does not know.
	MaxServiceTierFactor int64 = 6
	// MaxServiceTierLen is the longest tier name kept as it is: a longer one is UnknownServiceTier.
	MaxServiceTierLen = 64
)

// serviceTierFactors is the price of each OpenAI service tier over the default price, rounded up to a
// whole factor. Sources (read 2026-12-10): OpenAI's pricing page and the service_tier reference of the
// chat completions and responses APIs. flex costs half, and scale is paid in prepaid units: the safety
// net never lowers a price, so both are priced as the default. ultrafast costs 3 to 6 times the
// default, and is priced at the top of that range.
var serviceTierFactors = map[string]int64{
	"":          1, // the provider reported no tier
	"default":   1,
	"auto":      1,
	"scale":     1,
	"flex":      1,
	"priority":  2,
	"fast":      2, // another name of priority
	"ultrafast": MaxServiceTierFactor,
}

// ServiceTierFactor returns the factor of the reported tier over the default price. A tier name is
// matched exactly; a tier the table does not know gets MaxServiceTierFactor.
func ServiceTierFactor(tier string) int64 {
	if f, ok := serviceTierFactors[tier]; ok {
		return f
	}
	return MaxServiceTierFactor
}

// ServiceTierCost returns cost, the price of a usage at the default tier, at the reported tier. It
// fails with money.ErrOverflow when the result does not fit.
func ServiceTierCost(cost money.USD, tier string) (money.USD, error) {
	f := ServiceTierFactor(tier)
	if cost > 0 && cost > money.USD(math.MaxInt64/f) {
		return 0, money.ErrOverflow
	}
	return cost * money.USD(f), nil
}

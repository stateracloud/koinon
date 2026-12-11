// SPDX-License-Identifier: Apache-2.0

package ledger

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/estimate"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/providertype"
	"github.com/stateracloud/koinon/pricing"
)

// FlagThreshold is the relative difference between Koinon's cost and the provider's billed cost
// above which a settled entry is flagged (1%).
var FlagThreshold = big.NewRat(1, 100)

// priced is what the ledger records for one request.
type priced struct {
	// The token buckets are disjoint, as in the usage record (ADR 0097 decision 3): input excludes
	// the cache parts, output excludes reasoning. The spend entry stores the provider's totals
	// (migration 00013), [priced.totalIn] and [priced.totalOut].
	input, output              int64
	cacheRead, cacheWrite      int64
	reasoning                  int64
	reasoningKnown             bool
	cost                       money.USD
	ref                        pgtype.Text
	priced, estimated, flagged bool
	estimate                   []byte
	reqBytes, respBytes        pgtype.Int8
	// aborted is a response cut short: charged the usage the gateway logged. reserve is what the
	// request's max_tokens bound costs on top of that, held back from the gateway key while the
	// provider's figure is pending (ADR 0056, amendment 2026-10-28).
	aborted bool
	reserve money.USD
	// model is the served model, when Koinon knows it (its provider settles the entry).
	model prices.Model
	// waived: the provider refused the request and does not bill that; nothing is charged.
	waived bool
}

// totalIn is the input including cache reads and writes, as spend_entries.input_tokens stores it.
func (p priced) totalIn() int64 { return p.input + p.cacheRead + p.cacheWrite }

// totalOut is the output including reasoning, as spend_entries.output_tokens stores it.
func (p priced) totalOut() int64 { return p.output + p.reasoning }

// usage is the priced buckets with the output replaced by out (the reserve bound prices a larger
// output than the one charged).
func (p priced) usage(output int64) pricing.Usage {
	return pricing.Usage{Input: p.input, CacheRead: p.cacheRead, CacheWrite: p.cacheWrite, Output: output, Reasoning: p.reasoning}
}

// rejectedByUpstream: the provider answered with a 4xx and reported no usage, so it refused the
// request (invalid, flagged, not authorised, rate limited).
func rejectedByUpstream(e Entry) bool {
	return !e.InputKnown && !e.OutputKnown && e.Status >= 400 && e.Status < 500
}

// failedByUpstream: the provider answered with a 5xx and reported no usage. It generated nothing, so
// the request is charged its input estimate only, with no output and no max_tokens reserve, and still
// counts as a model request (ADR 0056, amendment 2026-10-31, old issue 340).
func failedByUpstream(e Entry) bool {
	return !e.InputKnown && !e.OutputKnown && e.Status >= 500 && e.Status < 600
}

// waivesRejected reports whether a request the provider refused is charged nothing: only when the
// model's provider type documents that it does not bill refused requests, an explicit per-type
// catalog flag (package providertype, old issue 241). A request whose provider Koinon cannot tell (no
// priced model, a custom or unknown type) keeps the conservative charge, whatever the status.
func waivesRejected(m prices.Model) bool {
	return m.ProviderType != "" && !providertype.For(m.ProviderType).BillsRejectedRequests
}

// Flag reasons of a request that Find found no price for (ADR 0056, amendment of 2026-12-10, #1755).
// The estimate object of the entry holds the reason as true, and the price report counts it.
const (
	// FlagPriceAtRequest: the model or its provider is disabled or deleted now; the request is
	// charged the price that was valid at its time.
	FlagPriceAtRequest = "price_at_request"
	// FlagUnpricedFallback: no price matched at the request's time or now; the request is charged the
	// fallback price for unpriced models.
	FlagUnpricedFallback = "unpriced_fallback"
)

// price computes the request's cost from its usage (estimated when missing) and the price valid
// at its time. Koinon's price is the only cost. A request Find has no price for is charged the price
// of its time from the model as it was then, or else the fallback price for unpriced models, and
// flagged: it is never recorded at $0 without a flag (#1755).
func (in *Ingester) price(ctx context.Context, q *store.Queries, org pgtype.UUID, e Entry) (priced, error) {
	p := priced{
		input: e.InputTokens, output: e.OutputTokens,
		cacheRead: e.CacheReadTokens, cacheWrite: e.CacheWriteTokens, reasoning: e.ReasoningTokens,
		reasoningKnown: e.ReasoningKnown,
	}
	if e.RequestBytes >= 0 {
		p.reqBytes = pgtype.Int8{Int64: e.RequestBytes, Valid: true}
	}
	if e.ResponseBytes >= 0 {
		p.respBytes = pgtype.Int8{Int64: e.ResponseBytes, Valid: true}
	}
	qt, err := in.Prices.Find(ctx, q, org, e.Model, e.Time)
	flag := ""
	if reason, ok := prices.Unpriceable(err); ok && reason == prices.ReasonNoPrice {
		qt, flag, err = in.unpriced(ctx, q, org, e)
	}
	p.model = qt.Model
	if err != nil {
		err = withRequest(e.RequestID, err)
	} else {
		var out priced
		out, err = in.priceWith(ctx, q, org, e, p, qt, flag)
		if err == nil {
			return out, nil
		}
	}
	if _, ok := prices.Unpriceable(err); !ok {
		return p, err
	}
	// A stored price that cannot be used (or overflows) must not stop the batch or return 503:
	// record the request unpriced and flagged with the error.
	in.log().Error("spend ledger: request not priced", "agent", e.Agent.String(), "model", e.Model, "request", e.RequestID, "err", err)
	p.flagged, p.priced, p.ref = true, false, pgtype.Text{}
	p.estimate, _ = json.Marshal(map[string]any{"price_error": err.Error()})
	return p, nil
}

// unpriced finds the price of a request Find found none for. koinon-gateway serves only priced
// models, so the model, its provider or its price changed between the request and its ingest. The
// price valid at the request's time from the model as it was (disabled, or deleted with its provider
// still known) comes first; else the fallback price for unpriced models. It returns the flag reason.
func (in *Ingester) unpriced(ctx context.Context, q *store.Queries, org pgtype.UUID, e Entry) (prices.Quote, string, error) {
	qt, err := in.Prices.FindServed(ctx, q, org, e.Model, e.Time)
	if err == nil {
		in.log().Warn("spend ledger: request for a model no longer served, charged the price of its time", "agent", e.Agent.String(), "model", e.Model, "request", e.RequestID, "price", qt.Resolution.Ref)
		return qt, FlagPriceAtRequest, nil
	}
	if reason, ok := prices.Unpriceable(err); !ok || reason != prices.ReasonNoPrice {
		return qt, "", err
	}
	res, err := in.Prices.UnpricedFallback()
	if err != nil {
		return qt, "", err
	}
	in.log().Warn("spend ledger: request for a model without a price, charged the fallback price", "agent", e.Agent.String(), "model", e.Model, "request", e.RequestID, "price", res.Ref)
	return prices.Quote{Model: qt.Model, Resolution: res}, FlagUnpricedFallback, nil
}

// priceWith prices the request at qt. flag, when set, is the reason ([FlagPriceAtRequest],
// [FlagUnpricedFallback]) the entry is flagged whatever its usage.
func (in *Ingester) priceWith(ctx context.Context, q *store.Queries, org pgtype.UUID, e Entry, p priced, qt prices.Quote, flag string) (priced, error) {
	res := qt.Resolution
	p.ref = pgtype.Text{String: res.Ref, Valid: true}
	p.priced = true
	meta := map[string]any{"price_ref": res.Ref}
	// A price is the default tier's. The tier an openai provider reported is priced on top, as a safety
	// net (ADR 0069, amendment of 2026-12-11): the gateway asks for the default tier.
	tierFactor := pricing.ServiceTierFactor(e.ServiceTier)
	if tierFactor != 1 {
		meta["service_tier"], meta["service_tier_factor"] = e.ServiceTier, tierFactor
	}
	price := func(u pricing.Usage) (money.USD, error) {
		pr, err := qt.Price(u)
		if err != nil {
			return 0, err
		}
		c, err := pricing.ServiceTierCost(pr.Cost, e.ServiceTier)
		if err != nil {
			return 0, &prices.BadPriceError{Err: err}
		}
		return c, nil
	}
	if res.Fallback {
		meta["price_fallback"] = "no price was valid at the request time; the current one was used"
	}
	if flag != "" {
		meta[flag] = true
		p.flagged = true
	}
	if flag == FlagUnpricedFallback {
		// The rates the entry was charged at, so the entry says what the fallback was then.
		w := res.Entry.Prices
		meta["fallback_price"] = map[string]any{
			"input": w.Input, "output": w.Output, "cache_read": w.CacheRead, "cache_write": w.CacheWrite, "reasoning": w.Reasoning,
			"max_output": res.Entry.MaxOutput,
		}
	}
	if !e.InputKnown || !e.OutputKnown {
		params, err := prices.Calibrated(ctx, q, org, e.Model, res)
		if err != nil {
			return p, err
		}
		// Unknown output is the cut signal of a completions stream; a logged proxy error covers a
		// Messages stream, whose message_start already logged output.
		x := estimate.Input{Aborted: !e.OutputKnown || e.Error != "", MaxTokens: e.MaxTokens, Rejected: rejectedByUpstream(e), Failed: failedByUpstream(e)}
		if e.RequestBytes > 0 {
			x.RequestBytes = e.RequestBytes
		}
		switch {
		case e.ResponseBytes >= 0:
			// Measured: a 0 then says nothing was streamed (ADR 0056, amendment 2026-10-31, point 1).
			x.ResponseBytes, x.ResponseKnown = e.ResponseBytes, true
		case e.Status == 0 && e.Stream && !e.OutputKnown:
			// No status on a stream: the client left before the response headers, which a stream
			// sends before its first token, so nothing was streamed either. A response not known to
			// stream sends its headers only when the provider has generated it, so a status of 0
			// there says nothing about the output: it is estimated as an unknown size.
			x.ResponseKnown = true
		}
		if e.InputKnown {
			inTotal := p.totalIn()
			x.ReportedInput = &inTotal
		}
		if e.OutputKnown {
			outTotal := p.totalOut()
			x.ReportedOutput = &outTotal
		}
		r := estimate.Estimate(params, x)
		switch {
		case x.Rejected && waivesRejected(p.model):
			// The provider refused the request and is known not to bill that (ADR 0056, amendment
			// 2026-10-29): nothing is charged and no tokens count, but the entry stays, flagged
			// rejected_by_upstream, with the input the estimate would have charged. It is not a
			// price problem, so the price report does not flag it.
			meta["rejected_by_upstream"] = true
			meta["charge_waived"] = "provider type " + p.model.ProviderType + " does not bill refused requests"
			meta["waived_input_tokens"] = r.InputTokens
			p.waived = true
			r.InputTokens, r.OutputTokens = 0, 0
		case !e.OutputKnown:
			// A response without usage: say why it was estimated, and flag it.
			meta["usage_missing"] = true
			meta["rejected_by_upstream"] = x.Rejected
			if x.Failed {
				meta["failed_by_upstream"] = true
			}
			p.flagged = true
		}
		// The estimator works in totals (a byte heuristic over the whole prompt and response, and the
		// provider's reported totals above); the cache and reasoning parts leave them here. This is
		// the only subtraction in the ledger, and it applies to estimates only.
		p.input, p.output = max(r.InputTokens-p.cacheRead-p.cacheWrite, 0), max(r.OutputTokens-p.reasoning, 0)
		p.estimated = !p.waived
		p.aborted = x.Aborted && !x.Rejected && !x.Failed
		est := map[string]any{
			"method": r.Method, "input_reported": r.InputReported, "output_reported": r.OutputReported,
			"thinking_unmeasured": r.ThinkingUnmeasured, "max_output_fallback": r.MaxOutputFallback, "max_output_capped": r.MaxOutputCapped, "ratio_static": r.RatioStatic, "ratio_effective": r.RatioEffective,
			"learned_p90_tokens_per_byte": r.LearnedP90TokensPerByte, "overhead_tokens": r.OverheadTokens,
			"reserve_output_tokens": r.ReserveOutputTokens,
		}
		if r.OutputBasis != "" {
			// How the output of a response cut short was estimated (old issue 670).
			est["output_basis"] = r.OutputBasis
		}
		meta["estimate"] = est
		if p.aborted && r.ReserveOutputTokens > p.totalOut() {
			// The bound the gateway key holds back while the provider's figure is pending; never charged.
			bound, err := price(p.usage(max(r.ReserveOutputTokens-p.reasoning, 0)))
			if err != nil {
				return p, withRequest(e.RequestID, err)
			}
			p.reserve = bound // the charge is subtracted below, once it is known
		}
	}
	if e.Cut && e.InputKnown && e.OutputKnown {
		// A streamed Anthropic-format response cut short (its run's cancel, or a proxy error):
		// message_start logged usage that looks complete but is not (output 1). The input is charged
		// as logged and the output is the larger of the logged one and the output streamed, estimated
		// as for a cut stream without usage (ADR 0056, amendment 2026-10-31, point 2; old issue 670).
		// It is flagged usage_partial, and the max_tokens bound is held back from the key until the
		// provider's figure or the deadline.
		bound, fallback, capped := estimate.ReserveOutput(int64(res.Entry.MaxOutput), e.MaxTokens)
		params, err := prices.Calibrated(ctx, q, org, e.Model, res)
		if err != nil {
			return p, err
		}
		streamed, basis := estimate.CutOutput(params, max(e.ResponseBytes, 0), e.ResponseBytes >= 0, bound)
		// Only message_start's usage is a placeholder; any other logged usage is the provider's own
		// and is not raised.
		if streamed > p.totalOut() && e.Format == modelformat.Anthropic && e.Stream {
			p.output = max(streamed-p.reasoning, 0)
			p.estimated = true
		}
		p.aborted, p.flagged = true, true
		meta["usage_partial"] = true
		meta["estimate"] = map[string]any{
			"method": "partial", "reserve_output_tokens": bound, "max_output_fallback": fallback, "max_output_capped": capped,
			"output_basis": basis, "output_logged_tokens": e.OutputTokens + e.ReasoningTokens, "output_estimated": p.estimated,
		}
		if bound > p.totalOut() {
			b, err := price(p.usage(max(bound-p.reasoning, 0)))
			if err != nil {
				return p, withRequest(e.RequestID, err)
			}
			p.reserve = b
		}
	}
	u := p.usage(p.output)
	charged, err := price(u)
	if err != nil {
		return p, withRequest(e.RequestID, err)
	}
	p.cost = charged
	p.reserve = p.reserve.SubFloor(p.cost)
	raw, err := json.Marshal(meta)
	if err != nil {
		return p, err
	}
	if p.estimated || p.flagged || res.Fallback || p.aborted || p.waived || tierFactor != 1 {
		p.estimate = raw
	}
	return p, nil
}

// withRequest names the request in a price error, so a flagged entry's price_error says which
// request it was. The error stays classifiable by [prices.Unpriceable].
func withRequest(requestID string, err error) error {
	return fmt.Errorf("price request %s: %w", requestID, err)
}

// differs reports |cost - billed| > 1% of the billed cost (any difference when it is 0).
func differs(cost, billed money.USD) bool {
	d := int64(cost - billed)
	if d < 0 {
		d = -d
	}
	if billed == 0 {
		return d != 0
	}
	diff := new(big.Rat).SetInt64(d)
	limit := new(big.Rat).Mul(FlagThreshold, new(big.Rat).SetInt64(int64(billed)))
	return diff.Cmp(limit) > 0
}

// SPDX-License-Identifier: Apache-2.0

package prices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/pricing"
)

// This file is the one place that prices a usage record (#373). Ledger ingest, the settler and the
// agent daemon's modelFacts ask [Resolver.Find] for the model's price at a time and [Quote.Price]
// for the cost of a usage; none of them calls [pricing.Price.Cost] itself. Every caller that has to
// tell "no price" from "unusable price" (these and the availability checks of the reconciler,
// agentd's model wait and agentmodel) does it with [Unpriceable]. [Lookup] answers only whether an
// enabled model of that name exists, which is not a price decision.

// Quote is the model a request used and the price found for it at the request's time. Price turns
// a usage into a cost. When Find returns an error, Model is still set if the model was found.
type Quote struct {
	Model      Model
	Resolution Resolution
}

// Priced is a usage priced: the cost per bucket and their total.
type Priced struct {
	Breakdown pricing.Breakdown
	Cost      money.USD
}

// Reason says why a usage cannot be priced.
type Reason string

const (
	// ReasonNoPrice: no enabled model has this name, or no price entry matches it.
	ReasonNoPrice Reason = "no_price"
	// ReasonUnusablePrice: a stored price cannot be used (a rate that does not parse, an override
	// that no longer validates, a cost that overflows).
	ReasonUnusablePrice Reason = "unusable_price"
)

// Unpriceable classifies an error of [Resolver.Find] or [Quote.Price]. It reports false for an error
// that is neither, such as a database error, which callers return and retry.
func Unpriceable(err error) (Reason, bool) {
	var badPrice *BadPriceError
	switch {
	case errors.As(err, &badPrice):
		return ReasonUnusablePrice, true
	case errors.Is(err, ErrUnpriced):
		return ReasonNoPrice, true
	}
	return "", false
}

// Find looks the enabled model called name up and finds its price at time at. The error is
// [ErrUnpriced] (no model or no price: [ReasonNoPrice]), a *[BadPriceError] ([ReasonUnusablePrice])
// or a database error.
func (rv Resolver) Find(ctx context.Context, q *store.Queries, org pgtype.UUID, name string, at time.Time) (Quote, error) {
	m, err := Lookup(ctx, q, org, name)
	if err != nil {
		return Quote{}, err
	}
	res, err := rv.Resolve(ctx, q, org, m, at)
	if err != nil {
		return Quote{Model: m}, err
	}
	return Quote{Model: m, Resolution: res}, nil
}

// FindServed is Find for a request already served, which the ledger prices after the response ended:
// the model may be disabled or deleted now ([LookupServed]), and the price is still the one valid at
// at. For a model deleted with its provider, the price ref of the latest earlier request of the model
// names the price, resolved as it was at at ([Resolver.resolveRef]). The error is [ErrUnpriced] when
// nothing gives a price valid at at, and a *[BadPriceError] when the stored price cannot be used.
// The ledger calls it only when Find found no price, and flags what it finds (#1755).
func (rv Resolver) FindServed(ctx context.Context, q *store.Queries, org pgtype.UUID, name string, at time.Time) (Quote, error) {
	m, ref, err := lookupServed(ctx, q, org, name, at)
	if err != nil {
		return Quote{}, err
	}
	if m.ProviderType != "" {
		res, err := rv.Resolve(ctx, q, org, m, at)
		if err == nil {
			return Quote{Model: m, Resolution: res}, nil
		}
		if ref == "" || !errors.Is(err, ErrUnpriced) {
			return Quote{Model: m}, err
		}
	}
	res, err := rv.resolveRef(ctx, q, org, m, ref, at)
	if err != nil {
		return Quote{Model: m}, err
	}
	return Quote{Model: m, Resolution: res}, nil
}

// resolveRef finds the price that ref names as it was at time at: the version of the org price, or
// the entry of that id in the platform or default list, that was valid then. The version of an org
// price must apply to m: its match takes m's name, and, when m's provider is known, its provider type
// and NotHosts let m's provider through (#1875). When m's provider is not known, only the version that
// ref names itself, or a version for any provider type with no NotHosts, applies. It returns
// [ErrUnpriced] when ref names no price this resolver knows or when no version valid at at applies:
// the caller charges the fallback price instead. A stored price that cannot be used is a
// *[BadPriceError], as in [Resolver.Resolve].
func (rv Resolver) resolveRef(ctx context.Context, q *store.Queries, org pgtype.UUID, m Model, ref string, at time.Time) (Resolution, error) {
	layer, id, ok := strings.Cut(ref, "#")
	if !ok || id == "" {
		return Resolution{}, ErrUnpriced
	}
	latest := func(rs []pricing.Resolved) (pricing.Resolved, bool) {
		var best pricing.Resolved
		found := false
		for _, r := range rs {
			if r.Entry.ID == id && !r.ValidFrom.After(at) && (!found || r.ValidFrom.After(best.ValidFrom)) {
				best, found = r, true
			}
		}
		return best, found
	}
	switch {
	case layer == SourceOrg:
		oid, err := parseUUID(id)
		if err != nil {
			return Resolution{}, ErrUnpriced
		}
		named, err := q.GetPriceOverride(ctx, store.GetPriceOverrideParams{OrgID: org, ID: oid})
		if errors.Is(err, pgx.ErrNoRows) {
			return Resolution{}, ErrUnpriced
		} else if err != nil {
			return Resolution{}, err
		}
		rows, err := q.ListPriceOverrides(ctx, org)
		if err != nil {
			return Resolution{}, err
		}
		// The version of the same named price that was valid at at: an org price is versioned by name.
		var best *store.PriceOverride
		for i, row := range rows {
			if row.Name != named.Name || row.ValidFrom.Time.After(at) || (row.RetiredAt.Valid && !row.RetiredAt.Time.After(at)) {
				continue
			}
			if best == nil || row.ValidFrom.Time.After(best.ValidFrom.Time) {
				best = &rows[i]
			}
		}
		if best == nil {
			break
		}
		var e pricing.Entry
		if err := json.Unmarshal(best.Entry, &e); err != nil {
			return Resolution{}, bad(fmt.Errorf("price override %s: %w", best.ID, err))
		}
		e.ID = best.ID.String()
		r, err := e.Resolve(true)
		if err != nil {
			return Resolution{}, bad(err)
		}
		// The earlier request was priced at the version ref names, so that version applied to the model.
		exact := best.ID == oid && m.ProviderType == ""
		if !exact && !r.Applies(m.ProviderType, pricing.HostOf(m.ProviderURL), m.Name) {
			break
		}
		return Resolution{Ref: "org#" + e.ID, Source: SourceOrg, Entry: r.Entry, Price: r.Price}, nil
	case strings.HasPrefix(layer, SourcePlatform+"@"):
		version, rs, err := platformEntries(ctx, q, at)
		if err != nil {
			return Resolution{}, err
		}
		if r, ok := latest(rs); ok {
			return Resolution{Ref: PlatformRef(version, id), Source: SourcePlatform, PlatformVersion: version, Entry: r.Entry, Price: r.Price}, nil
		}
	case strings.HasPrefix(layer, SourceDefault+"@"):
		list, rs := rv.src.Current()
		if r, ok := latest(rs); ok {
			return Resolution{Ref: pricing.Ref(list.Version, id), Source: SourceDefault, ListVersion: list.Version, Entry: r.Entry, Price: r.Price}, nil
		}
	}
	return Resolution{}, ErrUnpriced
}

// Price prices u at the quote's price. A cost the price cannot compute is a *[BadPriceError].
func (qt Quote) Price(u pricing.Usage) (Priced, error) {
	b, total, err := qt.Resolution.Price.Cost(u)
	if err != nil {
		return Priced{}, &BadPriceError{Err: err}
	}
	return Priced{Breakdown: b, Cost: total}, nil
}

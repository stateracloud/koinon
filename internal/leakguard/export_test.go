// SPDX-License-Identifier: Apache-2.0

package leakguard

import (
	"context"
)

// CheckWork is Check, and also returns the bytes of work the call was charged: the same on every
// machine, unlike its duration.
func (c TaintChecker) CheckWork(ctx context.Context, scope Scope, fp *Fingerprinter, args []string) (Decision, int64, error) {
	var w int64
	d, err := c.check(ctx, scope, fp, args, nil, &w)
	return d, w, err
}

// CheckJoinsWork is CheckJoins, and also returns the bytes of work the call was charged.
func (c TaintChecker) CheckJoinsWork(ctx context.Context, scope Scope, fp *Fingerprinter, args []string, orders ...[]int) (Decision, int64, error) {
	var w int64
	d, err := c.check(ctx, scope, fp, args, orders, &w)
	return d, w, err
}

// LayerJoin is one join that layerJoins makes: its text, the arguments it joins and its chain.
type LayerJoin struct {
	Text  string
	Args  []int
	Chain string
}

// LayerJoins runs layerJoins on the variants of each argument, in the order idx.
func LayerJoins(ctx context.Context, args []string, vars map[int][]Variant, idx []int, ends int) ([]LayerJoin, error) {
	out, err := layerJoins(args, vars, idx, ends, map[string]*symbolEnds{}, newMeter(ctx, DefaultLimits()))
	var js []LayerJoin
	for _, r := range out {
		js = append(js, LayerJoin{Text: r.text, Args: r.args, Chain: r.chain})
	}
	return js, err
}

// SymbolEnds returns the ends that symbolEndsOf keeps of s for each projection alphabet, and the
// whole projection of s in each alphabet.
func SymbolEnds(ctx context.Context, s string, ends int) (kept, whole []string, err error) {
	e, err := symbolEndsOf(s, ends, newMeter(ctx, DefaultLimits()))
	if err != nil {
		return nil, nil, err
	}
	for _, p := range projections {
		var b []byte
		for i := range len(s) {
			if p.keepAt(s, i) {
				b = append(b, s[i])
			}
		}
		whole = append(whole, string(b))
	}
	return e.ends, whole, nil
}

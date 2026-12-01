// SPDX-License-Identifier: Apache-2.0

package keyscli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/stateracloud/koinon/internal/secretstore"
)

// ErrVerifyFailed is returned by Verify when at least one stored value does not open.
var ErrVerifyFailed = errors.New("some stored values do not open with the key set")

// Verify opens every sealed value with the key set and reports how many open. It is read-only: it
// takes no row lock, writes no row and no audit event, and the plaintext is cleared at once. It is
// the check after a restore (docs: Back up and restore): the database and the keys come from two
// backups, and a pair that do not match shows as values that do not open, which this finds before a
// run needs one. It reads the key set and the rows it is given; it never wraps a key, so a KMS that
// is down shows as failures of the kind "unknown_kek" or "open", not as a changed row.
//
// It returns ErrVerifyFailed (joined with nothing else) when a value does not open, after it has
// printed one line per failing value: the table, the org and the row, and why. Nothing printed is
// secret. A value marked lost (keys forget) has no envelope and is not counted.
func (t *Tool) Verify(ctx context.Context) error {
	ks, err := t.Store.Load(ctx)
	if err != nil {
		return err
	}
	defer func() {
		for _, k := range ks.Keys {
			clear(k)
		}
	}()
	ring, err := t.ring(ks)
	if err != nil {
		return err
	}
	opened, failed := 0, 0
	kinds := map[string]int{}
	rep := t.set().Read(ctx, t.Pool, func(b secretstore.Binding, raw []byte) error {
		var env secretstore.Envelope
		if err := json.Unmarshal(raw, &env); err != nil || secretstore.UnsupportedFormat(env) {
			return errUnreadable
		}
		plain, err := ring.Open(b, env)
		if err != nil {
			return err
		}
		clear(plain)
		opened++
		return nil
	})
	for _, f := range rep.Failures {
		c := f.Row.Column
		if f.Row.ID == "" {
			return fmt.Errorf("list %s.%s: %w", c.Table, c.Column, f.Err)
		}
		failed++
		kind := failureKind(f.Err)
		kinds[kind]++
		_, _ = fmt.Fprintf(t.Out, "FAIL %s.%s org %s row %s: %s\n", c.Table, c.Column, f.Row.Org, f.Row.ID, kind)
	}
	_, _ = fmt.Fprintf(t.Out, "%d value(s) opened, %d failed.\n", opened, failed)
	// The v1 MCP credentials count (ADR 0097 12.5 step 3): zero means the move is done. v2 values need the
	// gateway key, which this command does not hold, so they are counted, not opened.
	if v2, v1, err := t.V2Usage(ctx); err == nil {
		n := 0
		for _, c := range v2 {
			n += c
		}
		_, _ = fmt.Fprintf(t.Out, "MCP credentials: %d in v1, %d in v2 (counted, not opened here).\n", v1, n)
	}
	if failed > 0 {
		for _, k := range []string{"unknown_kek", "open", "envelope", "database"} {
			if kinds[k] > 0 {
				_, _ = fmt.Fprintf(t.Out, "  %s: %d (%s)\n", k, kinds[k], verifyHint(k))
			}
		}
		return ErrVerifyFailed
	}
	return nil
}

// verifyHint says what a failure kind usually means after a restore.
func verifyHint(kind string) string {
	switch kind {
	case "unknown_kek":
		return "the key set lacks the KEK that sealed the value: restore the key backup that holds it, then run keys status"
	case "open":
		return "the KEK is there but the value does not open: the keys and the database come from different installs or the value changed"
	case "envelope":
		return "the stored value is not a sealed envelope this build reads"
	}
	return "the database could not be read"
}

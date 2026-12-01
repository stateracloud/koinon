// SPDX-License-Identifier: Apache-2.0

package savedwork

import "github.com/stateracloud/koinon/internal/sealed"

// SealedColumns declares the column of this package that holds envelopes (ADR 0131): uncommitted work
// saved from a stuck sandbox (ADR 0054); NULL once pushed or expired. Saved work is files, not a
// credential, so it cannot be entered again: keys forget expires it, as its retention does. It has no
// Secrets, so the trace router does not scrub it.
func SealedColumns() []sealed.Column {
	return []sealed.Column{
		{Table: Table, Column: Column, Lost: sealed.Lost{Mark: "status = 'expired'", Summary: "savedWork"}},
	}
}

// SPDX-License-Identifier: Apache-2.0

package connections

import "github.com/stateracloud/koinon/internal/sealed"

// SealedColumns declares the column of this package that holds envelopes (ADR 0131): a connection's
// secret fields.
func SealedColumns() []sealed.Column {
	return []sealed.Column{
		{Table: Table, Column: Column, Lost: sealed.Lost{Mark: sealed.MarkLost, Summary: "connections"}, Secrets: sealed.ByteFieldSecrets},
	}
}

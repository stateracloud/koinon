// SPDX-License-Identifier: Apache-2.0

package catalog

import "github.com/stateracloud/koinon/internal/sealed"

// SealedColumns declares the columns of this package that hold envelopes (ADR 0131).
func SealedColumns() []sealed.Column {
	return []sealed.Column{
		{Table: ProvidersTable, Column: KeyColumn, Lost: sealed.Lost{Mark: sealed.MarkLost, Summary: "providers"}, Secrets: sealed.WholeSecret},
		// Provider cost API keys, for the daily cost reconciliation (ADR 0056, amendment 2026-11-06).
		{Table: ProvidersTable, Column: CostKeyColumn, Lost: sealed.Lost{Mark: "cost_api_key_lost_at = now()", Summary: "providerCostKeys"}, Secrets: sealed.WholeSecret},
	}
}

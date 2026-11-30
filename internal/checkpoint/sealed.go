// SPDX-License-Identifier: Apache-2.0

package checkpoint

import "github.com/stateracloud/koinon/internal/sealed"

// SealedColumns declares the columns of this package that hold envelopes (ADR 0131): the agent home
// repository passwords (ADR 0032), one row per agent, and those of the later repository epochs (ADR 0085
// decision 13), keyed by binding_row. keys forget names a lost epoch 0 password by EpochRow(agent, 0).
func SealedColumns() []sealed.Column {
	lost := sealed.Lost{Mark: sealed.MarkLost, Summary: "homeRepositories"}
	return []sealed.Column{
		{
			Table: Table, Column: Column, Key: "agent_id", Agent: "agent_id", Lost: lost, Secrets: sealed.WholeSecret,
			LostName: func(_, agent string) string { return EpochRow(agent, 0) },
		},
		{Table: EpochsTable, Column: Column, Key: "binding_row", Agent: "agent_id", Lost: lost, Secrets: sealed.WholeSecret},
	}
}

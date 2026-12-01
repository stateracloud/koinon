// SPDX-License-Identifier: Apache-2.0

package remoteagents

import "github.com/stateracloud/koinon/internal/sealed"

// SealedColumns declares the column of this package that holds envelopes (ADR 0131): remote A2A agent
// credentials (ADR 0123 decision 9).
func SealedColumns() []sealed.Column {
	return []sealed.Column{
		{Table: Table, Column: CredentialColumn, Lost: sealed.Lost{Mark: sealed.MarkLost, Summary: "remoteAgents"}, Secrets: sealed.WholeSecret},
	}
}

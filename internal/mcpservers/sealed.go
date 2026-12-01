// SPDX-License-Identifier: Apache-2.0

package mcpservers

import (
	"github.com/stateracloud/koinon/internal/mcpcredfile"
	"github.com/stateracloud/koinon/internal/sealed"
)

// SealedColumns declares the column of this package that holds envelopes (ADR 0131): remote MCP server
// credentials (ADR 0057).
func SealedColumns() []sealed.Column {
	return []sealed.Column{
		{Table: mcpcredfile.ServersTable, Column: mcpcredfile.CredentialColumn, Lost: sealed.Lost{Mark: sealed.MarkLost, Summary: "mcpServers"}, Secrets: sealed.WholeSecret},
	}
}

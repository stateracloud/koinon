// SPDX-License-Identifier: Apache-2.0

package tracedest

import "github.com/stateracloud/koinon/internal/sealed"

// SealedColumns declares the columns of this package that hold envelopes (ADR 0131), the credentials of
// run-trace destinations (ADR 0074): the org's, and the platform's single row. The platform's belong to no
// org, so the trace router does not scrub them.
func SealedColumns() []sealed.Column {
	return []sealed.Column{
		{Table: DestinationsTable, Column: CredentialsColumn, Lost: sealed.Lost{Mark: sealed.MarkLost, Summary: "traceDestinations"}, Secrets: sealed.StringFieldSecrets},
		{Table: PlatformTable, Column: CredentialsColumn, Platform: true, Lost: sealed.Lost{
			Mark: sealed.MarkLost, Summary: "platformTraceDestination",
			Notice: "The platform's trace destination lost its credentials: a platform admin enters them again. (Recorded in the install audit log.)",
		}},
	}
}

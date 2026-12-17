// SPDX-License-Identifier: Apache-2.0

package egressclass

import "github.com/stateracloud/koinon/internal/db/store"

// MarkOfRow reads the home mark of a sandbox row (migration 00161).
func MarkOfRow(sb store.AgentSandbox) HomeMark {
	return HomeMark{
		Held:           MarkOf(sb.PrivateDataHeld.Valid, sb.PrivateDataHeld.Bool),
		HeldGeneration: sb.PrivateDataGeneration.String,
		Next:           MarkOf(sb.PrivateDataNext.Valid, sb.PrivateDataNext.Bool),
	}
}

// HomeOfRow is what the present home of a sandbox row has held.
func HomeOfRow(sb store.AgentSandbox) HomeState {
	return MarkOfRow(sb).State(sb.HomeGeneration.String)
}

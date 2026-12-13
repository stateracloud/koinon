// SPDX-License-Identifier: Apache-2.0

package mcpguard

import (
	"encoding/json"
	"fmt"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/leakguard"
	"github.com/stateracloud/koinon/internal/sinkclass"
)

// SetFeedPolled sets a function the guard runs before each step of its wait for agentd's feed.
func SetFeedPolled(g *Guard, f func()) { g.feedPolled = f }

// ServerOf is serverOf, for the spec that keeps the guard's server row equal to the table.
var ServerOf = serverOf

// DecideSearch decides a clean search of a session that holds both legs, in a run that has already
// made the given number of searches.
func DecideSearch(g *Guard, made int) (Verdict, error) {
	st := leakguard.NewRunState()
	if err := json.Unmarshal(fmt.Appendf(nil, `{"searchCalls":%d}`, made), st); err != nil {
		return Verdict{}, err
	}
	srv := store.McpServer{Kind: store.McpServerKindSearch}
	f := Facts{Class: sinkclass.ExternalLow, BothLegs: true, Taint: leakguard.Decision{Allow: true, Reason: leakguard.ReasonPass}, Search: true}
	v, _ := g.decideExternalLow(st, 0, false, srv, sinkclass.Declaration{}, Args{Payload: []string{"weather"}}, f)
	return v, nil
}

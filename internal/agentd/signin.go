// SPDX-License-Identifier: Apache-2.0

package agentd

// Parking on an MCP sign-in that cannot be used (ADR 0096, amendment of 2026-12-09, A3.1; issue #1801). Before
// the waits for the model and the sandbox, a run whose agent may use a server with a sign-in that is not `active`
// parks on it. During a turn, a tool result with the clean sign-in error of the gateway marks the turn; its end
// parks the run when a stored sign-in of the agent's servers is not `active` (runoutcome.EndTurn). The text of a
// tool result is only that hint: the park follows the stored state, so a server cannot park a run by sending it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/runoutcome"
)

// signInRefusalText starts the clean error of a call that the gateway refused for a sign-in.
var signInRefusalText = []byte(gateway.ReasonAuthorizationRequired + ": ")

// parkedOnSignIn ends execute: the run parks on the sign-in of w instead of starting.
type parkedOnSignIn struct{ w runoutcome.SignInWait }

func (p *parkedOnSignIn) Error() string {
	return "the run waits for a sign-in to the MCP server " + p.w.ServerName
}

// checkSignIns is the check before the sandbox: the first sign-in of the agent's servers that cannot be used parks
// the run.
func (r *runner) checkSignIns(ctx context.Context) error {
	waits, err := runoutcome.UnusableSignIns(ctx, r.q, r.run.OrgID, r.run.AgentID)
	if err != nil {
		return r.dbErr(ctx, "check the sign-ins of the agent's MCP servers", err)
	}
	if len(waits) == 0 {
		return nil
	}
	return &parkedOnSignIn{w: waits[0]}
}

// noteSignInRefusal marks the turn when a tool update holds the clean sign-in error of the gateway. A replayed
// update is not of this turn.
func (r *runner) noteSignInRefusal(update []byte) {
	if !r.replaying.Load() && bytes.Contains(update, signInRefusalText) {
		r.signInRefused.Store(true)
	}
}

// signInParkServer reads the last park of the run: when it was a park on a sign-in, it returns the name of the server
// and true.
func (r *runner) signInParkServer(ctx context.Context) (string, bool, error) {
	ev, err := r.q.GetLatestRunEventOfKind(ctx, store.GetLatestRunEventOfKindParams{OrgID: r.run.OrgID, RunID: r.run.ID, Kind: runoutcome.KindParked})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	} else if err != nil {
		return "", false, r.dbErr(ctx, "read the park of the run", err)
	}
	var p struct {
		Reason     string `json:"reason"`
		ServerName string `json:"mcpServerName"`
	}
	if json.Unmarshal(ev.Payload, &p) != nil || p.Reason != string(store.RunParkReasonAuthorizationRequired) {
		return "", false, nil
	}
	return p.ServerName, true, nil
}

// parkNote is the note that opens the prompt of a resumed park, before the outcomes of its decided requests. A run
// that parked on a sign-in last gets the note that names the server; when the agent also has decided requests it
// has not seen, the note of the outcomes follows it.
func parkNote(server string, onSignIn bool, outcomes string) string {
	switch {
	case onSignIn && outcomes == "":
		return signInResumeNote(server)
	case onSignIn:
		return signInResumeNote(server) + "\n\n" + parkResumeNote
	}
	return parkResumeNote
}

// signInResumeNote opens the prompt of a run that resumes after a sign-in to the server name.
func signInResumeNote(name string) string {
	return "[Koinon] Your run was paused because the sign-in to the MCP server " + quoteOutside(name) +
		" could not be used. A person signed in again, or the server was removed, and your run has now resumed. " +
		"Call the tools you need again."
}

// SPDX-License-Identifier: Apache-2.0

package mcpguard

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// GatewayGuard adapts Guard to mcpgateway.Guard for Koinon's own MCP gateway (ADR 0097 decision 5, #278).
// It is the Guard's decision table and Postgres state: the gateway calls it in process, so there is
// no network hop per call.
//
//   - CheckCall is the request-side check of a tools/call (Guard.Check: sink class, URL rule, text
//     match, byte count, the person's approval). A call that needs a person's decision is parked with
//     the Guard's Approve function: in koinon-gateway it asks koinon-api to record the approval
//     (package gateway/approvalroute, #1301). Without one, or when it fails, the call is refused.
//   - Inspect sees every raw message. A tools/call result or error records its legs and fingerprints
//     (Guard.CheckResult); a message of a kind the guard has no reading for, and a reply it cannot match
//     to a call, takes both legs on the session (Guard.CheckUnseen, #254). The results of initialize
//     and ping, and the notifications the gateway does not forward, set no leg.
//   - Violation taints the session of a server that ignored what the gateway advertised.
//   - Loaded is an error until Load has reached the database: the gateway closes every route
//     meanwhile (ADR 0120 section 2).
type GatewayGuard struct {
	g      *Guard
	pool   *pgxpool.Pool
	log    *slog.Logger
	loaded atomic.Bool
}

var (
	_ mcpgateway.Guard             = (*GatewayGuard)(nil)
	_ mcpgateway.CallChecker       = (*GatewayGuard)(nil)
	_ mcpgateway.LoadChecker       = (*GatewayGuard)(nil)
	_ mcpgateway.ViolationReporter = (*GatewayGuard)(nil)
)

// NewGatewayGuard returns the adapter. The route stays closed until Load succeeds.
func NewGatewayGuard(g *Guard, log *slog.Logger) *GatewayGuard {
	if log == nil {
		log = slog.Default()
	}
	return &GatewayGuard{g: g, pool: g.pool, log: log}
}

// ErrNotLoaded is what Loaded returns before Load has reached the database.
var ErrNotLoaded = errors.New("mcpguard: the guard has not reached its database")

// Load checks that the guard's database answers, and opens the route. It does not close it again
// on a later error: a decision that cannot be recorded is refused on its own (fail closed).
func (a *GatewayGuard) Load(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := a.pool.Ping(ctx); err != nil {
		return err
	}
	// A ping proves the login and TLS only. The grants (migrations.GrantGateway) are what let the guard
	// read its tables and write the call log: without them every call is refused, so the route stays
	// closed and the log says why.
	var ok bool
	if err := a.pool.QueryRow(ctx, `SELECT has_column_privilege(current_user, 'mcp_servers', 'id', 'SELECT')
		AND has_column_privilege(current_user, 'connections', 'secret_fingerprint', 'SELECT')
		AND has_table_privilege(current_user, 'leak_guard_sessions', 'INSERT')
		AND has_table_privilege(current_user, 'mcp_call_log', 'INSERT')`).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errors.New("mcpguard: the database login lacks the gateway grants (run koinon-api migrate --grants-only)")
	}
	a.loaded.Store(true)
	return nil
}

// Loaded implements mcpgateway.LoadChecker.
func (a *GatewayGuard) Loaded() error {
	if !a.loaded.Load() {
		return ErrNotLoaded
	}
	return nil
}

// CheckCall implements mcpgateway.CallChecker.
func (a *GatewayGuard) CheckCall(ctx context.Context, c mcpgateway.Call) mcpgateway.Verdict {
	out := a.g.Check(ctx, Call{Target: c.Target, Agent: c.Agent.String(), Tool: c.Tool, Arguments: c.Arguments})
	if out.Verdict.Action == Pass {
		return mcpgateway.Verdict{}
	}
	return mcpgateway.Verdict{Refuse: true, Reason: out.Text}
}

// Inspect implements mcpgateway.Guard.
func (a *GatewayGuard) Inspect(ctx context.Context, m mcpgateway.Message) mcpgateway.Verdict {
	if m.Dir == mcpgateway.ToUpstream {
		// The gateway's own requests: the call check ran before the call, and the method list is the
		// gateway's. Nothing comes into the agent's session by this direction.
		return mcpgateway.Verdict{}
	}
	agent := m.Agent.String()
	switch m.Kind {
	case mcpgateway.KindResult, mcpgateway.KindError:
		switch m.Method {
		case "tools/call":
			if m.Tool == "" {
				return a.unseen(ctx, agent, m)
			}
			// An error reply reaches the agent too, and a server can quote private text in its message,
			// so the whole error body is fingerprinted like a result (#254).
			result := m.Raw
			if m.Kind == mcpgateway.KindResult {
				result = resultOf(m.Raw)
			}
			err := a.g.CheckResult(ctx, Result{Target: m.Target, Agent: agent, Tool: m.Tool, Result: result})
			return a.verdict(err, "result", m)
		case "tools/list":
			// What a list brings into the session is decided by CheckToolList, on the list the gateway
			// serves. A result that is not a list at all is one the guard cannot read: both legs, and the
			// list is not served either (fail closed, #1132).
			if m.Kind == mcpgateway.KindResult && !readableToolList(resultOf(m.Raw)) {
				return a.unseen(ctx, agent, m)
			}
			return mcpgateway.Verdict{}
		case "initialize", "ping":
			return mcpgateway.Verdict{}
		}
		// No request of ours is behind it, or a method the guard does not read.
		return a.unseen(ctx, agent, m)
	case mcpgateway.KindNotification:
		if m.Method == "notifications/progress" && m.Tool != "" {
			// The gateway relays this one to the agent's call of m.Tool (#1744): its message is server text
			// in the session, so it sets the legs a result of the tool sets, and its fingerprints are kept.
			err := a.g.CheckProgress(ctx, Result{Target: m.Target, Agent: agent, Tool: m.Tool, Result: progressMessageOf(m.Raw)})
			return a.verdict(err, "progress", m)
		}
		// No leg is set: the gateway relays no other notification of a server to the agent, and no progress
		// notification without a call (Tool is empty). A slice that relays another one (log) puts server text
		// into the session and must revisit this line.
		return mcpgateway.Verdict{}
	case mcpgateway.KindRequest:
		switch m.Method {
		case "ping", "roots/list":
			return mcpgateway.Verdict{}
		}
		return a.unseen(ctx, agent, m)
	}
	return a.unseen(ctx, agent, m)
}

// Violation implements mcpgateway.ViolationReporter: a server that ignored what it was told takes both
// legs on the session, so the run is no longer trusted (ADR 0097 decision 5).
func (a *GatewayGuard) Violation(ctx context.Context, m mcpgateway.Message, v mcpgateway.Violation) {
	a.log.Warn("mcp server ignored what the gateway advertised", "target", m.Target, "violation", string(v))
	if err := a.g.CheckUnseen(ctx, m.Agent.String(), m.Target, m.Raw); err != nil {
		a.log.Error("mcp guard: recording a violation failed", "target", m.Target, "err", err)
	}
}

func (a *GatewayGuard) unseen(ctx context.Context, agent string, m mcpgateway.Message) mcpgateway.Verdict {
	return a.verdict(a.g.CheckUnseen(ctx, agent, m.Target, m.Raw), "unseen", m)
}

// verdict turns the guard's error into a refusal. The reason is the guard's fixed text, never the error.
func (a *GatewayGuard) verdict(err error, what string, m mcpgateway.Message) mcpgateway.Verdict {
	if err == nil {
		return mcpgateway.Verdict{}
	}
	text, ok := RefusalText(err)
	if !ok {
		a.log.Error("mcp guard: recording a message failed", "what", what, "target", m.Target, "err", err)
		text = "withheld by the leak guard: it could not record this reply (an internal error); try again later"
	}
	return mcpgateway.Verdict{Refuse: true, Reason: text}
}

// progressMessageOf is the message of a progress notification, as a JSON string, or nil when it has none.
func progressMessageOf(raw []byte) json.RawMessage {
	var n struct {
		Params struct {
			Message string `json:"message"`
		} `json:"params"`
	}
	if json.Unmarshal(raw, &n) != nil || n.Params.Message == "" {
		return nil
	}
	out, err := json.Marshal(n.Params.Message)
	if err != nil {
		return nil
	}
	return out
}

// resultOf is the "result" member of a JSON-RPC response, or nil.
func resultOf(raw []byte) json.RawMessage {
	var r struct {
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return nil
	}
	return r.Result
}

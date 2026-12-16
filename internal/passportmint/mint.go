// SPDX-License-Identifier: Apache-2.0

package passportmint

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/agentconfig"
	"github.com/stateracloud/koinon/internal/budget"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/money"
)

// The fixed reasons of a refusal (P2.2). Each is low-cardinality text: a log field, a metric label or a code of
// the Mint call may hold it.
const (
	// AgentArchived: the agent is archived.
	AgentArchived = "agent_archived"
	// AgentPaused: the agent does not run now. Its status is not active (a draft), or its run is parked.
	AgentPaused = "agent_paused"
	// OverBudget: a limit is reached: the run's spend limit, the agent's daily limit, the org's monthly cap or
	// the platform ceiling (package budget).
	OverBudget = "over_budget"
	// RunEnded: the run succeeded, failed or was canceled.
	RunEnded = "run_ended"
	// ScopeRevoked: the approval scope is revoked or expired, is not a scope of the agent, or is unknown.
	ScopeRevoked = "scope_revoked"
	// AudienceRefused: the audience is not one known audience of the org (ErrAudienceRefused).
	AudienceRefused = "audience_refused"
)

// ErrRefused matches every refusal of Mint. Reason gives its fixed reason.
var ErrRefused = errors.New("passportmint: the mint is refused")

type refused struct{ reason string }

func (e *refused) Error() string { return "passportmint: the mint is refused: " + e.reason }

func (e *refused) Is(target error) bool { return target == ErrRefused }

// Reason is the fixed reason of a refusal of Mint, or "" for any other error.
func Reason(err error) string {
	var r *refused
	if errors.As(err, &r) {
		return r.reason
	}
	return ""
}

// Refused returns the refusal with the reason reason, as Mint returns it. A stand-in of the token service uses
// it.
func Refused(reason string) error { return &refused{reason} }

func refuse(reason string) error { return Refused(reason) }

// MintRequest is what koinon-gateway asks for (P2.1): the actor from its State, one audience and one scope.
// koinon-api reads the rest from its own records: the run's task, the task's requester and the agent version.
type MintRequest struct {
	// Org and Agent are UUIDs. Run is a UUID, or empty when the actor has no run.
	Org, Agent, Run string
	// Audience is the one audience.
	Audience string
	// Scope is the scope claim, at most MaxScope bytes, or empty.
	Scope string
	// Tool is the called tool, on a ScopeToolsCall request only (Request.Tool).
	Tool string
	// ApprovalScope is the UUID of the approval scope that the call runs under, or empty.
	ApprovalScope string
}

// Mint checks r against koinon-api's records, builds the claims and writes one mint row (P2.2, P2.6). It
// returns ErrRefused with a fixed reason (Reason) when the agent, the run, the budget, the approval scope or the
// audience does not allow a passport, and ErrInvalidRequest when r names no actor of the records. A refusal
// gives no payload and writes no row.
func (s *Service) Mint(ctx context.Context, r MintRequest) (Minted, error) {
	org, ok1 := parseUUID(r.Org)
	agentID, ok2 := parseUUID(r.Agent)
	if !ok1 || !ok2 {
		return Minted{}, ErrInvalidRequest
	}
	q := store.New(s.db)
	agent, err := q.GetAgent(ctx, store.GetAgentParams{OrgID: org, ID: agentID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Minted{}, ErrInvalidRequest
	case err != nil:
		return Minted{}, fmt.Errorf("passportmint: read the agent: %w", err)
	}
	switch agent.Status {
	case store.AgentStatusArchived:
		return Minted{}, refuse(AgentArchived)
	case store.AgentStatusActive:
	default:
		return Minted{}, refuse(AgentPaused)
	}

	claims := Request{Org: r.Org, Agent: r.Agent, Audience: r.Audience, Scope: r.Scope, Tool: r.Tool}
	versionID := agent.ActiveVersionID
	var run *store.Run
	if r.Run != "" {
		id, ok := parseUUID(r.Run)
		if !ok {
			return Minted{}, ErrInvalidRequest
		}
		got, err := q.GetRun(ctx, store.GetRunParams{OrgID: org, ID: id})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return Minted{}, ErrInvalidRequest
		case err != nil:
			return Minted{}, fmt.Errorf("passportmint: read the run: %w", err)
		}
		if got.AgentID != agentID {
			return Minted{}, ErrInvalidRequest
		}
		switch got.State {
		case store.RunStateSucceeded, store.RunStateFailed, store.RunStateCanceled:
			return Minted{}, refuse(RunEnded)
		case store.RunStateParked:
			return Minted{}, refuse(AgentPaused)
		}
		run, versionID = &got, got.AgentVersionID
		claims.Run = r.Run
		if err := s.requester(ctx, q, got, &claims); err != nil {
			return Minted{}, err
		}
	}

	if r.ApprovalScope != "" {
		if err := s.scope(ctx, q, org, agentID, r.ApprovalScope); err != nil {
			return Minted{}, err
		}
	}

	fallback := money.USD(0)
	if versionID.Valid {
		v, err := q.GetAgentVersion(ctx, store.GetAgentVersionParams{OrgID: org, ID: versionID})
		if err != nil {
			return Minted{}, fmt.Errorf("passportmint: read the agent version: %w", err)
		}
		claims.AgentVersion = int64(v.Version)
		cfg, err := agentconfig.Parse(v.Config)
		if err != nil {
			return Minted{}, fmt.Errorf("passportmint: read the agent version: %w", err)
		}
		fallback = money.FromCents(cfg.Limits.SpendUSD.Cents())
	}
	if over, err := s.overBudget(ctx, q, org, agentID, fallback, run); err != nil {
		return Minted{}, err
	} else if over {
		return Minted{}, refuse(OverBudget)
	}

	m, err := s.Claims(ctx, claims)
	switch {
	case errors.Is(err, ErrAudienceRefused):
		return Minted{}, refuse(AudienceRefused)
	case err != nil:
		return Minted{}, err
	}
	row := store.InsertPassportMintParams{
		Jti: m.ID, OrgID: org, AgentID: agentID, Audience: r.Audience,
		IssuedAt:  pgtype.Timestamptz{Time: m.IssuedAt, Valid: true},
		ExpiresAt: pgtype.Timestamptz{Time: m.Expiry, Valid: true},
	}
	if run != nil {
		row.RunID = run.ID
	}
	if err := q.InsertPassportMint(ctx, row); err != nil {
		return Minted{}, fmt.Errorf("passportmint: write the mint row: %w", err)
	}
	return m, nil
}

// requester sets the task and its requester (decision 3: user, trigger or agent, from the task's creator).
func (s *Service) requester(ctx context.Context, q *store.Queries, run store.Run, c *Request) error {
	if !run.TaskID.Valid {
		return nil
	}
	t, err := q.GetTask(ctx, store.GetTaskParams{OrgID: run.OrgID, ID: run.TaskID})
	if err != nil {
		return fmt.Errorf("passportmint: read the task: %w", err)
	}
	c.Task = uuidText(t.ID)
	switch t.CreatedByKind {
	case store.TaskCreatorKindUser:
		c.RequestedBy = Principal{Kind: string(t.CreatedByKind), ID: uuidText(t.CreatedByUserID)}
	case store.TaskCreatorKindAgent:
		c.RequestedBy = Principal{Kind: string(t.CreatedByKind), ID: uuidText(t.CreatedByAgentID)}
	case store.TaskCreatorKindTrigger:
		c.RequestedBy = Principal{Kind: string(t.CreatedByKind), ID: uuidText(t.CreatedByTriggerID)}
	}
	return nil
}

// scope refuses an approval scope that is not live for the agent now (decision 9).
func (s *Service) scope(ctx context.Context, q *store.Queries, org, agent pgtype.UUID, id string) error {
	sid, ok := parseUUID(id)
	if !ok {
		return ErrInvalidRequest
	}
	sc, err := q.GetApprovalScope(ctx, store.GetApprovalScopeParams{OrgID: org, ID: sid})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return refuse(ScopeRevoked)
	case err != nil:
		return fmt.Errorf("passportmint: read the approval scope: %w", err)
	}
	if sc.AgentID != agent || sc.RevokedAt.Valid || !sc.ExpiresAt.Valid || !sc.ExpiresAt.Time.After(s.now()) {
		return refuse(ScopeRevoked)
	}
	return nil
}

// overBudget tells whether a limit of the run, the agent or the org is reached now, as the ledger and koinon-agentd
// read them (budget.Compute, Status.WithRun).
func (s *Service) overBudget(ctx context.Context, q *store.Queries, org, agent pgtype.UUID, fallback money.USD, run *store.Run) (bool, error) {
	now := s.now()
	st, err := budget.Compute(ctx, q, org, agent, fallback, now)
	if err != nil {
		return false, fmt.Errorf("passportmint: read the budgets: %w", err)
	}
	if run != nil {
		if st, err = st.WithRun(ctx, q, *run); err != nil {
			return false, fmt.Errorf("passportmint: read the run's spend: %w", err)
		}
	}
	_, reached := st.Pick(now)
	return reached, nil
}

func parseUUID(s string) (pgtype.UUID, bool) {
	u, err := uuid.Parse(s)
	if err != nil {
		return pgtype.UUID{}, false
	}
	return pgtype.UUID{Bytes: u, Valid: true}, true
}

func uuidText(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	return uuid.UUID(u.Bytes).String()
}

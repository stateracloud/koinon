// SPDX-License-Identifier: Apache-2.0

package passportmint

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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
	// ApprovalRefused: the approval of an executor's call is not approved now, already ran, or is for another
	// server, tool or arguments (ADR 0073 amendment 2026-12-14, D3.5).
	ApprovalRefused = "approval_refused"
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
	// Approval is the UUID of the approval of an executor's call (D3), or empty. With it the request names no
	// Agent, Run or ApprovalScope: the token service reads them from the approval row. ArgsSHA256 is then the hex
	// SHA-256 of the canonical arguments of the call that the gateway received.
	Approval, ArgsSHA256 string
	// Discovery asks for the discovery passport of the prober (D5.2): no Agent, Run, Tool, Approval or
	// ApprovalScope, Scope tools/list, and an audience that is an org's server of Org.
	Discovery bool
}

// ProberSubject is the fixed subject name of the prober's discovery passport (D5.2).
const ProberSubject = "mcp-probe"

// ExecutorName is the fixed name of Koinon's executor of approved calls, the subject in act (D3.6).
const ExecutorName = "mcp-exec"

// Mint checks r against koinon-api's records, builds the claims and writes one mint row (P2.2, P2.6). It
// returns ErrRefused with a fixed reason (Reason) when the agent, the run, the budget, the approval scope or the
// audience does not allow a passport, and ErrInvalidRequest when r names no actor of the records. A refusal
// gives no payload and writes no row.
func (s *Service) Mint(ctx context.Context, r MintRequest) (Minted, error) {
	q := store.New(s.db)
	if r.Discovery {
		return s.discovery(ctx, q, r)
	}
	var approval *store.ApprovalRequest
	if r.Approval != "" {
		row, err := s.approval(ctx, q, r)
		if err != nil {
			return Minted{}, err
		}
		approval = &row
		r.Agent, r.Run, r.ApprovalScope = uuidText(row.AgentID), uuidText(row.RunID), uuidText(row.ScopeID)
	}
	org, ok1 := parseUUID(r.Org)
	agentID, ok2 := parseUUID(r.Agent)
	if !ok1 || !ok2 {
		return Minted{}, ErrInvalidRequest
	}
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
			// The run of an approved call stays parked while the call runs (D3.4).
			if approval == nil || got.ID != approval.RunID || got.ParkReason.RunParkReason != store.RunParkReasonApproval {
				return Minted{}, refuse(AgentPaused)
			}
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
	if approval != nil {
		if err := s.approvalClaims(ctx, q, *approval, &claims); err != nil {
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
		Scope: optText(claims.Scope), Tool: optText(claims.Tool),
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

// approval reads and checks the approval of an executor's request (D3.2, D3.3): approved and not run, of the org,
// for the server of the audience, the tool and the arguments. Any mismatch is ApprovalRefused.
func (s *Service) approval(ctx context.Context, q *store.Queries, r MintRequest) (store.ApprovalRequest, error) {
	org, ok1 := parseUUID(r.Org)
	id, ok2 := parseUUID(r.Approval)
	if !ok1 || !ok2 || r.Agent != "" || r.Run != "" || r.ApprovalScope != "" || r.Scope != ScopeToolsCall || r.Tool == "" || r.ArgsSHA256 == "" {
		return store.ApprovalRequest{}, ErrInvalidRequest
	}
	row, err := q.GetApprovalRequest(ctx, store.GetApprovalRequestParams{OrgID: org, ID: id})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return store.ApprovalRequest{}, refuse(ApprovalRefused)
	case err != nil:
		return store.ApprovalRequest{}, fmt.Errorf("passportmint: read the approval: %w", err)
	}
	name, ok := strings.CutPrefix(row.Target, approvalConnector+":")
	if row.Status != store.ApprovalStatusApproved || row.Connector != approvalConnector || !ok || name == "" ||
		row.Tool != r.Tool || row.ArgsSha256 != r.ArgsSHA256 || !row.RunID.Valid {
		return store.ApprovalRequest{}, refuse(ApprovalRefused)
	}
	found, err := s.exists(ctx, `SELECT EXISTS (SELECT 1 FROM mcp_servers WHERE org_id = $1 AND name = $2 AND url = $3 AND removed_at IS NULL)`, row.OrgID, name, r.Audience)
	if err != nil {
		return store.ApprovalRequest{}, err
	}
	if !found {
		return store.ApprovalRequest{}, refuse(ApprovalRefused)
	}
	return row, nil
}

// approvalConnector is the connector of an approval of an org's MCP server (mcpask.ConnectorID): its target is
// "mcp:<server name>".
const approvalConnector = "mcp"

// approvalClaims sets act and the approval claim of an approval passport (D3.6).
func (s *Service) approvalClaims(ctx context.Context, q *store.Queries, row store.ApprovalRequest, c *Request) error {
	a := &Approval{Decision: string(row.Decision), ArgsSHA256: row.ArgsSha256}
	if row.Decision == store.ApprovalDecisionAsk {
		for _, u := range []pgtype.UUID{row.FirstApprover, row.DecidedBy} {
			if v := uuidText(u); v != "" && !slices.Contains(a.Approvers, v) {
				a.Approvers = append(a.Approvers, v)
			}
		}
	}
	if row.ScopeID.Valid {
		sc, err := q.GetApprovalScope(ctx, store.GetApprovalScopeParams{OrgID: row.OrgID, ID: row.ScopeID})
		if err != nil {
			return fmt.Errorf("passportmint: read the approval scope: %w", err)
		}
		a.Scope = &ApprovalScope{ID: uuidText(sc.ID), Kind: string(sc.Kind), Expiry: sc.ExpiresAt.Time.Unix()}
	}
	c.Act, c.Approval = ExecutorName, a
	return nil
}

// discovery mints the prober's discovery passport (D5.2): the fixed subject, the org and scope tools/list, for an
// org's server of the org only. Its mint row names no agent and no run.
func (s *Service) discovery(ctx context.Context, q *store.Queries, r MintRequest) (Minted, error) {
	org, ok := parseUUID(r.Org)
	if !ok || r.Agent != "" || r.Run != "" || r.Tool != "" || r.Approval != "" || r.ApprovalScope != "" || r.Scope != ScopeList {
		return Minted{}, ErrInvalidRequest
	}
	m, err := s.Claims(ctx, Request{Org: r.Org, Audience: r.Audience, Scope: r.Scope, Discovery: true})
	switch {
	case errors.Is(err, ErrAudienceRefused):
		return Minted{}, refuse(AudienceRefused)
	case err != nil:
		return Minted{}, err
	}
	if m.Kind != OrgServer {
		return Minted{}, refuse(AudienceRefused)
	}
	if err := q.InsertPassportMint(ctx, store.InsertPassportMintParams{
		Jti: m.ID, OrgID: org, Audience: r.Audience, Scope: optText(r.Scope),
		IssuedAt:  pgtype.Timestamptz{Time: m.IssuedAt, Valid: true},
		ExpiresAt: pgtype.Timestamptz{Time: m.Expiry, Valid: true},
	}); err != nil {
		return Minted{}, fmt.Errorf("passportmint: write the mint row: %w", err)
	}
	return m, nil
}

// optText is v as a column that may be NULL: NULL when v is empty, as the claim is then absent (P5.3).
func optText(v string) pgtype.Text { return pgtype.Text{String: v, Valid: v != ""} }

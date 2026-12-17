// SPDX-License-Identifier: Apache-2.0

// Package passportmint is the token service of the agent passport in koinon-api (ADR 0073, amendment of
// 2026-12-10, P2, P4, P5). It decides the kind of an audience from its own records, and builds the claims of a
// passport: the payload that koinon-gateway checks and signs. It never signs and never sees a passport.
//
// An audience is an org's server only when it equals the canonical URL (mcp_servers.url) of a server of that
// org that is not removed. It is Koinon's own only when it is in the fixed list of Koinon's own tool server
// audiences ([Audiences]). Any other audience is refused (P2.3).
//
// For an org's server, sub and the IDs in the Koinon claims are pairwise values (P4.1, P4.2) under the
// install's pairwise secret. For Koinon's own servers the claims hold the internal IDs and sub is
// koinon:<org>:<agent> (P4.3).
package passportmint

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/project"
)

// Limits of a passport (ADR 0073 decision 5, P5.4).
const (
	// DefaultLifetime is the lifetime of a passport when Config.Lifetime is zero.
	DefaultLifetime = 300 * time.Second
	// MaxLifetime is the longest lifetime. It is the limit of the verifier.
	MaxLifetime = passport.MaxLifetime
	// MaxScope is the longest scope claim in bytes.
	MaxScope = 1024
	// MaxTool is the longest tool claim in bytes: the longest tool name of the MCP specification (2025-11-25).
	MaxTool = 128
	// ScopeToolsCall is the scope of a passport for one tool call, the only scope that takes a tool
	// (ADR 0073 amendment 2026-12-14, D4).
	ScopeToolsCall = "tools/call"
	// ScopeList is the scope of a passport for a tools/list (D4.1).
	ScopeList = "tools/list"
)

// Errors of Claims. #1847 maps them to the fixed refusal reasons of the Mint call.
var (
	// ErrAudienceRefused means the audience is not one audience of an org's server or of Koinon's own servers
	// for the org: no audience, a wildcard, more than one audience, or an unknown one.
	ErrAudienceRefused = errors.New("passportmint: the audience is refused")
	// ErrScopeTooLong means the scope is longer than MaxScope.
	ErrScopeTooLong = errors.New("passportmint: the scope is longer than 1 KiB")
	// ErrInvalidRequest means the request names no actor of koinon-api's records: an org, agent, run or approval
	// scope ID that is not a UUID, an unknown agent or run, or a run of another agent.
	ErrInvalidRequest = errors.New("passportmint: the request has no valid org or agent")
)

// AudienceKind is the kind of an audience.
type AudienceKind int

// The kinds of an accepted audience.
const (
	// OrgServer is the canonical URL of an MCP server of the org: the claims hold pairwise values.
	OrgServer AudienceKind = iota + 1
	// KoinonOwn is one of Koinon's own tool servers: the claims hold the internal IDs.
	KoinonOwn
)

// Audiences are the URLs of Koinon's own tool servers as koinon-gateway reaches them: the same three settings
// that koinon-reconciler gives koinon-gateway (P2.3). An empty URL adds no audience.
type Audiences struct {
	// GitHubTools is the GitHub tools server (github-tools-url).
	GitHubTools string
	// KoinonTools is Koinon's agent tools in koinon-api (koinon-tools-url).
	KoinonTools string
	// MCPAsk is the base URL of the approval-gated proxy (mcp-ask-url). The audience of the proxy of an org's
	// server named n is MCPAsk without a trailing slash, then "/" and n. It is Koinon's own only for the org of
	// that server.
	MCPAsk string
}

// Config configures a Service.
type Config struct {
	// DB is koinon-api's pool.
	DB DB
	// Keys opens and seals the pairwise secret under the KEK. Without them only Koinon's own audiences work.
	Keys Keys
	// Issuer is the install's issuer, the origin of --public-url (passport.IssuerOf).
	Issuer string
	// Lifetime is exp - iat: whole seconds, at most MaxLifetime. Zero means DefaultLifetime.
	Lifetime time.Duration
	// Audiences are Koinon's own tool server audiences.
	Audiences Audiences
	// Now is the clock. Nil means time.Now. It is for tests.
	Now func() time.Time
}

// Service builds the claims of passports. It is safe for concurrent use.
type Service struct {
	db        DB
	keys      Keys
	issuer    string
	lifetime  time.Duration
	audiences Audiences
	now       func() time.Time
}

// New returns a Service for cfg.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil {
		return nil, errors.New("passportmint: the token service needs a database")
	}
	if cfg.Issuer == "" || passport.IssuerOf(cfg.Issuer) != cfg.Issuer {
		return nil, fmt.Errorf("passportmint: the issuer %q is not an origin (scheme and host only)", cfg.Issuer)
	}
	life := cfg.Lifetime
	if life == 0 {
		life = DefaultLifetime
	}
	if life < time.Second || life > MaxLifetime || life%time.Second != 0 {
		return nil, fmt.Errorf("passportmint: the passport lifetime %s is not 1 s to %s in whole seconds", life, MaxLifetime)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	keys := cfg.Keys
	if noKeys(keys) {
		keys = nil
	}
	return &Service{db: cfg.DB, keys: keys, issuer: cfg.Issuer, lifetime: life, audiences: cfg.Audiences, now: now}, nil
}

// Principal is who asked for the work: its kind stays clear, its ID is pairwise for an org's server.
type Principal struct {
	Kind, ID string
}

// Request is what a passport is for: the actor (from the gateway's State) and one audience and scope (P2.1).
type Request struct {
	// Org and Agent are UUIDs. They are required.
	Org, Agent string
	// AgentVersion is the version number of the agent, or zero.
	AgentVersion int64
	// Run and Task are the IDs of the run and the task, or empty.
	Run, Task string
	// RequestedBy is who asked for the work, or zero.
	RequestedBy Principal
	// Audience is the one audience, as one string.
	Audience string
	// Scope is at most MaxScope bytes, or empty.
	Scope string
	// Tool is the exact name of the called tool, at most MaxTool bytes, on a ScopeToolsCall passport only.
	Tool string
	// Act is the subject of the party that acts for the agent (RFC 8693 act), or empty. It is a fixed name, not an
	// internal ID (ADR 0073 amendment 2026-12-14, D3.6).
	Act string
	// Approval is the decision that an approved call runs under, or nil.
	Approval *Approval
	// Discovery makes the prober's discovery passport (D5.2): Agent is empty, and the subject is ProberSubject.
	Discovery bool
}

// Approval is the approval claim (D3.6). Approvers and Scope.ID are internal IDs, pairwise on an org's server.
type Approval struct {
	// Decision is "ask" (a person decided) or "allow" (an approval scope or the Trusted preset did).
	Decision string
	// Approvers are the user IDs of the people who approved; none for "allow".
	Approvers []string
	// Scope is the approval scope the call ran under, or nil.
	Scope *ApprovalScope
	// ArgsSHA256 is the hex SHA-256 of the canonical arguments.
	ArgsSHA256 string
}

// ApprovalScope is the approval scope of an approval claim.
type ApprovalScope struct {
	ID, Kind string
	// Expiry is the scope's expiry in seconds since the epoch.
	Expiry int64
}

// Minted is the payload of a passport and what the mint row records of it.
type Minted struct {
	// Payload is the JSON claims of the passport, the bytes that koinon-gateway signs unchanged.
	Payload []byte
	// ID is the jti.
	ID       string
	IssuedAt time.Time
	Expiry   time.Time
	// Kind is the kind of the audience.
	Kind AudienceKind
}

// Claims checks the audience of r and builds the claims of a passport for it. The error is ErrAudienceRefused,
// ErrScopeTooLong, ErrInvalidRequest, or a failure to read the records or the pairwise secret.
func (s *Service) Claims(ctx context.Context, r Request) (Minted, error) {
	if _, err := uuid.Parse(r.Org); err != nil {
		return Minted{}, ErrInvalidRequest
	}
	if _, err := uuid.Parse(r.Agent); err != nil && !r.Discovery {
		return Minted{}, ErrInvalidRequest
	}
	if r.Discovery && (r.Agent != "" || r.Run != "" || r.Task != "" || r.Tool != "" || r.Approval != nil || r.Act != "") {
		return Minted{}, ErrInvalidRequest
	}
	if len(r.Scope) > MaxScope {
		return Minted{}, ErrScopeTooLong
	}
	if r.Tool != "" && (r.Scope != ScopeToolsCall || len(r.Tool) > MaxTool) {
		return Minted{}, ErrInvalidRequest
	}
	kind, err := s.kind(ctx, r.Org, r.Audience)
	if err != nil {
		return Minted{}, err
	}
	jti, err := newJTI()
	if err != nil {
		return Minted{}, err
	}
	iat := s.now().Truncate(time.Second)
	exp := iat.Add(s.lifetime)

	// id gives the value of an ID claim for the audience: the ID itself for Koinon's own servers, the pairwise
	// value for an org's server. An empty ID stays empty, so the claim is left out (P5.3).
	id := func(_, v string) string { return v }
	subject := r.Agent
	if r.Discovery {
		subject = ProberSubject
	}
	sub := "koinon:" + r.Org + ":" + subject
	agent := r.Agent
	if kind == OrgServer {
		secret, err := CurrentPairwise(ctx, s.db, s.keys)
		if err != nil {
			return Minted{}, err
		}
		id = func(claim, v string) string {
			if v == "" {
				return ""
			}
			return secret.Value(claim, r.Audience, r.Org, v)
		}
		sub, agent = id("sub", subject), ""
	}

	k := map[string]any{}
	put := func(name string, v string) {
		if v != "" {
			k[name] = v
		}
	}
	put("org", id("org", r.Org))
	put("agent", agent)
	if r.AgentVersion != 0 {
		k["agent_version"] = r.AgentVersion
	}
	put("run", id("run", r.Run))
	put("task", id("task", r.Task))
	if r.RequestedBy.Kind != "" {
		by := map[string]string{"kind": r.RequestedBy.Kind}
		if v := id("requested_by", r.RequestedBy.ID); v != "" {
			by["id"] = v
		}
		k["requested_by"] = by
	}
	put("scope", r.Scope)
	put("tool", r.Tool)
	if a := r.Approval; a != nil {
		ap := map[string]any{"decision": a.Decision, "args_sha256": a.ArgsSHA256}
		var approvers []string
		for _, u := range a.Approvers {
			approvers = append(approvers, id("approval.approvers", u))
		}
		if len(approvers) > 0 {
			ap["approvers"] = approvers
		}
		if a.Scope != nil {
			ap["scope"] = map[string]any{"id": id("approval.scope", a.Scope.ID), "kind": a.Scope.Kind, "exp": a.Scope.Expiry}
		}
		k["approval"] = ap
	}

	top := map[string]any{
		"iss": s.issuer, "sub": sub, "aud": r.Audience,
		"iat": iat.Unix(), "exp": exp.Unix(), "jti": jti,
		project.Domain: k,
	}
	if r.Act != "" {
		// act.sub is the fixed name of the executor, not an internal ID: it stays clear (D3.6).
		top["act"] = map[string]string{"sub": r.Act}
	}
	payload, err := json.Marshal(top)
	if err != nil {
		return Minted{}, err
	}
	return Minted{Payload: payload, ID: jti, IssuedAt: iat, Expiry: exp, Kind: kind}, nil
}

// kind decides from koinon-api's own records which kind of audience aud is for the org org (P2.3).
func (s *Service) kind(ctx context.Context, org, aud string) (AudienceKind, error) {
	// One audience, as one exact string. Only an exact match below accepts it, so a wildcard, a list in one
	// string and any other value that is not a known audience are refused.
	if aud == "" {
		return 0, ErrAudienceRefused
	}
	if aud == s.audiences.GitHubTools || aud == s.audiences.KoinonTools {
		return KoinonOwn, nil
	}
	if s.audiences.MCPAsk != "" {
		if name, ok := strings.CutPrefix(aud, strings.TrimRight(s.audiences.MCPAsk, "/")+"/"); ok && name != "" {
			found, err := s.exists(ctx, `SELECT EXISTS (SELECT 1 FROM mcp_servers WHERE org_id = $1 AND name = $2 AND removed_at IS NULL)`, org, name)
			if err != nil {
				return 0, err
			}
			if found {
				return KoinonOwn, nil
			}
		}
	}
	found, err := s.exists(ctx, `SELECT EXISTS (SELECT 1 FROM mcp_servers WHERE org_id = $1 AND url = $2 AND removed_at IS NULL)`, org, aud)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, ErrAudienceRefused
	}
	return OrgServer, nil
}

func (s *Service) exists(ctx context.Context, query string, args ...any) (bool, error) {
	var found bool
	if err := s.db.QueryRow(ctx, query, args...).Scan(&found); err != nil {
		return false, fmt.Errorf("passportmint: read the audiences: %w", err)
	}
	return found, nil
}

// newJTI is 128 random bits in base64url (P5.2).
func newJTI() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

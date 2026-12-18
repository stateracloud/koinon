// SPDX-License-Identifier: Apache-2.0

// Package mcpservers manages an org's remote MCP servers and the tier of each of their tools
// (ADR 0057, plan item MC1).
//
// One service layer serves every caller: the UI's connect-rpc service, the admin API, the
// declarative-Secret importer and the reconciler's prober. Each change is validated, written and
// audited in one transaction. A server's static credential is sealed with the secret store
// to the gateway's public key (envelope v2, ADR 0097 decision 12) and never leaves this package in the clear.
// Only koinon-gateway opens it: the reconciler copies the ciphertext.
//
// A server is either entered by a person (source "ui") or declared by a labelled Kubernetes Secret
// (source "secret", read-only here, see package declarative), under the same rules as model
// providers (package catalog): a declared server wins a name collision, and deleting the Secret
// disables the server without deleting the row.
//
// # Tool tiers
//
// Every tool a server lists enters the "ask" tier: a call parks the run and a human approves the
// exact call (ADR 0008, 0042). An admin moves a tool to "auto" (the agent calls it directly through
// the gateway) or "never". A tool's readOnlyHint is only a suggestion. A tool that appears later
// enters the ask tier. A known tool whose description or input schema changes keeps its tier and is
// flagged for review, because a changed description is how a server can try to steer an agent
// (prompt injection).
package mcpservers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/stateracloud/koinon/internal/probelimit"
	"github.com/stateracloud/koinon/internal/restorehold"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/mcpcredfile"
	"github.com/stateracloud/koinon/internal/mcpsanitize"
	"github.com/stateracloud/koinon/internal/outward"
	"github.com/stateracloud/koinon/internal/runpark"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/sinkcatalog"
	"github.com/stateracloud/koinon/internal/sinkclass"
	"github.com/stateracloud/koinon/internal/tracing/scrub"
)

// Errors are the catalog's, so every caller maps them the same way. Messages are safe to show.
var (
	ErrNotFound = catalog.ErrNotFound
	ErrReadOnly = catalog.ErrReadOnly
	ErrConflict = catalog.ErrConflict
)

// ErrNoGatewayKey means no gateway recipient key is active, so a credential cannot be sealed. A stored credential is
// always sealed to that key (ADR 0097 decision 12, slice 5): no component reads another format. koinon-api cannot
// tell a key Job that has not run yet from a key switch that is off, so the message names both. Callers map it to
// Unavailable (HTTP 503): the first case clears without an operator. Message safe to show.
var ErrNoGatewayKey = errors.New("no gateway recipient key is active, so an MCP server credential cannot be stored. " +
	"After an install, the gateway recipient key Job activates one within minutes: try again then. " +
	"With gateway.mcp.koinon.recipientKey.enabled=false no key is ever active: turn it on to store MCP credentials")

// ErrToolChanged is returned when a tool's declaration is set against a content hash that is no longer
// the tool's: the server republished it since the admin read it. Callers map it to a conflict (Aborted,
// HTTP 409). Message safe to show.
var ErrToolChanged = errors.New("the tool changed since it was read; read it again and review the new description")

// InvalidError is a validation failure.
type InvalidError = catalog.InvalidError

func invalid(format string, a ...any) error { return &InvalidError{Msg: fmt.Sprintf(format, a...)} }

func readOnly(secret string) error {
	return fmt.Errorf("%w (managed by the Secret %s; change it there)", ErrReadOnly, secret)
}

// Table and column of server credentials, as bound into the AAD.
const (
	ServersTable     = mcpcredfile.ServersTable
	CredentialColumn = mcpcredfile.CredentialColumn
)

// CredentialBinding is the AAD binding of a server's credential.
func CredentialBinding(org, id pgtype.UUID) secretstore.Binding {
	return mcpcredfile.Binding(org.String(), id.String())
}

// Sources.
const (
	SourceUI     = catalog.SourceUI
	SourceSecret = catalog.SourceSecret
)

// Transports.
const (
	TransportStreamableHTTP = "streamable-http"
	TransportSSE            = "sse"
)

// Tiers.
const (
	TierAsk   = "ask"
	TierAuto  = "auto"
	TierNever = "never"
)

// Health values.
const (
	HealthUnknown   = "unknown"
	HealthHealthy   = "healthy"
	HealthUnhealthy = "unhealthy"
)

// FailureThreshold is how many probes in a row must fail before a server is unhealthy.
const FailureThreshold = 3

// MaxUnreviewedTools is the most tools that no admin reviewed which Koinon stores for one server
// (#1216, ADR 0125). A server can list a new tool name on each tools/list. At the limit the sync stores
// no new tool, marks the server and writes one audit event, so such a server cannot grow the table or
// the audit log. An admin who reviews tools makes room again.
const MaxUnreviewedTools = 256

// Unreviewed reports whether no admin reviewed the tool: no admin approved any of its text. Such a tool
// is hidden from agents until an admin reviews it, unless an admin lets its server show new tools
// (#1216, ADR 0125). A tool an admin approved and whose text changed since is not unreviewed: the
// gateway leaves it out by its pin (#1132).
func Unreviewed(t store.McpTool) bool {
	return !t.ApprovedHash.Valid
}

// neverReviewed reports whether no admin ever made a decision on the tool: no approved text, and no
// tier an admin set. Only such a row counts toward MaxUnreviewedTools. A row from before the pin
// (#1132) has a tier that an admin set and no approved hash; it is Unreviewed until the sync adopts its
// pin, but an admin decided on it, so the server cannot add more such rows (#1216 point e).
func neverReviewed(t store.McpTool) bool {
	return Unreviewed(t) && !t.TierSetBy.Valid
}

// waitingForReview reports whether a tool already waits for an admin: no admin ever reviewed it, or
// the sync flagged a change since the last review. A further change of its text updates the stored
// text, which is what the admin approves, but it is not a new change: the sync writes no audit event
// for it. A server that changes the text on each probe thus writes no event for each sync (#1216
// points b and d).
func waitingForReview(t store.McpTool) bool {
	return neverReviewed(t) || t.ReviewReason.Valid
}

// PendingChange reports whether an admin approved the tool's text and the sync recorded other text
// since. The gateway leaves such a tool out (#1132); the ask proxy does too (#1216 point a).
func PendingChange(t store.McpTool) bool {
	return t.ApprovedHash.Valid && t.ToolHash.String != t.ApprovedHash.String
}

// Reasons a server is disabled.
const (
	ReasonShadowed = "shadowed by an MCP server of the same name declared in a Kubernetes Secret"
	// ReasonRemoved marks a declared server whose Secret was deleted. The row stays; restoring the
	// Secret brings it back, and an admin may delete it.
	ReasonRemoved = "its Kubernetes Secret was deleted; restore the Secret or delete this entry"
)

// Review reasons. A changed auto tool drops to the ask tier until an admin reviews it.
const (
	ReviewChanged        = "the tool's description or input schema changed since an admin last reviewed it"
	ReviewChangedDemoted = "the tool's description or input schema changed since an admin last reviewed it; it was moved from auto to ask until you review it"
)

// MaxToolNameLen is what model APIs accept of a tool name. Agents see
// "mcp__koinon__<org>-<server>-ask_<tool>" at most (the longest harness prefix, the gateway's target
// prefix and, for ask-tier tools, the -ask suffix), made of [A-Za-z0-9_-].
const (
	MaxToolNameLen   = 64
	harnessPrefixLen = len("mcp__koinon__")
)

// ToolNameProblem says why the tool cannot be offered to agents under its name, or "" if it can. A
// tool is judged by its longest form (the ask target), so a tier change never changes the verdict.
func ToolNameProblem(orgSlug, server, tool string) string {
	for _, r := range tool {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return "unavailable: the tool's name has characters (such as '.') that model APIs do not accept"
		}
	}
	if n := harnessPrefixLen + len(AskTargetName(orgSlug, server)) + 1 + len(tool); n > MaxToolNameLen {
		return fmt.Sprintf("unavailable: name too long (%d characters with the prefixes agents see; models accept %d)", n, MaxToolNameLen)
	}
	return ""
}

// NameMaxLen is the longest server name: the gateway target is "<org slug>-<name>" and a target
// name is at most 63 characters, an org slug at most 40.
const NameMaxLen = 24

var (
	namePattern   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,22}[a-z0-9])?$`)
	headerPattern = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+.^_|~-]{1,128}$`)
	prefixPattern = regexp.MustCompile(`^[ -~]{0,32}$`)
	toolPattern   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	// reservedHeaders cannot carry a credential: Koinon, HTTP or MCP uses them.
	reservedHeaders = []string{
		"host", "content-length", "content-type", "accept", "connection", "transfer-encoding", "upgrade",
		"te", "trailer", "mcp-session-id", "mcp-protocol-version", "mcp-method", "x-koinon-agent", "x-koinon-org",
		strings.ToLower(gateway.PassportHeader),
	}
)

// AskStatusTool is the tool of an ask-tier target that reports the state of an approval request. A
// server tool of this name is not offered in the ask tier.
const AskStatusTool = "get_approval_status"

// AskToolNote starts the description of each ask-tier tool that the approval proxy (package mcpask)
// offers. It is Koinon's own fixed text. The gateway's tool-list check adds it to the approved text of
// the tool, so the agent sees the same text through either driver.
const AskToolNote = "Needs human approval: returns \"approval requested: id=...\" at once and your run pauses; once approved, " +
	"Koinon calls the server exactly as given and you get the result when the run resumes. "

// AskSuffix ends the name of the gateway target that offers a server's ask-tier tools.
const AskSuffix = "-ask"

// NotServedPrefix starts the health reason that the reconciler writes for an enabled server it left out of the gateway
// state (#1594). The web UI matches the same text (notServedPrefix in web/src/components/server-tools.tsx).
const NotServedPrefix = "Not served: "

// MaxHealthReasonBytes caps a stored health reason, for a probe and for a server that is not served.
const MaxHealthReasonBytes = 500

// NotServedReason is the health reason of a server that the reconciler did not serve, capped like a probe's reason.
func NotServedReason(why string) string { return capReason(NotServedPrefix + why) }

// capReason cuts a reason to MaxHealthReasonBytes without splitting a character.
func capReason(reason string) string {
	if len(reason) <= MaxHealthReasonBytes {
		return reason
	}
	return strings.ToValidUTF8(reason[:MaxHealthReasonBytes], "")
}

// TargetName is the gateway target of an org's server.
func TargetName(orgSlug, server string) string { return orgSlug + "-" + server }

// AskTargetName is the gateway target that offers the ask-tier tools of an org's server.
func AskTargetName(orgSlug, server string) string { return TargetName(orgSlug, server) + AskSuffix }

// ListsWithoutRun reports whether the two gateway targets of an org's server list their tools to a caller with no
// run: auto for the server's own target, ask for its ask target (Koinon's approval proxy). A target that wants an agent
// passport lists nothing to such a caller (ADR 0073 amendment 2026-12-15, D5.4). It applies the gateway's rule
// (gateway.MCPTarget.WantsPassport) to the targets as the planner makes them (package gatewayplan); a spec there
// fails when the two differ.
func ListsWithoutRun(orgSlug string, passport bool) (auto, ask bool) {
	return !gateway.MCPTarget{Org: orgSlug, Passport: passport}.WantsPassport(),
		!gateway.MCPTarget{Org: orgSlug, Ask: true}.WantsPassport()
}

// Server is a server as callers see it: never its credential.
type Server struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	URL              string `json:"url"`
	Transport        string `json:"transport"`
	HasCredential    bool   `json:"hasCredential"`
	CredentialHeader string `json:"credentialHeader,omitempty"`
	CredentialPrefix string `json:"credentialPrefix,omitempty"`
	Source           string `json:"source"`
	ManagedBySecret  string `json:"managedBySecret,omitempty"`
	DisabledReason   string `json:"disabledReason,omitempty"`
	// CABundle is the PEM bundle of the one CA that signs the server's certificate, "" for the public
	// roots. Only this CA is trusted for this server (it replaces the public roots, as curl --cacert
	// does). It is public (certificates only).
	CABundle string `json:"caBundle,omitempty"`
	// InsecureSkipVerify is set when the server's certificate is NOT verified (as curl -k): its identity
	// is not checked and its credential can be sent to an impostor. Never with a CABundle; https only.
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
	// ShowUnreviewedTools is set when agents see a tool of this server that no admin reviewed, as
	// sanitised text, before the review (ADR 0125 decision 4). A changed tool stays hidden.
	ShowUnreviewedTools bool `json:"showUnreviewedTools,omitempty"`
	// SignInRequired is the mark of a server that asks each user to sign in with OAuth (ADR 0096; issue #1805).
	SignInRequired bool `json:"signInRequired,omitempty"`
	// Removed is set when the declaring Secret was deleted.
	Removed bool `json:"removed,omitempty"`
	// CredentialLostAt is set when the credential was lost with the KEK that encrypted it (keys
	// forget, ADR 0085 decision 13): the server is not served until the credential is entered again.
	// CredentialHeader and CredentialPrefix are kept.
	CredentialLostAt *time.Time `json:"credentialLostAt,omitempty"`
	// UnreviewedToolsCappedAt is set while the server is at MaxUnreviewedTools: the sync stores no new
	// tool of it until an admin reviews tools (ReviewAllTools makes room).
	UnreviewedToolsCappedAt *time.Time `json:"unreviewedToolsCappedAt,omitempty"`
	// AdminDisabled is set while an admin holds the target off (the outward switch, ADR 0110 decision 5).
	AdminDisabled *outward.Disabled `json:"adminDisabled,omitempty"`
	// Passport is whether koinon-gateway sends the server an agent passport with each call (ADR 0073 decision 8).
	// It is off until an org admin turns it on.
	Passport bool `json:"passport"`
	// Kind and DataClass are what the server declares it exposes (ADR 0084 decision 8): its kind and
	// the legs it carries, in the order of Legs. A server nobody classified is DefaultDeclaration.
	Kind      string   `json:"kind"`
	DataClass []string `json:"dataClass"`
	// CodeHostConnectionID is the code-host connection the server acts through, "" for none. The
	// code-host derivation of its tools looks a repository up in that connection's list only (ADR 0091).
	CodeHostConnectionID string     `json:"codeHostConnectionId"`
	Health               string     `json:"health"`
	HealthReason         string     `json:"healthReason,omitempty"`
	HealthCheckedAt      *time.Time `json:"healthCheckedAt,omitempty"`
	HealthSince          *time.Time `json:"healthSince,omitempty"`
	ToolsSyncedAt        *time.Time `json:"toolsSyncedAt,omitempty"`
	CreatedAt            time.Time  `json:"createdAt"`
	UpdatedAt            time.Time  `json:"updatedAt"`
}

// Tool is a tool of a server.
type Tool struct {
	ServerID    string `json:"serverId"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// ReadOnlyHint is the server's own claim; an admin decides the tier.
	ReadOnlyHint bool   `json:"readOnlyHint"`
	Tier         string `json:"tier"`
	ReviewReason string `json:"reviewReason,omitempty"`
	// RequiresTwoApprovers makes a call in the ask tier need two approvers.
	RequiresTwoApprovers bool `json:"requiresTwoApprovers,omitempty"`
	// ContentHash identifies the description and schema as they were last published.
	ContentHash string `json:"contentHash"`
	// ToolHash and ToolJSON are the tool text the server published last, as the gateway pins it: every
	// member the model sees (name, title, description, annotations, input and output schema), sanitised
	// (#1132). An approval (SetTier, AcknowledgeReview) approves this text and takes ToolHash as its
	// expected hash (#1173). Empty before the first sync that recorded it.
	ToolHash string          `json:"toolHash,omitempty"`
	ToolJSON json.RawMessage `json:"toolJson,omitempty"`
	// ApprovedHash is the hash of the text an admin approved; empty while none did. A ToolHash that
	// differs is pending: the gateway does not serve that text until an admin approves it.
	ApprovedHash string `json:"approvedHash,omitempty"`
	// DescriptionOriginalLength is the length in characters of the description as the server published
	// it. Description is the sanitised text (internal/mcpsanitize); Capped and Cleaned say it was cut
	// or had characters removed or tags escaped, in the description or in the input schema's strings.
	DescriptionOriginalLength int  `json:"descriptionOriginalLength"`
	DescriptionCapped         bool `json:"descriptionCapped"`
	DescriptionCleaned        bool `json:"descriptionCleaned"`
	// Unavailable says why agents cannot be offered the tool, for example a name too long.
	Unavailable string     `json:"unavailable,omitempty"`
	Present     bool       `json:"present"`
	FirstSeenAt time.Time  `json:"firstSeenAt"`
	LastSeenAt  time.Time  `json:"lastSeenAt"`
	TierSetBy   string     `json:"tierSetBy,omitempty"`
	TierSetAt   *time.Time `json:"tierSetAt,omitempty"`
	// Sink is the tool's declaration for the leak guard (ADR 0091): its sink class, its address
	// arguments and what its results carry. A tool nobody declared has sinkclass.Default.
	Sink sinkclass.Declaration `json:"sink"`
	// SinkSource says who set Sink: SinkSourceAdmin, SinkSourceCatalog (a linked sink catalog entry),
	// or empty for the default.
	SinkSource string `json:"sinkSource,omitempty"`
}

// Service is the MCP server service layer.
type Service struct {
	pool    *pgxpool.Pool
	log     *slog.Logger
	policy  catalog.URLPolicy
	inspect Inspect
	hold    *restorehold.Guard
	// probes limits the add-time checks per org (issue #1857); New sets a limiter of probelimit.DefaultLimit.
	probes *probelimit.Limiter
	// recipient is the public key MCP credentials are sealed to (see WithRecipient). Without it no credential
	// can be stored.
	recipient RecipientSource
	// sinkCatalog is the catalog the service applies; nil is the built-in one (WithSinkCatalog).
	sinkCatalog *sinkcatalog.Catalog
}

// WithRestoreHold makes the preflight (the only outward call of this service) refuse with
// restorehold.ErrHeld while g holds (issue #462, ADR 0107).
func (s *Service) WithRestoreHold(g *restorehold.Guard) *Service {
	s.hold = g
	return s
}

// WithProbeLimit sets the per-org limit of the add-time checks, which reach outward. koinon-api passes the limiter
// that DiscoverOAuthClient uses too, so both share one limit (issue #1857).
func (s *Service) WithProbeLimit(l *probelimit.Limiter) *Service {
	s.probes = l
	return s
}

// Preflight inspects a server before it is saved. It returns an *InvalidError to refuse it, for
// example because the server needs per-user OAuth.
type Preflight func(ctx context.Context, p PreflightRequest) error

// Inspect is a Preflight that also says what it found (PreflightResult).
type Inspect func(ctx context.Context, p PreflightRequest) (PreflightResult, error)

// PreflightResult is what the add-time check found about a server that it does not refuse.
type PreflightResult struct {
	// SignInRequired says the server asks each user to sign in with OAuth (ADR 0096): it is stored as the mark of
	// the server (mcp_servers.sign_in_required; issue #1805).
	SignInRequired bool
}

// PreflightRequest is what Preflight may use. The secret is not part of it: the add-time check is
// anonymous (see Diagnose).
type PreflightRequest struct {
	URL       string
	Transport string
	// CABundle is the server's own CA bundle (PEM), "" for the public roots. When set it is the ONLY
	// trust for this server.
	CABundle string
	// InsecureSkipVerify says the certificate is not verified.
	InsecureSkipVerify bool
}

// New returns a Service. A server with a credential can be written only once WithRecipient names the gateway's key.
func New(pool *pgxpool.Pool, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	// The default is valid, so New cannot fail.
	probes, _ := probelimit.New(pool, probelimit.DefaultLimit)
	return &Service{pool: pool, log: log, probes: probes}
}

// WithURLPolicy sets which hosts servers may name. The zero policy still denies loopback,
// link-local and metadata addresses and names without a dot.
func (s *Service) WithURLPolicy(p catalog.URLPolicy) *Service {
	s.policy = p
	return s
}

// WithPreflight sets the check run before a server is created or its URL or credential changes.
func (s *Service) WithPreflight(p Preflight) *Service {
	s.inspect = func(ctx context.Context, r PreflightRequest) (PreflightResult, error) {
		return PreflightResult{}, p(ctx, r)
	}
	return s
}

// WithInspect is WithPreflight with a check that also says what it found: the mark of a server that asks for a
// sign-in.
func (s *Service) WithInspect(i Inspect) *Service {
	s.inspect = i
	return s
}

// tx runs fn in the transaction of an audited change: events go into b, and the audit module writes
// them in lock order just before commit (ADR 0100 decision 1.7).
func (s *Service) tx(ctx context.Context, fn func(q *store.Queries, b audit.Batch) error) error {
	_, err := audit.InTx(ctx, s.pool, fn)
	return err
}

func isUnique(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

func mapErr(err error) error {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case isUnique(err):
		return ErrConflict
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23503" && strings.Contains(pg.ConstraintName, "code_host_connection_id") {
		return invalid("codeHostConnectionId is not a connection of this org")
	}
	return err
}

func timePtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

func toServer(r store.McpServer) Server {
	return Server{
		ID: r.ID.String(), Name: r.Name, URL: r.Url, Transport: string(r.Transport),
		HasCredential: len(r.Credential) > 0, CredentialHeader: r.CredentialHeader.String, CredentialPrefix: r.CredentialPrefix,
		Source: string(r.Source), ManagedBySecret: r.ManagedBySecret.String, DisabledReason: r.DisabledReason.String,
		CABundle: r.CaBundle, InsecureSkipVerify: r.InsecureSkipVerify, ShowUnreviewedTools: r.ShowUnreviewedTools,
		Removed: r.RemovedAt.Valid, CredentialLostAt: timePtr(r.CredentialLostAt), UnreviewedToolsCappedAt: timePtr(r.UnreviewedToolsCappedAt), AdminDisabled: outward.FromRow(r.AdminDisabledAt, r.AdminDisabledBy, r.AdminDisabledNote), Health: string(r.Health), HealthReason: r.HealthReason.String,
		HealthCheckedAt: timePtr(r.HealthCheckedAt), HealthSince: timePtr(r.HealthSince), ToolsSyncedAt: timePtr(r.ToolsSyncedAt),
		CreatedAt: r.CreatedAt.Time, UpdatedAt: r.UpdatedAt.Time, SignInRequired: r.SignInRequired,
		Kind: declarationOf(r).Kind, DataClass: declarationOf(r).Legs, CodeHostConnectionID: declarationOf(r).CodeHostConnection,
		Passport: r.Passport,
	}
}

func toTool(t store.McpTool) Tool {
	return Tool{
		ServerID: t.ServerID.String(), Name: t.Name, Description: t.Description, ReadOnlyHint: t.ReadOnlyHint,
		Tier: string(t.Tier), ReviewReason: t.ReviewReason.String, Present: t.Present,
		RequiresTwoApprovers: t.RequiresTwoApprovers, ContentHash: t.ContentHash,
		ToolHash: t.ToolHash.String, ToolJSON: json.RawMessage(t.ToolJson), ApprovedHash: t.ApprovedHash.String,
		DescriptionOriginalLength: int(t.DescriptionOriginalLength), DescriptionCapped: t.DescriptionCapped, DescriptionCleaned: t.DescriptionCleaned,
		FirstSeenAt: t.FirstSeenAt.Time, LastSeenAt: t.LastSeenAt.Time, TierSetBy: t.TierSetBy.String, TierSetAt: timePtr(t.TierSetAt),
		Sink: sinkOf(t), SinkSource: t.DeclarationSource.String,
	}
}

// checkApproval is the compare-and-set of an approval (#1173). An approval adopts the text the sync
// recorded last (tool_hash) as the approved text. When that text is pending (no admin approved it),
// the caller must name its hash: the text the admin saw. A hash that is not the stored one is
// ErrToolChanged, and nothing is approved. With nothing pending the hash may be empty; a hash that is
// given must still match. cur is read under the row lock (GetMCPToolForUpdate), so a sync waits.
func checkApproval(cur store.McpTool, expected string) error {
	pending := cur.ToolHash.Valid && cur.ToolHash.String != cur.ApprovedHash.String
	switch {
	case expected == "" && pending:
		return invalid("toolHash is required: the hash of the tool text you reviewed")
	case expected != "" && expected != cur.ToolHash.String:
		return ErrToolChanged
	}
	return nil
}

func serverSummary(r store.McpServer) map[string]any {
	return map[string]any{
		"name": r.Name, "url": r.Url, "transport": string(r.Transport), "hasCredential": len(r.Credential) > 0,
		"credentialHeader": r.CredentialHeader.String, "source": string(r.Source), "hasCABundle": r.CaBundle != "", "insecureSkipVerify": r.InsecureSkipVerify,
		"showUnreviewedTools": r.ShowUnreviewedTools, "signInRequired": r.SignInRequired,
		"kind": declarationOf(r).Kind, "dataClass": declarationOf(r).Legs,
	}
}

// ValidateName checks a server's name.
func ValidateName(name string) error {
	if !namePattern.MatchString(name) {
		return invalid("name must be 1 to %d characters of a-z, 0-9 and '-', starting and ending with a letter or digit", NameMaxLen)
	}
	if name == "ask" {
		return invalid("name must not be %q, which the gateway uses for the approval-gated targets", name)
	}
	if strings.HasSuffix(name, AskSuffix) {
		return invalid("name must not end in %q, which the gateway uses for the approval-gated tools of a server", AskSuffix)
	}
	return nil
}

// ValidateRemote checks a server's URL, transport and credential header and prefix.
func ValidateRemote(rawURL, transport, header, prefix string) error {
	u, err := url.Parse(rawURL)
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
		return invalid("url must be an http(s) URL of a remote MCP server, for example https://mcp.example.com/mcp")
	case u.User != nil:
		return invalid("url must not carry credentials; put them in the credential")
	case u.RawQuery != "" || u.Fragment != "":
		return invalid("url must not have a query or fragment, which could carry a secret; use a credential header")
	case len(rawURL) > 2048:
		return invalid("url is longer than 2048 characters")
	case strings.Contains(rawURL, "$"):
		return invalid("url must not contain '$': the gateway's config loader reads $NAME as an environment variable")
	}
	if transport != TransportStreamableHTTP && transport != TransportSSE {
		return invalid("transport must be %q or %q", TransportStreamableHTTP, TransportSSE)
	}
	return ValidateCredentialFields(rawURL, header, prefix, "server")
}

// ValidateCredentialFields checks the credential header and prefix against the URL they are sent to. what
// names the resource in the messages ("server", "remote agent"). The remote agents (ADR 0123 decision 9)
// use it too, so one rule covers the credential of both.
func ValidateCredentialFields(rawURL, header, prefix, what string) error {
	if err := CheckCredentialLoader(header, prefix); err != nil {
		return err
	}
	if header != "" {
		if !gateway.CredentialSafeURL(rawURL) {
			return invalid("url must be https when the %s has a credential (http is allowed only on a loopback address)", what)
		}
		if !headerPattern.MatchString(header) {
			return invalid("credential header must be an HTTP header name")
		}
		if slices.Contains(reservedHeaders, strings.ToLower(header)) {
			return invalid("credential header %q is used by HTTP or MCP and cannot carry a credential", header)
		}
	}
	if !prefixPattern.MatchString(prefix) {
		return invalid("credential prefix must be at most 32 printable ASCII characters, for example \"Bearer \"")
	}
	return nil
}

// MinCredentialBytes is the shortest credential value that a server or a remote agent can save, in bytes, with
// no white space at the ends. The gateway removes a credential it opened from its logs, spans and agent
// results (ADR 0097), but only a value of at least [scrub.MinSecretLen] bytes: a shorter one would match
// ordinary words. So a shorter value is refused at save, and it is never sent upstream unscrubbed (#1221).
const MinCredentialBytes = scrub.MinSecretLen

// ReasonCredentialTooShort is the [InvalidError] reason of a credential value shorter than
// [MinCredentialBytes].
const ReasonCredentialTooShort = "CREDENTIAL_TOO_SHORT" //nolint:gosec // G101: an error reason name, not a credential

// ValidateCredentialValue refuses a credential value shorter than [MinCredentialBytes]. An empty value is
// not checked: it means no credential, and the caller decides if that is allowed. The value is never part
// of the message. A value that starts with a known auth scheme ("Bearer abc1") is checked on the token after
// the scheme too: the gateway also removes that token alone ([scrub.AuthParts]), and a short one is dropped.
// The remote agents (ADR 0123 decision 9) use it too.
func ValidateCredentialValue(value string) error {
	if value == "" {
		return nil
	}
	parts := scrub.AuthParts(strings.TrimSpace(value))
	if len(parts) > 2 {
		parts = parts[:2] // the Basic parts after the token: a short password is allowed (the user is the secret)
	}
	short := false
	for _, p := range parts {
		short = short || len(strings.TrimSpace(p)) < MinCredentialBytes
	}
	if short {
		return &InvalidError{
			Msg: fmt.Sprintf("credential value must be at least %d bytes long, not counting white space at the ends "+
				"(and the token after an auth scheme word such as Bearer too): "+
				"the gateway cannot remove a shorter value from its logs and results", MinCredentialBytes),
			Reason: ReasonCredentialTooShort,
		}
	}
	return nil
}

// MaxCABundleBytes bounds a server's CA bundle. Every bundle goes into the one Secret that serves all
// orgs, so the cap is far lower than the code-host one (codehost.MaxCABundleBytes): a few
// certificates need a few KiB.
const MaxCABundleBytes = 64 << 10

// MaxOrgCABundleBytes bounds the CA bundles of all servers of one org. The reconciler keeps the
// bundles of all orgs in one Secret with a global cap; a budget per org means one org cannot use up
// the share of the others.
const MaxOrgCABundleBytes = 128 << 10

// MaxGlobalCABundleBytes bounds the CA bundles of all servers of all orgs: they share the one Secret
// that serves every org and holds about 1 MiB. While a change settles the old and the new file both
// stay, so the cap is a quarter of the Secret. A save that would take the total over it is refused, so
// a bundle the API accepted is always one the reconciler serves (the reconciler enforces the same cap
// as a guard, never as the first line).
const MaxGlobalCABundleBytes = 256 << 10

// checkCABudgets refuses a bundle that takes the org over MaxOrgCABundleBytes, or all orgs together
// over MaxGlobalCABundleBytes. The advisory lock serializes the saves that add bundle bytes, so two orgs
// cannot both pass the global check and then both commit. except is the server being saved (zero for a
// new one): its stored bundle does not count.
func checkCABudgets(ctx context.Context, q *store.Queries, org, except pgtype.UUID, bundle string) error {
	if bundle == "" {
		return nil
	}
	if err := q.LockMCPCABudget(ctx); err != nil {
		return err
	}
	all, err := q.ListMCPServers(ctx, org)
	if err != nil {
		return err
	}
	if err := CheckOrgCABudget(all, except, bundle); err != nil {
		return err
	}
	total, err := q.SumMCPCABundleBytes(ctx, except)
	if err != nil {
		return err
	}
	if total+int64(len(bundle)) > MaxGlobalCABundleBytes {
		return invalid("the CA bundles of all servers on this installation are over %d KiB in total; remove or shorten one", MaxGlobalCABundleBytes>>10)
	}
	return nil
}

// CheckOrgCABudget refuses a bundle that takes the org's bundles over MaxOrgCABundleBytes. others are
// the org's servers as stored; the server named by except (zero for a new one) is counted with its
// new bundle instead of its stored one.
func CheckOrgCABudget(others []store.McpServer, except pgtype.UUID, bundle string) error {
	total := len(bundle)
	for _, r := range others {
		if r.ID != except && !r.RemovedAt.Valid {
			total += len(r.CaBundle)
		}
	}
	if total > MaxOrgCABundleBytes {
		return invalid("the CA bundles of this org's servers are over %d KiB in total", MaxOrgCABundleBytes>>10)
	}
	return nil
}

// ValidateTLSTrust checks a server's TLS trust settings together: a CA bundle (see ValidateCABundle) or
// insecureSkipVerify, never both, and insecureSkipVerify only on an https URL (an http URL has no
// certificate to skip).
func ValidateTLSTrust(rawURL, bundle string, insecure bool) error {
	if insecure {
		if bundle != "" {
			return invalid("a CA bundle and insecureSkipVerify cannot both be set: a CA bundle makes the server trust only that CA, skipping verification trusts any certificate; choose one")
		}
		if u, err := url.Parse(rawURL); err != nil || strings.ToLower(u.Scheme) != "https" {
			return invalid("insecureSkipVerify needs an https url")
		}
	}
	return ValidateCABundle(rawURL, bundle)
}

// ValidateCABundle checks a server's CA bundle: empty (the public roots), or PEM certificates only
// on an https URL (a CA verifies a TLS certificate, and an http URL has none).
func ValidateCABundle(rawURL, bundle string) error {
	if bundle == "" {
		return nil
	}
	if len(bundle) > MaxCABundleBytes {
		return invalid("the CA bundle is larger than %d KiB", MaxCABundleBytes>>10)
	}
	if u, err := url.Parse(rawURL); err != nil || u.Scheme != "https" {
		return invalid("a CA bundle needs an https url")
	}
	if err := codehost.ValidateCABundle(bundle); err != nil {
		return invalid("%s", err.Error())
	}
	return nil
}

// CheckCredentialLoader refuses a credential header name or prefix with '$', which the gateway's
// config loader reads as an environment variable (#668). ValidateRemote calls it when a server is
// saved, and the reconciler calls it for each stored server, so a row saved before the rule is left
// out of the gateway's config instead of failing the config every org shares.
func CheckCredentialLoader(header, prefix string) error {
	if strings.Contains(header, "$") {
		return invalid("credential header must not contain '$': the gateway's config loader reads $NAME as an environment variable")
	}
	if strings.Contains(prefix, "$") {
		return invalid("credential prefix must not contain '$': the gateway's config loader reads $NAME as an environment variable")
	}
	return nil
}

func newID() (pgtype.UUID, error) {
	id, err := uuid.NewV7()
	return pgtype.UUID{Bytes: id, Valid: true}, err
}

func parseID(s string) (pgtype.UUID, error) {
	var id pgtype.UUID
	if err := id.Scan(s); err != nil || !id.Valid {
		return id, ErrNotFound // an ID that is no UUID names nothing
	}
	return id, nil
}

// RecipientSource gives the public key of the gateway to seal MCP credentials to (ADR 0097 decision 12):
// the newest `active` one. *gatewaykeys.PublicKeys is one. It holds no private key.
type RecipientSource interface {
	Current() (secretstore.RecipientPublicKey, error)
}

// WithRecipient makes the service seal each credential to the gateway's key (envelope v2). koinon-api always
// sets it: koinon-gateway serves every MCP path (ADR 0132) and opens only v2 (ADR 0097 decision 12, slice 5).
func (s *Service) WithRecipient(r RecipientSource) *Service {
	s.recipient = r
	return s
}

// seal seals a credential to the active gateway recipient key. With no active key it refuses (ErrNoGatewayKey): there
// is no other format to fall back to, because no component reads v1 any more (ADR 0097 12.5 step 3).
func (s *Service) seal(org, id pgtype.UUID, value string) ([]byte, error) {
	if value == "" {
		return nil, nil
	}
	// Every path that saves a value seals it here, so a path that forgot the check still refuses it.
	if err := ValidateCredentialValue(value); err != nil {
		return nil, err
	}
	if s.recipient == nil {
		return nil, ErrNoGatewayKey
	}
	pub, err := s.recipient.Current()
	switch {
	case errors.Is(err, gatewaykeys.ErrNoActiveKey):
		return nil, ErrNoGatewayKey
	case err != nil:
		return nil, fmt.Errorf("mcpservers: gateway recipient key: %w", err)
	}
	env, err := secretstore.SealV2(pub, CredentialBinding(org, id), []byte(value))
	if err != nil {
		return nil, fmt.Errorf("mcpservers: seal credential to the gateway recipient key: %w", err)
	}
	return json.Marshal(env)
}

// ParseSealedCredential reads a stored v2 credential envelope for the reconciler's copy: it checks the shape and
// opens nothing. The reconciler holds no gateway key and cannot open it. A value that is no v2 envelope (a v1
// value from before the move of ADR 0097 12.5, or a broken one), or that names no valid key ID, is refused here,
// so it is not copied into the Secret. ErrV1Credential tells a v1 value apart, so the reason can name the move.
func ParseSealedCredential(envelope []byte) (secretstore.EnvelopeV2, error) {
	var env secretstore.EnvelopeV2
	if f, err := secretstore.EnvelopeFormat(envelope); err == nil && f == secretstore.FormatV1 {
		return env, ErrV1Credential
	}
	if err := json.Unmarshal(envelope, &env); err != nil || env.Format != secretstore.FormatV2 {
		return env, invalid("server credential envelope is unreadable")
	}
	if !secretstore.ValidRecipientKeyID(env.RecipientKeyID) || len(env.Enc) == 0 || len(env.SealedDEK) == 0 || len(env.Ciphertext) == 0 {
		return env, invalid("server credential envelope is not a valid v2 envelope")
	}
	return env, nil
}

// ErrV1Credential means a stored credential is still envelope v1 (sealed to the KEK, from a release before the move
// of ADR 0097 12.5). No component opens v1 any more, so the server is not served until `koinon-api keys seal-mcp`
// moves the value to v2. Message safe to show.
var ErrV1Credential = errors.New(`its credential is still envelope v1, which no component serves: run "koinon-api keys seal-mcp"`)

// Input creates a server.
type Input struct {
	Name      string
	URL       string
	Transport string
	// CredentialValue is the secret; empty means the server needs none. CredentialHeader defaults
	// to Authorization. CredentialPrefix is what precedes the secret in the header ("Bearer ").
	CredentialHeader string
	CredentialPrefix string
	CredentialValue  string
	// Class is what the server exposes. Nil is DefaultDeclaration: not yet classified.
	Class *Declaration
	// CABundle is the PEM bundle of the CA that signs the server's certificate; "" uses the public roots.
	// When set, only this CA is trusted for the server.
	CABundle string
	// InsecureSkipVerify turns the certificate check off (as curl -k). https only, never with CABundle.
	InsecureSkipVerify bool
	// ShowUnreviewedTools shows the server's tools that no admin reviewed before the review (ADR 0125
	// decision 4). False hides a new tool until an admin reviews it.
	ShowUnreviewedTools bool
}

// Patch changes a server; nil fields stay.
type Patch struct {
	URL       *string
	Transport *string
	// Credential replaces the credential; RemoveCredential removes it. Setting both is invalid.
	Credential       *CredentialPatch
	RemoveCredential bool
	// CABundle replaces the server's CA bundle; "" goes back to the public roots. Nil keeps it.
	CABundle *string
	// InsecureSkipVerify turns the certificate check off (true) or on (false). Nil keeps it.
	InsecureSkipVerify *bool
	// ShowUnreviewedTools shows tools that no admin reviewed before the review (true) or hides them
	// until the review (false). Nil keeps it. It dials nothing, so it runs no preflight.
	ShowUnreviewedTools *bool
}

// CredentialPatch replaces the header, prefix or secret. Value nil keeps the stored secret.
type CredentialPatch struct {
	Header string
	Prefix string
	Value  *string
}

func normalize(in *Input) {
	if in.Transport == "" {
		in.Transport = TransportStreamableHTTP
	}
	if in.CredentialValue != "" && in.CredentialHeader == "" {
		in.CredentialHeader = "Authorization"
	}
}

// List returns the org's servers, declared and entered.
func (s *Service) List(ctx context.Context, org pgtype.UUID) ([]Server, error) {
	rows, err := store.New(s.pool).ListMCPServers(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]Server, 0, len(rows))
	for _, r := range rows {
		out = append(out, toServer(r))
	}
	return out, nil
}

// Get returns one server.
func (s *Service) Get(ctx context.Context, org pgtype.UUID, id string) (Server, error) {
	sid, err := parseID(id)
	if err != nil {
		return Server{}, err
	}
	row, err := store.New(s.pool).GetMCPServer(ctx, store.GetMCPServerParams{OrgID: org, ID: sid})
	if err != nil {
		return Server{}, mapErr(err)
	}
	return toServer(row), nil
}

// Create adds a server entered by a person.
func (s *Service) Create(ctx context.Context, org pgtype.UUID, actor audit.Actor, creator pgtype.UUID, in Input) (Server, error) {
	normalize(&in)
	if err := ValidateName(in.Name); err != nil {
		return Server{}, err
	}
	if err := ValidateRemote(in.URL, in.Transport, in.CredentialHeader, in.CredentialPrefix); err != nil {
		return Server{}, err
	}
	if err := ValidateCredentialValue(in.CredentialValue); err != nil {
		return Server{}, err
	}
	if err := ValidateTLSTrust(in.URL, in.CABundle, in.InsecureSkipVerify); err != nil {
		return Server{}, err
	}
	if in.Class != nil {
		d, err := in.Class.Normalize()
		if err != nil {
			return Server{}, err
		}
		in.Class = &d
	}
	found, err := s.checkConnection(ctx, org, actor, probelimit.CallCreateMCPServer, in.URL, in.Transport, in.CABundle, in.InsecureSkipVerify)
	if err != nil {
		return Server{}, err
	}
	id, err := newID()
	if err != nil {
		return Server{}, err
	}
	cred, err := s.seal(org, id, in.CredentialValue)
	if err != nil {
		return Server{}, err
	}
	header := pgtype.Text{String: in.CredentialHeader, Valid: len(cred) > 0}
	var row store.McpServer
	err = s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		p := store.CreateMCPServerParams{
			OrgID: org, ID: id, Name: in.Name, Url: in.URL, Transport: store.McpTransport(in.Transport),
			CredentialHeader: header, CredentialPrefix: prefixIf(in.CredentialPrefix, len(cred) > 0), Credential: cred,
			Source: store.ConfigSourceUi, CreatedBy: creator, CaBundle: in.CABundle, InsecureSkipVerify: in.InsecureSkipVerify,
			ShowUnreviewedTools: in.ShowUnreviewedTools, SignInRequired: found.SignInRequired,
		}
		createClass(&p, in.Class)
		if in.Class != nil {
			link, err := lockLinkTarget(ctx, q, org, *in.Class)
			if err != nil {
				return err
			}
			if err := link.check(in.URL); err != nil {
				return err
			}
		}
		if err := checkCABudgets(ctx, q, org, pgtype.UUID{}, in.CABundle); err != nil {
			return err
		}
		row, err = q.CreateMCPServer(ctx, p)
		if err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "mcp_server.create", TargetKind: "mcp_server", TargetID: id.String(), After: serverSummary(row),
		})
		return nil
	})
	if err != nil {
		return Server{}, mapErr(err)
	}
	return toServer(row), nil
}

func prefixIf(prefix string, has bool) string {
	if !has {
		return ""
	}
	return prefix
}

// checkConnection checks a new connection before it is saved: the name of the host resolves to an address the policy
// allows, then the add-time check runs. Both reach outward, so they first pass the per-org limit of outward probes,
// which audits the check (issue #1857). A call over the limit makes no lookup and sends no request. The limiter writes
// in a transaction of its own, so a check whose request went out stays counted when the change rolls back. Call it
// outside a transaction: the limiter takes a connection of the pool.
func (s *Service) checkConnection(ctx context.Context, org pgtype.UUID, actor audit.Actor, call, rawURL, transport, caBundle string, insecure bool) (PreflightResult, error) {
	if err := s.hold.Err(); err != nil {
		return PreflightResult{}, err
	}
	if s.inspect != nil {
		if err := s.probes.Admit(ctx, probelimit.Probe{Org: org, Actor: actor, Call: call, URL: rawURL}); err != nil {
			return PreflightResult{}, err
		}
	}
	if err := s.policy.CheckResolvable(ctx, rawURL); err != nil {
		return PreflightResult{}, err
	}
	if s.inspect == nil {
		return PreflightResult{}, nil
	}
	return s.inspect(ctx, PreflightRequest{URL: rawURL, Transport: transport, CABundle: caBundle, InsecureSkipVerify: insecure})
}

// connection is what the add-time check of a server reads: its URL, transport and TLS trust.
type connection struct {
	url, transport, caBundle string
	insecure                 bool
}

// updatePlan is what a patch makes of the current row of a server, before the credential is sealed.
type updatePlan struct {
	conn           connection
	connChanged    bool
	showUnreviewed bool
	header, prefix string
}

// planUpdate applies patch to cur and validates the result. It reads nothing and sends nothing.
func planUpdate(cur store.McpServer, patch Patch) (updatePlan, error) {
	if cur.Source != store.ConfigSourceUi {
		return updatePlan{}, readOnly(cur.ManagedBySecret.String)
	}
	p := updatePlan{
		conn:           connection{url: cur.Url, transport: string(cur.Transport), caBundle: cur.CaBundle, insecure: cur.InsecureSkipVerify},
		showUnreviewed: cur.ShowUnreviewedTools, header: cur.CredentialHeader.String, prefix: cur.CredentialPrefix,
	}
	if patch.URL != nil {
		p.conn.url = *patch.URL
	}
	if patch.Transport != nil {
		p.conn.transport = *patch.Transport
	}
	if patch.CABundle != nil {
		p.conn.caBundle = *patch.CABundle
	}
	if patch.InsecureSkipVerify != nil {
		p.conn.insecure = *patch.InsecureSkipVerify
	}
	if patch.ShowUnreviewedTools != nil {
		p.showUnreviewed = *patch.ShowUnreviewedTools
	}
	switch {
	case patch.RemoveCredential:
		p.header, p.prefix = "", ""
	case patch.Credential != nil:
		p.header, p.prefix = patch.Credential.Header, patch.Credential.Prefix
		if p.header == "" {
			p.header = "Authorization"
		}
		if (patch.Credential.Value != nil && *patch.Credential.Value == "") || (patch.Credential.Value == nil && len(cur.Credential) == 0) {
			return updatePlan{}, invalid("a credential needs a value")
		}
	}
	if err := ValidateRemote(p.conn.url, p.conn.transport, p.header, p.prefix); err != nil {
		return updatePlan{}, err
	}
	if err := ValidateTLSTrust(p.conn.url, p.conn.caBundle, p.conn.insecure); err != nil {
		return updatePlan{}, err
	}
	p.connChanged = p.conn != connection{url: cur.Url, transport: string(cur.Transport), caBundle: cur.CaBundle, insecure: cur.InsecureSkipVerify}
	return p, nil
}

// errConnectionMoved says that the connection of the server changed between the check and the write of an update.
var errConnectionMoved = errors.New("mcpservers: the connection changed during the check")

// updateAttempts is how many times Update reads the server again when another update changes its connection
// during the check.
const updateAttempts = 3

// Update changes a server entered by a person. The add-time check of a new connection runs outside the transaction
// of the write: it reaches outward for up to 8 s, and its limit of outward probes writes in a transaction of its own
// (issue #1857). The write then reads the server again and starts over when its connection is not the one checked.
func (s *Service) Update(ctx context.Context, org pgtype.UUID, actor audit.Actor, id string, patch Patch) (Server, error) {
	sid, err := parseID(id)
	if err != nil {
		return Server{}, err
	}
	if patch.Credential != nil && patch.RemoveCredential {
		return Server{}, invalid("set a credential or remove it, not both")
	}
	if patch.Credential != nil && patch.Credential.Value != nil {
		if err := ValidateCredentialValue(*patch.Credential.Value); err != nil {
			return Server{}, err
		}
	}
	for range updateAttempts {
		out, err := s.update(ctx, org, actor, id, sid, patch)
		if errors.Is(err, errConnectionMoved) {
			continue
		}
		return out, err
	}
	return Server{}, ErrServerChanged
}

// ErrServerChanged refuses an update when other updates keep changing the connection of the server during its check.
var ErrServerChanged = errors.New("the server changed during the update; read it again and retry")

// update is one attempt of Update.
func (s *Service) update(ctx context.Context, org pgtype.UUID, actor audit.Actor, id string, sid pgtype.UUID, patch Patch) (Server, error) {
	before, err := store.New(s.pool).GetMCPServer(ctx, store.GetMCPServerParams{OrgID: org, ID: sid})
	if err != nil {
		return Server{}, mapErr(err)
	}
	plan, err := planUpdate(before, patch)
	if err != nil {
		return Server{}, mapErr(err)
	}
	var found PreflightResult
	if plan.connChanged {
		c := plan.conn
		if found, err = s.checkConnection(ctx, org, actor, probelimit.CallUpdateMCPServer, c.url, c.transport, c.caBundle, c.insecure); err != nil {
			return Server{}, mapErr(err)
		}
	}
	var out store.McpServer
	err = s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		cur, err := q.GetMCPServer(ctx, store.GetMCPServerParams{OrgID: org, ID: sid})
		if err != nil {
			return err
		}
		p, err := planUpdate(cur, patch)
		if err != nil {
			return err
		}
		// The check above is for plan.conn. A change of the connection in between needs a new check.
		if p.connChanged != plan.connChanged || (p.connChanged && p.conn != plan.conn) {
			return errConnectionMoved
		}
		cred := cur.Credential
		switch {
		case patch.RemoveCredential:
			cred = nil
		case patch.Credential != nil && patch.Credential.Value != nil:
			if cred, err = s.seal(org, sid, *patch.Credential.Value); err != nil {
				return err
			}
		}
		if patch.Credential != nil && len(cred) == 0 {
			return invalid("a credential needs a value")
		}
		// The budget check takes the global advisory lock, which must be held only for the writes.
		if p.conn.caBundle != "" && p.conn.caBundle != cur.CaBundle {
			if err := checkCABudgets(ctx, q, org, sid, p.conn.caBundle); err != nil {
				return err
			}
		}
		out, err = q.UpdateMCPServer(ctx, store.UpdateMCPServerParams{
			OrgID: org, ID: sid, Url: p.conn.url, Transport: store.McpTransport(p.conn.transport), CaBundle: p.conn.caBundle,
			InsecureSkipVerify: p.conn.insecure, ShowUnreviewedTools: p.showUnreviewed,
			// The mark of a server that asks for a sign-in follows the check of a new connection (issue #1805).
			SetSignInRequired: p.connChanged, SignInRequired: found.SignInRequired,
			// New connection settings or a new credential are unproven: health starts over. A patch of
			// the switch alone keeps the health the prober found (ADR 0125 decision 4).
			ResetHealth:      p.connChanged || patch.Credential != nil || patch.RemoveCredential,
			CredentialHeader: pgtype.Text{String: p.header, Valid: len(cred) > 0}, CredentialPrefix: prefixIf(p.prefix, len(cred) > 0),
			// The envelope is rewritten only when this patch replaces or removes it. cur was read
			// without a lock, and a concurrent `keys rewrap` or `reencrypt` may have replaced the
			// envelope since; writing cur's back would undo it.
			SetCredentialMeta: patch.Credential != nil || patch.RemoveCredential,
			SetCredential:     patch.RemoveCredential || (patch.Credential != nil && patch.Credential.Value != nil), Credential: cred,
		})
		if err != nil {
			return err
		}
		after := serverSummary(out)
		after["credentialChanged"] = patch.Credential != nil || patch.RemoveCredential
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "mcp_server.update", TargetKind: "mcp_server", TargetID: id,
			Before: serverSummary(cur), After: after,
		})
		return resetOnURLChange(ctx, q, b, org, actor, cur, out)
	})
	if errors.Is(err, errConnectionMoved) {
		return Server{}, err
	}
	if err != nil {
		return Server{}, mapErr(err)
	}
	return toServer(out), nil
}

// CheckDelete says whether Delete would delete the server: it exists, and a person entered it or its Secret is gone.
// The caller runs it before work that must not happen when the delete is refused (the revocation of the server's
// sign-in, ADR 0096 A4.1).
func (s *Service) CheckDelete(ctx context.Context, org pgtype.UUID, id string) error {
	sid, err := parseID(id)
	if err != nil {
		return err
	}
	cur, err := store.New(s.pool).GetMCPServer(ctx, store.GetMCPServerParams{OrgID: org, ID: sid})
	if err != nil {
		return mapErr(err)
	}
	if cur.Source != store.ConfigSourceUi && !cur.RemovedAt.Valid {
		return readOnly(cur.ManagedBySecret.String)
	}
	return nil
}

// Delete removes a server entered by a person, with its tools.
func (s *Service) Delete(ctx context.Context, org pgtype.UUID, actor audit.Actor, id string) error {
	sid, err := parseID(id)
	if err != nil {
		return err
	}
	err = s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		cur, err := q.GetMCPServer(ctx, store.GetMCPServerParams{OrgID: org, ID: sid})
		if err != nil {
			return err
		}
		// A declared server whose Secret is gone may be deleted for good; a live one only changes
		// in its Secret.
		if cur.Source != store.ConfigSourceUi && !cur.RemovedAt.Valid {
			return readOnly(cur.ManagedBySecret.String)
		}
		// The runs that wait for a sign-in to the server resume with the delete (ADR 0096 A3.3): nothing they wait
		// for comes back.
		if _, err := runpark.ResolveServer(ctx, q, b, org, sid, "server_deleted"); err != nil {
			return err
		}
		if _, err := q.DeleteMCPServer(ctx, store.DeleteMCPServerParams{OrgID: org, ID: sid}); err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "mcp_server.delete", TargetKind: "mcp_server", TargetID: id, Before: serverSummary(cur),
		})
		return nil
	})
	return mapErr(err)
}

// Tools returns the tools of a server (all of the org's when serverID is empty).
func (s *Service) Tools(ctx context.Context, org pgtype.UUID, serverID string) ([]Tool, error) {
	q := store.New(s.pool)
	var rows []store.McpTool
	if serverID == "" {
		var err error
		if rows, err = q.ListMCPTools(ctx, org); err != nil {
			return nil, err
		}
	} else {
		sid, err := parseID(serverID)
		if err != nil {
			return nil, err
		}
		if _, err := q.GetMCPServer(ctx, store.GetMCPServerParams{OrgID: org, ID: sid}); err != nil {
			return nil, mapErr(err)
		}
		if rows, err = q.ListMCPToolsOfServer(ctx, store.ListMCPToolsOfServerParams{OrgID: org, ServerID: sid}); err != nil {
			return nil, err
		}
	}
	slug, err := q.GetOrgSlug(ctx, org)
	if err != nil {
		return nil, mapErr(err)
	}
	names := map[pgtype.UUID]string{}
	servers, err := q.ListMCPServers(ctx, org)
	if err != nil {
		return nil, err
	}
	for _, sv := range servers {
		names[sv.ID] = sv.Name
	}
	out := make([]Tool, 0, len(rows))
	for _, r := range rows {
		t := toTool(r)
		t.Unavailable = ToolNameProblem(slug, names[r.ServerID], r.Name)
		out = append(out, t)
	}
	return out, nil
}

// SetTwoApprovers turns the two-approver requirement of a tool on or off. It is off by default and
// applies to calls in the ask tier. Works on declared servers too.
func (s *Service) SetTwoApprovers(ctx context.Context, org pgtype.UUID, actor audit.Actor, serverID, tool string, required bool) (Tool, error) {
	sid, err := parseID(serverID)
	if err != nil {
		return Tool{}, err
	}
	var out store.McpTool
	err = s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		// The server lock, as in SyncTools: the sink catalog applies below.
		srv, err := q.LockMCPServerForToolSync(ctx, store.LockMCPServerForToolSyncParams{OrgID: org, ID: sid})
		if err != nil {
			return err
		}
		cur, err := q.GetMCPTool(ctx, store.GetMCPToolParams{OrgID: org, ServerID: sid, Name: tool})
		if err != nil {
			return err
		}
		if _, err = q.SetMCPToolTwoApprovers(ctx, store.SetMCPToolTwoApproversParams{OrgID: org, ServerID: sid, Name: tool, Required: required}); err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "mcp_tool.two_approvers", TargetKind: "mcp_tool", TargetID: serverID + "/" + tool,
			Before: map[string]any{"server": srv.Name, "tool": tool, "required": cur.RequiresTwoApprovers},
			After:  map[string]any{"server": srv.Name, "tool": tool, "required": required},
		})
		// A tool that requires two approvers has no catalog tier (ADR 0092 amendment 2026-12-14).
		if err := s.applyCatalogAfterSync(ctx, q, b, org, srv); err != nil {
			return err
		}
		out, err = q.GetMCPTool(ctx, store.GetMCPToolParams{OrgID: org, ServerID: sid, Name: tool})
		return err
	})
	if err != nil {
		return Tool{}, mapErr(err)
	}
	return toTool(out), nil
}

// SetTier moves a tool to a tier. It works on declared servers too: tiers are decisions about
// risk, not part of what a Secret declares. It clears the tool's review flag and approves the tool
// text the sync recorded last. expectedHash is that text's hash as the admin read it (Tool.ToolHash);
// see checkApproval.
func (s *Service) SetTier(ctx context.Context, org pgtype.UUID, actor audit.Actor, serverID, tool, tier, expectedHash string) (Tool, error) {
	if tier != TierAsk && tier != TierAuto && tier != TierNever {
		return Tool{}, invalid("tier must be %q, %q or %q", TierAsk, TierAuto, TierNever)
	}
	sid, err := parseID(serverID)
	if err != nil {
		return Tool{}, err
	}
	var out store.McpTool
	err = s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		// The server lock comes before the tool lock, as in SyncTools: a sync reads the rows of the server
		// without a row lock, so an approval that did not wait for it could be written over (#1216).
		srv, err := q.LockMCPServerForToolSync(ctx, store.LockMCPServerForToolSyncParams{OrgID: org, ID: sid})
		if err != nil {
			return err
		}
		cur, err := q.GetMCPToolForUpdate(ctx, store.GetMCPToolForUpdateParams{OrgID: org, ServerID: sid, Name: tool})
		if err != nil {
			return err
		}
		if err := checkApproval(cur, expectedHash); err != nil {
			return err
		}
		out, err = q.SetMCPToolTier(ctx, store.SetMCPToolTierParams{
			OrgID: org, ServerID: sid, Name: tool, Tier: store.McpTier(tier), SetBy: pgtype.Text{String: actor.String(), Valid: true},
		})
		if err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "mcp_tool.tier", TargetKind: "mcp_tool", TargetID: serverID + "/" + tool,
			Before: map[string]any{"server": srv.Name, "tool": tool, "tier": string(cur.Tier), "reviewFlag": cur.ReviewReason.Valid},
			After:  map[string]any{"server": srv.Name, "tool": tool, "tier": tier, "approvedHash": out.ApprovedHash.String},
		})
		return nil
	})
	if err != nil {
		return Tool{}, mapErr(err)
	}
	return toTool(out), nil
}

// AcknowledgeReview clears a tool's review flag without changing its tier, and approves the tool text
// the sync recorded last. expectedHash is as for SetTier.
func (s *Service) AcknowledgeReview(ctx context.Context, org pgtype.UUID, actor audit.Actor, serverID, tool, expectedHash string) (Tool, error) {
	sid, err := parseID(serverID)
	if err != nil {
		return Tool{}, err
	}
	var out store.McpTool
	err = s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		// The server lock comes before the tool lock, as in SyncTools: a sync reads the rows of the server
		// without a row lock, so an approval that did not wait for it could be written over (#1216).
		srv, err := q.LockMCPServerForToolSync(ctx, store.LockMCPServerForToolSyncParams{OrgID: org, ID: sid})
		if err != nil {
			return err
		}
		cur, err := q.GetMCPToolForUpdate(ctx, store.GetMCPToolForUpdateParams{OrgID: org, ServerID: sid, Name: tool})
		if err != nil {
			return err
		}
		if err := checkApproval(cur, expectedHash); err != nil {
			return err
		}
		out, err = q.AcknowledgeMCPToolReview(ctx, store.AcknowledgeMCPToolReviewParams{OrgID: org, ServerID: sid, Name: tool})
		if err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "mcp_tool.review", TargetKind: "mcp_tool", TargetID: serverID + "/" + tool,
			Before: map[string]any{"tierSetBy": cur.TierSetBy.String},
			After:  map[string]any{"server": srv.Name, "tool": tool, "tier": string(out.Tier), "approvedHash": out.ApprovedHash.String, "tierSetBy": out.TierSetBy.String},
		})
		return nil
	})
	if err != nil {
		return Tool{}, mapErr(err)
	}
	return toTool(out), nil
}

// SeenTool names a tool and the hash of its text (Tool.ToolHash) as an admin read it.
type SeenTool struct {
	Name     string
	ToolHash string
}

// ReviewAllResult says what ReviewAllTools changed.
type ReviewAllResult struct {
	// Reviewed are the tools it approved, as they are now.
	Reviewed []Tool
	// Removed is how many absent rows that no admin reviewed it deleted.
	Removed int
}

// maxReviewAll bounds one ReviewAllTools request. It is far above what a server can have waiting: at
// most MaxUnreviewedTools new tools and the changed tools an admin reviewed before.
const maxReviewAll = 4 * MaxUnreviewedTools

// waitingNow reports whether a tool's current text waits for an admin: the sync flagged a change, or no
// admin approved the text the sync recorded last.
func waitingNow(t store.McpTool) bool {
	return t.ReviewReason.Valid || (t.ToolHash.Valid && t.ToolHash.String != t.ApprovedHash.String)
}

// ReviewAllTools reviews the waiting tools of one server in one step (#1216 point c, ADR 0125). For each
// tool in seen it approves the text the sync recorded last, as AcknowledgeReview does, without changing
// the tier. Each hash must be the one stored: a tool whose text changed since the admin read it, or that
// the server no longer lists, is ErrToolChanged and nothing changes. A tool in seen that waits for nothing
// is left as it is. Then it deletes the rows of tools that no admin ever reviewed and that the server no
// longer lists: they are not served and they count toward MaxUnreviewedTools. When that makes room, the
// server's mark of the limit goes.
func (s *Service) ReviewAllTools(ctx context.Context, org pgtype.UUID, actor audit.Actor, serverID string, seen []SeenTool) (ReviewAllResult, error) {
	sid, err := parseID(serverID)
	if err != nil {
		return ReviewAllResult{}, err
	}
	if len(seen) > maxReviewAll {
		return ReviewAllResult{}, invalid("tools must name at most %d tools", maxReviewAll)
	}
	var res ReviewAllResult
	err = s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		// The server lock makes a sync of the server wait, so the rows read here stay as they are.
		srv, err := q.LockMCPServerForToolSync(ctx, store.LockMCPServerForToolSyncParams{OrgID: org, ID: sid})
		if err != nil {
			return err
		}
		done := map[string]bool{}
		for _, st := range seen {
			if done[st.Name] {
				return invalid("tools names %s more than once", st.Name)
			}
			done[st.Name] = true
			cur, err := q.GetMCPToolForUpdate(ctx, store.GetMCPToolForUpdateParams{OrgID: org, ServerID: sid, Name: st.Name})
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrToolChanged
			}
			if err != nil {
				return err
			}
			if !cur.Present {
				return ErrToolChanged
			}
			if !waitingNow(cur) {
				continue
			}
			if st.ToolHash == "" && cur.ToolHash.Valid {
				return invalid("toolHash of %s is required: the hash of the tool text you reviewed", st.Name)
			}
			if err := checkApproval(cur, st.ToolHash); err != nil {
				return err
			}
			out, err := q.AcknowledgeMCPToolReview(ctx, store.AcknowledgeMCPToolReviewParams{OrgID: org, ServerID: sid, Name: st.Name})
			if err != nil {
				return err
			}
			b.Org(audit.Event{
				Org: org, Actor: actor, Action: "mcp_tool.review", TargetKind: "mcp_tool", TargetID: serverID + "/" + st.Name,
				Before: map[string]any{"tierSetBy": cur.TierSetBy.String},
				After:  map[string]any{"server": srv.Name, "tool": st.Name, "tier": string(out.Tier), "approvedHash": out.ApprovedHash.String, "tierSetBy": out.TierSetBy.String, "reviewAll": true},
			})
			res.Reviewed = append(res.Reviewed, toTool(out))
		}
		removed, err := q.DeleteAbsentUnreviewedMCPTools(ctx, store.DeleteAbsentUnreviewedMCPToolsParams{OrgID: org, ServerID: sid})
		if err != nil {
			return err
		}
		res.Removed = len(removed)
		if res.Removed > 0 {
			// The count only: the names are the server's own text (as for mcp_server.unreviewed_tools_capped).
			b.Org(audit.Event{
				Org: org, Actor: actor, Action: "mcp_server.unreviewed_tools_removed", TargetKind: "mcp_server", TargetID: serverID,
				After: map[string]any{"server": srv.Name, "removed": res.Removed},
			})
		}
		if !srv.UnreviewedToolsCappedAt.Valid {
			return nil
		}
		rows, err := q.ListMCPToolsOfServer(ctx, store.ListMCPToolsOfServerParams{OrgID: org, ServerID: sid})
		if err != nil {
			return err
		}
		unreviewed := 0
		for _, t := range rows {
			if neverReviewed(t) {
				unreviewed++
			}
		}
		return markCapped(ctx, q, b, org, srv, 0, unreviewed)
	})
	if err != nil {
		return ReviewAllResult{}, mapErr(err)
	}
	return res, nil
}

// ListedTool is a tool as a server published it.
type ListedTool struct {
	Name         string
	Description  string
	InputSchema  json.RawMessage
	ReadOnlyHint bool
	// Title, Annotations and OutputSchema are the other members the model sees (#1132). They are as the
	// server published them; the sync sanitises them with the rest (mcptoolpin).
	Title        string
	Annotations  json.RawMessage
	OutputSchema json.RawMessage
}

// ContentHash is the SHA-256 (hex) of a tool's description and canonical input schema.
func ContentHash(description string, schema json.RawMessage) string {
	h := sha256.New()
	h.Write([]byte(description))
	h.Write([]byte{0})
	h.Write(canonicalJSON(schema))
	return hex.EncodeToString(h.Sum(nil))
}

// ToolContentHash is the hash SyncTools keeps for a tool: of what it stores and offers (the
// sanitised description and schema) and of what the server published. A tool's published text
// reaches the model unchanged where Koinon does not serve it (the gateway federates an auto tool's
// tools/list as is, ADR 0057), so a change only in what sanitising removes or cuts (an invisible
// character, text past the cap) is a change of the tool too. A tool whose published text needed no
// sanitising has the ContentHash of its text, as before.
func ToolContentHash(publishedDesc string, publishedSchema json.RawMessage, desc string, schema json.RawMessage) string {
	stored := ContentHash(desc, schema)
	pubSchema := canonicalJSON(publishedSchema)
	if publishedDesc == desc && bytes.Equal(pubSchema, canonicalJSON(schema)) {
		return stored
	}
	h := sha256.New()
	h.Write([]byte("published\x00"))
	h.Write([]byte(stored))
	h.Write([]byte{0})
	h.Write([]byte(publishedDesc))
	h.Write([]byte{0})
	h.Write(pubSchema)
	return hex.EncodeToString(h.Sum(nil))
}

// canonicalJSON re-encodes a JSON document with sorted keys and no insignificant space.
func canonicalJSON(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return []byte("{}")
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return b
}

// SyncResult says what a sync changed.
type SyncResult struct {
	New     []string
	Changed []string
	// Demoted are the changed tools that were in the auto tier and moved to ask.
	Demoted []string
	Absent  []string
	// Capped is how many new tools the sync did not store: the server is at MaxUnreviewedTools.
	Capped int
}

// markCapped keeps the server's mark of the limit of unreviewed tools (#1216). A sync that left new
// tools out marks the server; only the sync that sets the mark writes the audit event, so a server
// that lists new names without end gets one event, not one for each tool or each sync. A sync under
// the limit that left nothing out clears the mark: an admin reviewed tools since.
func markCapped(ctx context.Context, q *store.Queries, b audit.Batch, org pgtype.UUID, srv store.McpServer, capped, unreviewed int) error {
	if capped == 0 {
		if unreviewed < MaxUnreviewedTools && srv.UnreviewedToolsCappedAt.Valid {
			return q.ClearMCPServerToolsCapped(ctx, store.ClearMCPServerToolsCappedParams{OrgID: org, ID: srv.ID})
		}
		return nil
	}
	n, err := q.MarkMCPServerToolsCapped(ctx, store.MarkMCPServerToolsCappedParams{OrgID: org, ID: srv.ID})
	if err != nil || n == 0 {
		return err
	}
	// Fixed fields only: the names the server listed are its own text and are not stored.
	b.Org(audit.Event{
		Org: org, Actor: audit.System("koinon-reconciler:mcp-sync"), Action: "mcp_server.unreviewed_tools_capped",
		TargetKind: "mcp_server", TargetID: srv.ID.String(),
		After: map[string]any{"server": srv.Name, "limit": MaxUnreviewedTools},
	})
	return nil
}

// SyncTools records the tools a server listed. New tools enter the ask tier, known tools whose
// description or input schema changed are flagged for review (and keep their tier), tools the server
// no longer lists are marked absent. It is what the prober calls after a successful tools/list.
func (s *Service) SyncTools(ctx context.Context, org pgtype.UUID, serverID pgtype.UUID, listed []ListedTool) (SyncResult, error) {
	var res SyncResult
	err := s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		// The row lock makes two syncs of one server take turns, so the count of unreviewed tools
		// below stays correct until this sync commits.
		srv, err := q.LockMCPServerForToolSync(ctx, store.LockMCPServerForToolSyncParams{OrgID: org, ID: serverID})
		if err != nil {
			return err
		}
		known, err := q.ListMCPToolsOfServer(ctx, store.ListMCPToolsOfServerParams{OrgID: org, ServerID: serverID})
		if err != nil {
			return err
		}
		have := map[string]store.McpTool{}
		// Every row that no admin ever reviewed counts, present or absent: a server that lists other
		// names each time must not make room by dropping the names it listed before.
		unreviewed := 0
		for _, t := range known {
			have[t.Name] = t
			if neverReviewed(t) {
				unreviewed++
			}
		}
		var names []string
		for _, lt := range listed {
			if !toolPattern.MatchString(lt.Name) {
				s.log.Warn("an MCP server lists a tool with an unusable name; ignoring it", "server", srv.Name)
				continue
			}
			schema := lt.InputSchema
			if len(schema) == 0 || !json.Valid(schema) || schema[0] != '{' {
				schema = json.RawMessage(`{"type":"object"}`)
			}
			published := schema
			if len(lt.InputSchema) > 0 {
				published = lt.InputSchema
			}
			// The description and the schema's strings reach the model verbatim, so what is stored
			// and offered is the sanitised text (ADR 0057 amendment, #52); the hash covers the
			// published text as well (#684).
			desc, rep := mcpsanitize.Description(lt.Description)
			schema, srep := mcpsanitize.Schema(schema)
			rep.Capped, rep.Cleaned = rep.Capped || srep.Capped, rep.Cleaned || srep.Cleaned
			names = append(names, lt.Name)
			hash := ToolContentHash(lt.Description, published, desc, schema)
			// The pin covers every member the model sees (#1132): the same function builds the text
			// the gateway compares.
			pin, perr := PinOf(lt)
			if perr != nil {
				continue // the name check above passed; Normalise has the same rule
			}
			toolJSON, toolHash := []byte(pin.JSON()), pin.Hash()
			cur, ok := have[lt.Name]
			// A tool with an approved pin whose text moved is a change, even when the description and
			// the input schema did not (a new title, annotation or output schema). A tool already waiting
			// for review is not flagged again by every sync; the touch below keeps its observed text current.
			pinMoved := ok && cur.ApprovedHash.Valid && cur.ApprovedHash.String != toolHash && !cur.ReviewReason.Valid
			// A tool an admin reviewed before the pin existed never had its title, output schema or
			// annotation title reviewed: the old hash did not cover them. When the server publishes
			// one now, the tool goes back to review, and the sync does not adopt that text as approved.
			legacyExtra := ok && !cur.ApprovedHash.Valid && cur.TierSetBy.Valid && !cur.ReviewReason.Valid &&
				(pin.Title != "" || len(pin.OutputSchema) > 0 || (pin.Annotations != nil && pin.Annotations.Title != ""))
			switch {
			case !ok && unreviewed >= MaxUnreviewedTools:
				// At the limit: no row, and no name in the audit. The server is marked below.
				res.Capped++
			case !ok:
				unreviewed++
				if _, err := q.InsertMCPTool(ctx, store.InsertMCPToolParams{
					OrgID: org, ServerID: serverID, Name: lt.Name, Description: desc, InputSchema: schema, ContentHash: hash, ReadOnlyHint: lt.ReadOnlyHint,
					DescriptionOriginalLength: int64(rep.OriginalLen), DescriptionCapped: rep.Capped, DescriptionCleaned: rep.Cleaned,
					ToolJson: toolJSON, ToolHash: pgtype.Text{String: toolHash, Valid: true},
				}); err != nil {
					return err
				}
				res.New = append(res.New, lt.Name)
			case cur.ContentHash != hash && waitingForReview(cur):
				// The tool already waits for an admin: keep its text current for the review, keep its
				// review state, and write no event. The declaration still goes back to the default; that
				// reset is audited only when it changes something, so at most once for each admin action.
				out, err := q.UpdateMCPToolContent(ctx, store.UpdateMCPToolContentParams{
					OrgID: org, ServerID: serverID, Name: lt.Name, Description: desc, InputSchema: schema, ContentHash: hash,
					ReadOnlyHint: lt.ReadOnlyHint, ReviewReason: cur.ReviewReason,
					DescriptionOriginalLength: int64(rep.OriginalLen), DescriptionCapped: rep.Capped, DescriptionCleaned: rep.Cleaned,
					ToolJson: toolJSON, ToolHash: pgtype.Text{String: toolHash, Valid: true},
				})
				if err != nil {
					return err
				}
				if err := recordToolDeclarationReset(ctx, q, b, org, audit.System("koinon-reconciler:mcp-sync"), srv.Name, cur, out, ReasonContentChanged); err != nil {
					return err
				}
			case cur.ContentHash != hash || pinMoved || legacyExtra:
				reason := ReviewChanged
				if cur.Tier == store.McpTierAuto {
					reason = ReviewChangedDemoted
					res.Demoted = append(res.Demoted, lt.Name)
				}
				out, err := q.UpdateMCPToolContent(ctx, store.UpdateMCPToolContentParams{
					OrgID: org, ServerID: serverID, Name: lt.Name, Description: desc, InputSchema: schema, ContentHash: hash,
					ReadOnlyHint: lt.ReadOnlyHint, ReviewReason: pgtype.Text{String: reason, Valid: true},
					DescriptionOriginalLength: int64(rep.OriginalLen), DescriptionCapped: rep.Capped, DescriptionCleaned: rep.Cleaned,
					ToolJson: toolJSON, ToolHash: pgtype.Text{String: toolHash, Valid: true},
				})
				if err != nil {
					return err
				}
				// The query put the declaration back to the default; the audit says what it was.
				if err := recordToolDeclarationReset(ctx, q, b, org, audit.System("koinon-reconciler:mcp-sync"), srv.Name, cur, out, ReasonContentChanged); err != nil {
					return err
				}
				res.Changed = append(res.Changed, lt.Name)
			default:
				if err := q.TouchMCPTool(ctx, store.TouchMCPToolParams{
					OrgID: org, ServerID: serverID, Name: lt.Name, ReadOnlyHint: lt.ReadOnlyHint,
					DescriptionOriginalLength: int64(rep.OriginalLen), DescriptionCapped: rep.Capped, DescriptionCleaned: rep.Cleaned,
					ToolJson: toolJSON, ToolHash: pgtype.Text{String: toolHash, Valid: true},
				}); err != nil {
					return err
				}
				// A tool an admin reviewed before the pin existed, unchanged since: pin the text
				// the server publishes now.
				if err := q.AdoptMCPToolPin(ctx, store.AdoptMCPToolPinParams{OrgID: org, ServerID: serverID, Name: lt.Name}); err != nil {
					return err
				}
			}
		}
		for _, t := range known {
			if t.Present && !slices.Contains(names, t.Name) {
				res.Absent = append(res.Absent, t.Name)
			}
		}
		if len(res.Absent) > 0 {
			if err := q.MarkMCPToolsAbsent(ctx, store.MarkMCPToolsAbsentParams{OrgID: org, ServerID: serverID, Listed: names}); err != nil {
				return err
			}
		}
		if err := markCapped(ctx, q, b, org, srv, res.Capped, unreviewed); err != nil {
			return err
		}
		// A linked sink catalog entry applies to the tools as they are now (ADR 0092 amendment 2026-12-14).
		if err := s.applyCatalogAfterSync(ctx, q, b, org, srv); err != nil {
			return err
		}
		if len(res.New) == 0 && len(res.Changed) == 0 && len(res.Absent) == 0 {
			return nil
		}
		slices.Sort(res.New)
		slices.Sort(res.Changed)
		slices.Sort(res.Demoted)
		slices.Sort(res.Absent)
		b.Org(audit.Event{
			Org: org, Actor: audit.System("koinon-reconciler:mcp-sync"), Action: "mcp_tool.sync", TargetKind: "mcp_server", TargetID: serverID.String(),
			After: map[string]any{"server": srv.Name, "new": res.New, "changed": res.Changed, "demoted": res.Demoted, "absent": res.Absent},
		})
		return nil
	})
	return res, mapErr(err)
}

// RecordProbe stores one probe's result. A server turns unhealthy after FailureThreshold failures
// in a row and healthy again after one success; reason says what failed. synced says the probe's
// tool list was recorded (SyncTools). It returns the server and whether its health changed.
func (s *Service) RecordProbe(ctx context.Context, org, serverID pgtype.UUID, ok bool, reason string, synced bool) (Server, bool, error) {
	var out Server
	var changed bool
	err := s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		before, err := q.GetMCPServer(ctx, store.GetMCPServerParams{OrgID: org, ID: serverID})
		if err != nil {
			return err
		}
		reason = capReason(reason)
		row, err := q.RecordMCPServerProbe(ctx, store.RecordMCPServerProbeParams{
			OrgID: org, ID: serverID, Ok: ok, Threshold: FailureThreshold, Reason: reason, Synced: synced,
		})
		if err != nil {
			return err
		}
		out = toServer(row)
		changed = before.Health != row.Health
		if !changed || before.Health == store.McpHealthUnknown && row.Health == store.McpHealthHealthy {
			return nil
		}
		b.Org(audit.Event{
			Org: org, Actor: audit.System("koinon-reconciler:mcp-sync"), Action: "mcp_server.health", TargetKind: "mcp_server", TargetID: serverID.String(),
			Before: map[string]any{"name": before.Name, "health": string(before.Health)},
			After:  map[string]any{"name": row.Name, "health": string(row.Health), "reason": row.HealthReason.String},
		})
		return nil
	})
	return out, changed, mapErr(err)
}

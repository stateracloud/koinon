// SPDX-License-Identifier: Apache-2.0

package registryconn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// Errors of the store. None of them quotes a login.
var (
	ErrNotFound = errors.New("no such registry connection in this org")
	// ErrExists: the org has a connection at that host and port.
	ErrExists = errors.New("the org already has a registry connection at this host and port")
	// ErrAgentNotFound: the org has no such agent.
	ErrAgentNotFound = errors.New("no such agent in this org")
	// ErrNoGatewayKey: no gateway key is active, so a login cannot be sealed. Nothing is stored.
	ErrNoGatewayKey = errors.New("no gateway recipient key is active, so the login cannot be sealed to koinon-gateway; " +
		"after an install, the gateway recipient key Job activates one within minutes: try again then")
	// ErrNewLogin: the host, the port, the scheme or the user name changed, so the stored login does not fit: enter
	// it again. A login entered for one registry never goes to another host or port.
	ErrNewLogin = &InvalidError{Msg: "the host, the port, the login scheme or the user name changed: enter the password or token again"}
	// ErrLoginLost is a change with no new login of a connection whose login is lost with a lost gateway key.
	ErrLoginLost = &InvalidError{Msg: "the login is lost with a lost gateway key: enter the password or token again"}
)

// RecipientSource gives the public key of the gateway to seal a login to: the newest `active` one.
// *gatewaykeys.PublicKeys is one.
type RecipientSource interface {
	Current() (secretstore.RecipientPublicKey, error)
}

// Connection is a registry connection as an admin sees it. It never holds the login.
type Connection struct {
	ID            string
	Name          string
	Host          string
	Port          int
	PathPrefixes  []string
	Formats       []string
	DownloadHosts []string
	GoHosts       []string
	Placeholders  []string
	Scheme        string
	User          string
	// LoginLostAt is set when the login was cleared because the gateway key that sealed it is lost (ADR 0097,
	// amendment of 2026-12-17). An admin enters the login again; until then the State names no login of it.
	LoginLostAt *time.Time
	// AgentIDs are the agents that have a grant.
	AgentIDs  []string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Store keeps the registry connections of orgs.
type Store struct {
	pool      *pgxpool.Pool
	recipient RecipientSource
}

// NewStore returns the store. recipient is the gateway key that logins are sealed to; with nil no connection can
// be saved with a login (ErrNoGatewayKey).
func NewStore(pool *pgxpool.Pool, recipient RecipientSource) *Store {
	return &Store{pool: pool, recipient: recipient}
}

// seal seals the secret of the login of connection conn to the active gateway key. The clear value goes nowhere
// else: not to the database, the audit record or a log.
func (s *Store) seal(org, conn pgtype.UUID, secret string) ([]byte, error) {
	if s.recipient == nil {
		return nil, ErrNoGatewayKey
	}
	pub, err := s.recipient.Current()
	switch {
	case errors.Is(err, gatewaykeys.ErrNoActiveKey):
		return nil, ErrNoGatewayKey
	case err != nil:
		return nil, fmt.Errorf("registryconn: gateway recipient key: %w", err)
	}
	value := []byte(secret)
	defer clear(value)
	env, err := secretstore.SealV2(pub, Binding(org.String(), conn.String()), value)
	if err != nil {
		return nil, fmt.Errorf("registryconn: seal the login to the gateway recipient key: %w", err)
	}
	return json.Marshal(env)
}

// row is the public columns of a connection: every query result but the login. Its fields are those of the
// generated result types, in their order, so each converts to it.
type row struct {
	OrgID         pgtype.UUID
	ID            pgtype.UUID
	Name          string
	Host          string
	Port          int32
	PathPrefixes  []string
	Formats       []string
	DownloadHosts []string
	GoHosts       []string
	Placeholders  []string
	LoginScheme   string
	LoginUser     string
	LoginLostAt   pgtype.Timestamptz
	CreatedBy     pgtype.UUID
	CreatedAt     pgtype.Timestamptz
	UpdatedAt     pgtype.Timestamptz
}

func (r row) connection(agents []string) Connection {
	c := Connection{
		ID: r.ID.String(), Name: r.Name, Host: r.Host, Port: int(r.Port), PathPrefixes: r.PathPrefixes, Formats: r.Formats,
		DownloadHosts: r.DownloadHosts, GoHosts: r.GoHosts, Placeholders: r.Placeholders, Scheme: r.LoginScheme,
		User: r.LoginUser, AgentIDs: agents, CreatedAt: r.CreatedAt.Time, UpdatedAt: r.UpdatedAt.Time,
	}
	if r.LoginLostAt.Valid {
		t := r.LoginLostAt.Time
		c.LoginLostAt = &t
	}
	return c
}

// summary is what the audit record holds of a connection: never the login, only its scheme and user name.
func (r row) summary() map[string]any {
	return map[string]any{
		"name": r.Name, "host": r.Host, "port": r.Port, "pathPrefixes": r.PathPrefixes, "formats": r.Formats,
		"downloadHosts": r.DownloadHosts, "goHosts": r.GoHosts, "placeholders": r.Placeholders,
		"loginScheme": r.LoginScheme, "loginUser": r.LoginUser,
	}
}

// Create stores a new connection of org. platformAdmin says whether the caller is a platform admin.
func (s *Store) Create(ctx context.Context, org pgtype.UUID, actor audit.Actor, creator pgtype.UUID, platformAdmin bool, in Input) (Connection, error) {
	in, err := Normalize(in, platformAdmin, false)
	if err != nil {
		return Connection{}, err
	}
	uid, err := uuid.NewV7()
	if err != nil {
		return Connection{}, err
	}
	id := pgtype.UUID{Bytes: uid, Valid: true}
	login, err := s.seal(org, id, in.Secret)
	if err != nil {
		return Connection{}, err
	}
	var r row
	_, err = audit.InTx(ctx, s.pool, func(q *store.Queries, b audit.Batch) error {
		c, err := q.CreateRegistryConnection(ctx, store.CreateRegistryConnectionParams{
			OrgID: org, ID: id, Name: in.Name, Host: in.Host, Port: int32(in.Port), //nolint:gosec // Normalize bounds it
			PathPrefixes: in.PathPrefixes, Formats: in.Formats, DownloadHosts: in.DownloadHosts, GoHosts: in.GoHosts,
			Placeholders: in.Placeholders, LoginScheme: in.Scheme, LoginUser: in.User, Login: login, CreatedBy: creator,
		})
		if err != nil {
			return err
		}
		r = row(c)
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "registry_connection.create", TargetKind: "registry_connection",
			TargetID: id.String(), After: r.summary(),
		})
		return nil
	})
	if err != nil {
		return Connection{}, mapErr(err)
	}
	return r.connection(nil), nil
}

// Update replaces every field of connection id. An empty Secret keeps the stored login, unless the host, the port,
// the scheme or the user name changed (ErrNewLogin): the admin entered that login for that registry only.
func (s *Store) Update(ctx context.Context, org pgtype.UUID, actor audit.Actor, id string, platformAdmin bool, in Input) (Connection, error) {
	cid, err := parseUUID(id)
	if err != nil {
		return Connection{}, ErrNotFound
	}
	in, err = Normalize(in, platformAdmin, true)
	if err != nil {
		return Connection{}, err
	}
	var login []byte
	if in.Secret != "" {
		if login, err = s.seal(org, cid, in.Secret); err != nil {
			return Connection{}, err
		}
	}
	var r row
	var agents []string
	_, err = audit.InTx(ctx, s.pool, func(q *store.Queries, b audit.Batch) error {
		old, err := q.GetRegistryConnection(ctx, store.GetRegistryConnectionParams{OrgID: org, ID: cid})
		if err != nil {
			return err
		}
		if login == nil && old.LoginLostAt.Valid {
			return ErrLoginLost
		}
		if login == nil && (old.Host != in.Host || int(old.Port) != in.Port || old.LoginScheme != in.Scheme || old.LoginUser != in.User) {
			return ErrNewLogin
		}
		// The trigger registry_connections_login_follows checks the same rule again in the UPDATE itself, so a
		// concurrent change between the read above and here cannot keep a login for another registry.
		var c store.UpdateRegistryConnectionRow
		if login == nil {
			c, err = q.UpdateRegistryConnection(ctx, store.UpdateRegistryConnectionParams{
				OrgID: org, ID: cid, Name: in.Name, Host: in.Host, Port: int32(in.Port), //nolint:gosec // Normalize bounds it
				PathPrefixes: in.PathPrefixes, Formats: in.Formats, DownloadHosts: in.DownloadHosts, GoHosts: in.GoHosts,
				Placeholders: in.Placeholders, LoginScheme: in.Scheme, LoginUser: in.User,
			})
		} else {
			var w store.UpdateRegistryConnectionWithLoginRow
			w, err = q.UpdateRegistryConnectionWithLogin(ctx, store.UpdateRegistryConnectionWithLoginParams{
				OrgID: org, ID: cid, Name: in.Name, Host: in.Host, Port: int32(in.Port), //nolint:gosec // Normalize bounds it
				PathPrefixes: in.PathPrefixes, Formats: in.Formats, DownloadHosts: in.DownloadHosts, GoHosts: in.GoHosts,
				Placeholders: in.Placeholders, LoginScheme: in.Scheme, LoginUser: in.User, Login: login,
			})
			c = store.UpdateRegistryConnectionRow(w)
		}
		if err != nil {
			return err
		}
		r = row(c)
		after := r.summary()
		after["loginReplaced"] = login != nil
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "registry_connection.update", TargetKind: "registry_connection",
			TargetID: id, Before: row(old).summary(), After: after,
		})
		agents, err = grantedAgents(ctx, q, org, cid)
		return err
	})
	if err != nil {
		return Connection{}, mapErr(err)
	}
	return r.connection(agents), nil
}

// Delete removes connection id and its grants.
func (s *Store) Delete(ctx context.Context, org pgtype.UUID, actor audit.Actor, id string) error {
	cid, err := parseUUID(id)
	if err != nil {
		return ErrNotFound
	}
	_, err = audit.InTx(ctx, s.pool, func(q *store.Queries, b audit.Batch) error {
		old, err := q.GetRegistryConnection(ctx, store.GetRegistryConnectionParams{OrgID: org, ID: cid})
		if err != nil {
			return err
		}
		if _, err := q.DeleteRegistryConnection(ctx, store.DeleteRegistryConnectionParams{OrgID: org, ID: cid}); err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "registry_connection.delete", TargetKind: "registry_connection",
			TargetID: id, Before: row(old).summary(),
		})
		return nil
	})
	return mapErr(err)
}

// List returns the connections of org with the agents that have a grant.
func (s *Store) List(ctx context.Context, org pgtype.UUID) ([]Connection, error) {
	q := store.New(s.pool)
	rows, err := q.ListRegistryConnections(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]Connection, 0, len(rows))
	for _, c := range rows {
		agents, err := grantedAgents(ctx, q, org, c.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, row(c).connection(agents))
	}
	return out, nil
}

// Grant gives agent agentID of org the connection id. Both must be of org.
func (s *Store) Grant(ctx context.Context, org pgtype.UUID, actor audit.Actor, by pgtype.UUID, id, agentID string) error {
	return s.grant(ctx, org, actor, by, id, agentID, true)
}

// Revoke takes the grant of connection id from agent agentID back.
func (s *Store) Revoke(ctx context.Context, org pgtype.UUID, actor audit.Actor, id, agentID string) error {
	return s.grant(ctx, org, actor, pgtype.UUID{}, id, agentID, false)
}

func (s *Store) grant(ctx context.Context, org pgtype.UUID, actor audit.Actor, by pgtype.UUID, id, agentID string, give bool) error {
	cid, err := parseUUID(id)
	if err != nil {
		return ErrNotFound
	}
	aid, err := parseUUID(agentID)
	if err != nil {
		return ErrAgentNotFound
	}
	_, err = audit.InTx(ctx, s.pool, func(q *store.Queries, b audit.Batch) error {
		// Both reads are scoped by org: a connection or an agent of another org is not found.
		if _, err := q.GetRegistryConnection(ctx, store.GetRegistryConnectionParams{OrgID: org, ID: cid}); err != nil {
			return err
		}
		if _, err := q.GetAgent(ctx, store.GetAgentParams{OrgID: org, ID: aid}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrAgentNotFound
			}
			return err
		}
		var n int64
		action := "registry_connection.grant"
		if give {
			n, err = q.GrantRegistryConnection(ctx, store.GrantRegistryConnectionParams{
				OrgID: org, AgentID: aid, RegistryConnectionID: cid, GrantedBy: by,
			})
		} else {
			action = "registry_connection.revoke"
			n, err = q.RevokeRegistryConnection(ctx, store.RevokeRegistryConnectionParams{
				OrgID: org, AgentID: aid, RegistryConnectionID: cid,
			})
		}
		if err != nil || n == 0 {
			return err // no change: no audit event
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: action, TargetKind: "registry_connection", TargetID: id,
			After: map[string]any{"agentId": agentID},
		})
		return nil
	})
	return mapErr(err)
}

func grantedAgents(ctx context.Context, q *store.Queries, org, conn pgtype.UUID) ([]string, error) {
	gs, err := q.ListRegistryConnectionGrants(ctx, store.ListRegistryConnectionGrantsParams{OrgID: org, RegistryConnectionID: conn})
	if err != nil {
		return nil, err
	}
	out := make([]string, len(gs))
	for i, g := range gs {
		out[i] = g.AgentID.String()
	}
	return out, nil
}

func parseUUID(s string) (pgtype.UUID, error) {
	var u pgtype.UUID
	if err := u.Scan(s); err != nil || !u.Valid {
		return u, errors.New("not a UUID")
	}
	return u, nil
}

// mapErr maps a database error to an error of the store. The text of a database error can quote a value, so it is
// never passed on: only its kind.
func mapErr(err error) error {
	var pg *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case errors.As(err, &pg) && pg.Code == "23505":
		return ErrExists
	case errors.As(err, &pg) && pg.ConstraintName == "registry_connections_login_follows":
		return ErrNewLogin
	case errors.As(err, &pg):
		return &storeError{err: err}
	}
	return err
}

// storeError is a database error that the store refused for a reason it does not name to a caller.
type storeError struct{ err error }

func (e *storeError) Error() string {
	return "registryconn: the database refused the change of the registry connection"
}
func (e *storeError) Unwrap() error { return e.err }

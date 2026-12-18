// SPDX-License-Identifier: Apache-2.0

// Package probelimit is the per-org limit on the outward probes that org admins cause (issue #1857): the add-time
// check of a remote MCP server (internal/mcpservers, Diagnose) and the discovery of its authorization server
// (DiscoverOAuthClient). Both share one limit per org.
//
// Admit records each probe as an org audit event (ActionProbe, with the actor, the call and the host of the URL that
// the admin entered) before the probe sends a request. A discovery can then also read the resource metadata and the
// authorization server that the server names; the event names only the host of the entered URL. The limit counts these events: an org may make at most Limit probes in Window. The count
// and the record happen in one transaction under a per-org advisory lock, so the limit holds across API replicas.
// A refused call writes no event and sends no request, and it gets the fixed error ErrLimited.
//
// Prior art: GitLab's limit on webhook tests (5 a minute, checked before the outward call, answered with HTTP 429)
// and Sentry's rate-limit categories per organization. Koinon counts in Postgres, in the audit log that records
// each probe, so the record and the count cannot differ and no new store is needed.
package probelimit

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
)

const (
	// ActionProbe is the audit action of one outward probe. Its target is the host.
	ActionProbe = "outward.probe"
	// DefaultLimit is the probes per Window that one org may make when the setting is not given.
	DefaultLimit = 20
	// MaxLimit is the largest Limit the setting accepts.
	MaxLimit = 1000
	// Window is the time over which the probes of an org are counted.
	Window = time.Minute
)

// The calls that probe. They are the call field of the audit event.
const (
	CallCreateMCPServer     = "CreateMcpServer"
	CallUpdateMCPServer     = "UpdateMcpServer"
	CallDiscoverOAuthClient = "DiscoverOAuthClient"
)

// ErrLimited refuses a probe over the limit. Its text is the same for every refusal.
var ErrLimited = errors.New("too many outward checks for this org in the last minute; try again later")

// ErrNoLimiter refuses a probe when no limiter is configured.
var ErrNoLimiter = errors.New("the limit of outward checks is not configured")

// Probe is one outward probe that a caller is about to send.
type Probe struct {
	Org   pgtype.UUID
	Actor audit.Actor
	// Call is the call that probes (CallCreateMCPServer and the others).
	Call string
	// URL is the URL the probe goes to. Only its host is recorded.
	URL string
}

// Limiter admits the outward probes of an org within the limit. The zero value is not usable; call New.
type Limiter struct {
	db     audit.Beginner
	limit  int
	window time.Duration
}

// New returns a limiter of limit probes per Window for each org. It refuses a limit out of 1..MaxLimit.
func New(db audit.Beginner, limit int) (*Limiter, error) {
	if err := Validate(limit); err != nil {
		return nil, err
	}
	return &Limiter{db: db, limit: limit, window: Window}, nil
}

// Validate checks the setting of the limit.
func Validate(limit int) error {
	if limit < 1 || limit > MaxLimit {
		return fmt.Errorf("the limit of outward checks must be 1 to %d a minute, not %d", MaxLimit, limit)
	}
	return nil
}

// WithWindow returns a copy of l that counts over w. It is for tests that cannot wait a minute.
func (l *Limiter) WithWindow(w time.Duration) *Limiter {
	c := *l
	c.window = w
	return &c
}

// Limit is the probes per window that the limiter admits for one org.
func (l *Limiter) Limit() int { return l.limit }

// Host is the host of a probe URL, with its port when the URL names one; "" when the URL has none.
func Host(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if r := []rune(u.Host); len(r) > maxHost {
		return string(r[:maxHost])
	}
	return u.Host
}

// maxHost is the most characters of a host that an event records (the column target_id holds 300 characters).
const maxHost = 300

// Admit records p and returns nil when the org is within the limit; the caller then sends the probe. Over the limit
// it returns ErrLimited, and records nothing. A nil Limiter refuses with ErrNoLimiter.
func (l *Limiter) Admit(ctx context.Context, p Probe) error {
	if l == nil {
		return ErrNoLimiter
	}
	host := Host(p.URL)
	_, err := audit.InTx(ctx, l.db, func(q *store.Queries, b audit.Batch) error {
		if err := q.LockOrgOutwardProbes(ctx, p.Org); err != nil {
			return err
		}
		n, err := q.CountOrgOutwardProbes(ctx, store.CountOrgOutwardProbesParams{OrgID: p.Org, WindowSeconds: l.window.Seconds()})
		if err != nil {
			return err
		}
		if n >= int64(l.limit) {
			return ErrLimited
		}
		b.Org(audit.Event{
			Org: p.Org, Actor: p.Actor, Action: ActionProbe, TargetKind: "host", TargetID: host,
			After: map[string]string{"call": p.Call, "host": host},
		})
		return nil
	})
	return err
}

// SPDX-License-Identifier: Apache-2.0

// Package podauth authenticates a koinon-gateway pod to koinon-api (issue 1623, ADR 0132 amendment of 2026-12-02).
// A gateway pod sends the projected ServiceAccount token of its own pod as the bearer token. koinon-api checks it
// with TokenReview ([tokenreview.Reviewer], the verifier the Substrate provisioner uses) for the koinon-api
// audience, accepts only the ServiceAccounts of the gateway Deployments, and refuses a token that has no pod
// binding. The pod UID of the token goes into the request context.
//
// A copy id is bound to the pod: it is "<pod UID>-<16 hex characters>" (stateclient.NewCopyID with the pod UID as its
// base). [BindCopy] refuses any copy id that does not start with the UID of the calling pod, so the token of one
// pod cannot report, acknowledge or fetch as the copy of another. The binding is derived, not stored: it needs no
// table and no first-contact race, and a restarted container of the same pod keeps its pod prefix and gets a new
// nonce, as a copy must never reuse an id (acks are recorded under it).
package podauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stateracloud/koinon/internal/otlpauth"
	"github.com/stateracloud/koinon/internal/tokenreview"
)

// reviewTTL is how long a successful review is reused. It is short: a deleted pod loses access within this time,
// and never later than the exp of its token.
const reviewTTL = 45 * time.Second

// maxCached bounds the review cache; a full cache is cleared, never grown.
const maxCached = 4096

// NonceLen is the length of the boot nonce after the pod UID in a copy id (8 random bytes in hex).
const NonceLen = 16

// ErrNoIdentity says that the request carries no pod identity: it did not pass [Middleware].
var ErrNoIdentity = errors.New("podauth: the request has no pod identity")

// ErrCopyNotBound says that a copy id does not belong to the calling pod.
var ErrCopyNotBound = errors.New("podauth: the copy id does not belong to the calling pod")

// Reviewer checks a bearer token. [tokenreview.Reviewer] implements it.
type Reviewer interface {
	Review(ctx context.Context, token string) (tokenreview.Identity, error)
}

// Config configures [Middleware].
type Config struct {
	Reviewer Reviewer
	// Callers are the usernames ("system:serviceaccount:<namespace>:<name>") of the gateway ServiceAccounts. A valid
	// token of any other ServiceAccount gets a 403. Required.
	Callers []string
	// Metrics counts the refusals (the "missing" and "invalid" reasons of the OTLP listener, and "review_error" for a failed TokenReview call); may be nil.
	Metrics *otlpauth.Metrics
	Log     *slog.Logger
	// Now is the clock of the review cache; nil means time.Now. Tests set it.
	Now func() time.Time
}

type cached struct {
	id      Identity
	expires time.Time
}

// reviewCache keeps successful reviews, keyed by the SHA-256 of the token (the token itself is never stored).
type reviewCache struct {
	mu sync.Mutex
	m  map[[sha256.Size]byte]cached
}

func (c *reviewCache) get(key [sha256.Size]byte, now time.Time) (Identity, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok {
		return Identity{}, false
	}
	if !now.Before(e.expires) {
		delete(c.m, key)
		return Identity{}, false
	}
	return e.id, true
}

func (c *reviewCache) put(key [sha256.Size]byte, id Identity, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= maxCached {
		clear(c.m)
	}
	c.m[key] = cached{id: id, expires: expires}
}

// tokenExp reads the exp claim of a JWT without checking the signature. The value only ever shortens the cache
// time of a token that TokenReview already accepted; it never grants anything.
func tokenExp(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Exp == 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0), true
}

type ctxKey struct{}

// Identity is the pod identity that [Middleware] stored in a request context.
type Identity = tokenreview.Identity

// IdentityFrom returns the identity that [Middleware] stored in ctx.
func IdentityFrom(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(ctxKey{}).(Identity)
	return id, ok && id.PodUID != ""
}

// WithIdentity returns ctx carrying id. Only [Middleware] and tests call it.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// CopyIDPrefix is what every copy id of the pod with this UID starts with.
func CopyIDPrefix(podUID string) string { return podUID + "-" }

// BindCopy returns nil when copyID is a copy id of the pod that ctx identifies, and an error otherwise. It fails
// closed: a context with no pod identity is [ErrNoIdentity].
func BindCopy(ctx context.Context, copyID string) error {
	id, ok := IdentityFrom(ctx)
	if !ok {
		return ErrNoIdentity
	}
	nonce, found := strings.CutPrefix(copyID, CopyIDPrefix(id.PodUID))
	if !found || len(nonce) != NonceLen || !isLowerHex(nonce) {
		return ErrCopyNotBound
	}
	return nil
}

func isLowerHex(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// Middleware wraps next so that only a request with the token of a gateway pod reaches it. Every path is covered. A
// review that fails without a verdict (the API server is unreachable) is a 503. A refusal is a 401 (no token, a token the API server does not accept for the audience, or a token without a pod
// binding) or a 403 (a valid token of a ServiceAccount that is not a gateway's), with no body and no detail; the
// cause goes to the log, the token never does. A request that already carries a pod identity from an outer
// Middleware passes at once, so a nested wrap costs one TokenReview, not two.
func Middleware(cfg Config) (func(http.Handler) http.Handler, error) {
	if cfg.Reviewer == nil {
		return nil, errors.New("podauth: a Reviewer is required")
	}
	if len(cfg.Callers) == 0 {
		return nil, errors.New("podauth: at least one gateway ServiceAccount is required")
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	count := func(reason string) {
		if cfg.Metrics != nil {
			cfg.Metrics.Rejected.WithLabelValues(reason).Inc()
		}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	cache := &reviewCache{m: map[[sha256.Size]byte]cached{}}
	refuse := func(w http.ResponseWriter, code int) {
		if code == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		w.WriteHeader(code)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// An outer Middleware already reviewed this request (the listener and each service wrap the same
			// check): the identity in the context is only ever set here, so the inner wrap needs no second
			// TokenReview.
			if _, ok := IdentityFrom(r.Context()); ok {
				next.ServeHTTP(w, r)
				return
			}
			scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
			token = strings.TrimSpace(token)
			if !found || !strings.EqualFold(scheme, "Bearer") || token == "" {
				count("missing")
				refuse(w, http.StatusUnauthorized)
				return
			}
			key := sha256.Sum256([]byte(token))
			id, hit := cache.get(key, now())
			if !hit {
				var err error
				id, err = cfg.Reviewer.Review(r.Context(), token)
				if err != nil {
					if errors.Is(err, tokenreview.ErrUnavailable) {
						// No verdict: the client retries and does not treat it as a refused token.
						count("review_error")
						log.Error("gateway token review failed", "err", err)
						refuse(w, http.StatusServiceUnavailable)
						return
					}
					count("invalid")
					log.Warn("gateway token not accepted", "err", err)
					refuse(w, http.StatusUnauthorized)
					return
				}
				if id.PodUID != "" {
					expires := now().Add(reviewTTL)
					if exp, ok := tokenExp(token); ok && exp.Before(expires) {
						expires = exp
					}
					cache.put(key, id, expires)
				}
			}
			if id.PodUID == "" {
				count("invalid")
				log.Warn("gateway token has no pod binding", "user", id.Username)
				refuse(w, http.StatusUnauthorized)
				return
			}
			if !slices.Contains(cfg.Callers, id.Username) {
				count("invalid")
				log.Warn("gateway token of a ServiceAccount that is not a gateway's", "user", id.Username)
				refuse(w, http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), id)))
		})
	}, nil
}

// Scoped returns a middleware that applies scoped[path] to a request whose URL path is exactly that path and
// fallback to every other request, as [otlpauth.ScopedMiddleware] does for tokens: /v1/traces keeps agentd's own
// token, and a gateway token never admits it.
func Scoped(fallback func(http.Handler) http.Handler, scoped map[string]func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		fb := fallback(next)
		byPath := make(map[string]http.Handler, len(scoped))
		for p, mw := range scoped {
			byPath[p] = mw(next)
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if h, ok := byPath[r.URL.Path]; ok {
				h.ServeHTTP(w, r)
				return
			}
			fb.ServeHTTP(w, r)
		})
	}
}

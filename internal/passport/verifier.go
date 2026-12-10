// SPDX-License-Identifier: Apache-2.0

// Package passport checks an agent passport (ADR 0073, amendment of 2026-12-10, P3.6). koinon-gateway and
// koinon-api link it. The token format (ES256, typ koinon-passport+jwt, the 8 KiB limit, the RFC 7638 kid)
// is the passport profile of package jws; this package adds the key set and the claims.
//
// A Verifier accepts a passport only with alg ES256, the exact passport typ, the install's iss, exactly
// the one expected aud, a kid in its key set, iat and exp present with exp - iat at most MaxLifetime,
// and exp, iat and nbf (when present) within Skew of its clock. It takes a key only from its KeySource:
// it never reads the jku, x5u or jwk header parameters, and it uses a JWK only when its kty is EC, its
// crv P-256, its alg ES256 and its kid the thumbprint of the key. For an unknown kid it reads the keys
// again at most once per KeyRefetchInterval, as the actor token verifier does.
//
// Every refusal is one of the Err values below. Each matches ErrInvalid, except ErrUnavailable: then the
// keys could not be read and the passport was not judged. Reason gives a fixed text for each.
package passport

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sync"
	"time"

	"github.com/stateracloud/koinon/internal/jws"
)

// Limits of the verifier.
const (
	// Skew is how far the clocks of the signer and the verifier may differ (ADR 0073 decision 5).
	Skew = 60 * time.Second
	// MaxLifetime is the longest exp - iat of a passport (ADR 0073 decision 5).
	MaxLifetime = 900 * time.Second
	// KeyRefetchInterval is the shortest time between two reads of the keys. An unknown kid causes a
	// read at most this often, so a stream of made-up kids cannot flood the key source.
	KeyRefetchInterval = time.Minute
	// KeyMaxAge is how long keys that were read stay in use. After it the verifier reads them again, so a
	// key that left the set (a revoked or retired key) stops verifying. It equals the max-age of the JWK
	// set (P3.5), the time an outside receiver may keep a key (P3.6, added 2026-12-10). Keys older than
	// this are not used, even when the read fails.
	KeyMaxAge = 300 * time.Second

	// readTimeout bounds one read of the keys. The read does not stop when the request that started it
	// ends, because the other requests wait for it too.
	readTimeout = 10 * time.Second
)

// KeySource gives the published passport keys: the public JWKs of the keys in state next, current and
// previous (P1.6). In koinon-gateway and koinon-api it is the key table, read with the process's own
// database role (P3.6), never the JWK set that koinon-api serves.
type KeySource interface {
	PassportKeys(ctx context.Context) ([]jws.JWK, error)
}

// ErrInvalid matches every refusal of a passport.
var ErrInvalid = errors.New("passport: invalid passport")

// refusal is a passport failure with a fixed reason.
type refusal struct{ reason string }

func (e *refusal) Error() string { return "passport: invalid passport: " + e.reason }

// Is makes every refusal match ErrInvalid.
func (e *refusal) Is(target error) bool { return target == ErrInvalid }

// The refusals. The reason text is fixed and low-cardinality (Reason), so a later slice can map it to its
// own error, a log field or a metric label. None holds the token.
var (
	// ErrTooLong means the token is longer than jws.MaxPassportLen.
	ErrTooLong error = &refusal{"too_long"}
	// ErrMalformed means the token is not a compact JWS of three base64url parts with a JSON object
	// header and payload.
	ErrMalformed error = &refusal{"malformed"}
	// ErrAlgorithm means the alg is not ES256: none, HS256 and RS256 included.
	ErrAlgorithm error = &refusal{"alg"}
	// ErrType means the typ is not exactly koinon-passport+jwt.
	ErrType error = &refusal{"typ"}
	// ErrHeader means the header has no kid, or has a crit.
	ErrHeader error = &refusal{"header"}
	// ErrUnknownKey means the kid is not the kid of a usable key of the key set.
	ErrUnknownKey error = &refusal{"unknown_key"}
	// ErrSignature means the signature does not verify with the key of the kid.
	ErrSignature error = &refusal{"signature"}
	// ErrIssuer means iss is not the install's issuer.
	ErrIssuer error = &refusal{"issuer"}
	// ErrAudience means aud is not one string equal to the verifier's audience.
	ErrAudience error = &refusal{"audience"}
	// ErrExpired means exp is Skew or more in the past.
	ErrExpired error = &refusal{"expired"}
	// ErrNotYetValid means iat or nbf is more than Skew in the future.
	ErrNotYetValid error = &refusal{"not_yet_valid"}
	// ErrLifetime means exp or iat is absent or not a time, or exp - iat is not above zero and at most
	// MaxLifetime.
	ErrLifetime error = &refusal{"lifetime"}
)

// ErrUnavailable means the verifier has no fresh keys: the key source failed. It does not match
// ErrInvalid. The passport is refused all the same.
var ErrUnavailable = errors.New("passport: the passport keys are unavailable")

// Reason returns the fixed reason of an error from Verify: the reason of a refusal, "unavailable" for
// ErrUnavailable, "" for nil, and "invalid" for any other error.
func Reason(err error) string {
	var r *refusal
	switch {
	case err == nil:
		return ""
	case errors.As(err, &r):
		return r.reason
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	}
	return "invalid"
}

// formatRefusals maps the errors of the passport profile of package jws to the refusals.
var formatRefusals = map[error]error{
	jws.ErrTooLong:   ErrTooLong,
	jws.ErrMalformed: ErrMalformed,
	jws.ErrAlgorithm: ErrAlgorithm,
	jws.ErrType:      ErrType,
	jws.ErrHeader:    ErrHeader,
	jws.ErrSignature: ErrSignature,
}

func refusalOf(err error) error {
	if r, ok := formatRefusals[err]; ok {
		return r
	}
	return ErrMalformed
}

// Config configures a Verifier.
type Config struct {
	// Issuer is the install's issuer: the origin of --public-url, for example "https://koinon.example.com".
	Issuer string
	// Audience is the one audience the verifier accepts. WithAudience gives a verifier for another
	// audience on the same keys.
	Audience string
	// Keys is the key source.
	Keys KeySource
	// Now is the clock. Nil means time.Now. It is for tests.
	Now func() time.Time
}

// Claims are the checked registered claims of a passport, and its whole payload.
type Claims struct {
	Issuer   string
	Subject  string
	Audience string
	ID       string
	IssuedAt time.Time
	Expiry   time.Time
	// KeyID is the kid that signed the passport.
	KeyID string
	// Payload is the verified payload as the signer made it. The Koinon claims (P5) are read from it.
	Payload []byte
}

// Verifier checks passports for one audience. It is safe for concurrent use.
type Verifier struct {
	*keyCache
	issuer   string
	audience string
}

// NewVerifier returns a verifier for cfg. It does not read the keys: the first Verify does.
func NewVerifier(cfg Config) (*Verifier, error) {
	if err := checkIssuer(cfg.Issuer); err != nil {
		return nil, err
	}
	if cfg.Audience == "" {
		return nil, errors.New("passport: a verifier needs an audience")
	}
	if cfg.Keys == nil {
		return nil, errors.New("passport: a verifier needs a key source")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Verifier{keyCache: &keyCache{src: cfg.Keys, now: now}, issuer: cfg.Issuer, audience: cfg.Audience}, nil
}

// WithAudience returns a verifier for audience that shares v's issuer and keys.
func (v *Verifier) WithAudience(audience string) (*Verifier, error) {
	if audience == "" {
		return nil, errors.New("passport: a verifier needs an audience")
	}
	return &Verifier{keyCache: v.keyCache, issuer: v.issuer, audience: audience}, nil
}

// checkIssuer requires an origin: an http or https URL with a host and nothing after it.
func checkIssuer(issuer string) error {
	u, err := url.Parse(issuer)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.String() != issuer {
		return fmt.Errorf("passport: the issuer %q is not an origin (scheme and host only)", issuer)
	}
	return nil
}

// Verify checks token and returns its claims. A refusal matches ErrInvalid and is one of the Err values;
// a failed read of the keys is ErrUnavailable. The error never holds the token.
func (v *Verifier) Verify(ctx context.Context, token string) (Claims, error) {
	p, err := jws.ParsePassport(token)
	if err != nil {
		return Claims{}, refusalOf(err)
	}
	key, err := v.key(ctx, p.KeyID())
	if err != nil {
		return Claims{}, err
	}
	payload, err := p.Verify(key)
	if err != nil {
		return Claims{}, refusalOf(err)
	}
	c, err := v.check(payload)
	if err != nil {
		return Claims{}, err
	}
	c.KeyID, c.Payload = p.KeyID(), payload
	return c, nil
}

// check reads the registered claims with their exact names (encoding/json alone would also read "ISS"
// as iss) and applies the claim rules.
func (v *Verifier) check(payload []byte) (Claims, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(payload, &m); err != nil {
		return Claims{}, ErrMalformed
	}
	var c Claims
	if !str(m["iss"], &c.Issuer) || c.Issuer != v.issuer {
		return Claims{}, ErrIssuer
	}
	// aud is one string (P5.2). An array, even of one value, is refused.
	if !str(m["aud"], &c.Audience) || c.Audience != v.audience {
		return Claims{}, ErrAudience
	}
	_ = str(m["sub"], &c.Subject)
	_ = str(m["jti"], &c.ID)
	exp, okExp := numericDate(m["exp"])
	iat, okIat := numericDate(m["iat"])
	if !okExp || !okIat {
		return Claims{}, ErrLifetime
	}
	if life := exp.Sub(iat); life <= 0 || life > MaxLifetime {
		return Claims{}, ErrLifetime
	}
	now := v.now()
	switch err := jws.CheckTimes(now, iat, exp, Skew); {
	case errors.Is(err, jws.ErrExpired):
		return Claims{}, ErrExpired
	case err != nil:
		return Claims{}, ErrNotYetValid
	}
	// The passport has no nbf (P5.2); one that is present is checked as iat is.
	if raw, ok := m["nbf"]; ok {
		nbf, ok := numericDate(raw)
		if !ok {
			return Claims{}, ErrLifetime
		}
		if nbf.After(now.Add(Skew)) {
			return Claims{}, ErrNotYetValid
		}
	}
	c.IssuedAt, c.Expiry = iat, exp
	return c, nil
}

// str sets *dst to raw as a JSON string. It returns false when raw is absent or not a string.
func str(raw json.RawMessage, dst *string) bool {
	return raw != nil && json.Unmarshal(raw, dst) == nil
}

// maxNumericDate bounds a NumericDate, so the conversion to time.Time cannot overflow. It is in the year
// 36812.
const maxNumericDate = 1 << 40

// numericDate reads a NumericDate (RFC 7519 section 2): a JSON number of seconds since the epoch, maybe
// with a fraction.
func numericDate(raw json.RawMessage) (time.Time, bool) {
	// A float64, not a json.Number: json.Number also reads a JSON string such as "1765360800".
	// json.Unmarshal reads null as no change, so null is refused before it.
	var f float64
	if raw == nil || string(raw) == "null" || json.Unmarshal(raw, &f) != nil || f < 0 || f > maxNumericDate {
		return time.Time{}, false
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*1e9)), true
}

// keyCache holds the keys of the key source. The verifiers of one process for several audiences share
// it (WithAudience).
type keyCache struct {
	src KeySource
	now func() time.Time

	mu          sync.Mutex
	keys        map[string]*ecdsa.PublicKey // nil before the first good read
	readAt      time.Time                   // when the read that gave keys started
	lastAttempt time.Time                   // when the last read started; zero if never
	lastErr     error                       // the error of the last read, nil after a success
	inflight    chan struct{}               // closed when the read in flight ends; nil if none
	waiters     int                         // requests that wait for inflight now; for specs
}

// key returns the key of kid. It reads the keys when there are none, when they are older than
// KeyMaxAge, or when kid is unknown, but at most once per KeyRefetchInterval. The read runs without the
// lock, so requests with a known kid do not wait for it; a request that needs the read in flight waits
// for it to end.
func (c *keyCache) key(ctx context.Context, kid string) (*ecdsa.PublicKey, error) {
	c.mu.Lock()
	now := c.now()
	if k, ok := c.keys[kid]; ok && c.freshLocked(now) {
		c.mu.Unlock()
		return k, nil
	}
	switch wait := c.inflight; {
	case wait != nil:
		c.waiters++
		c.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
		c.mu.Lock()
		c.waiters--
		c.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
	case c.lastAttempt.IsZero() || now.Sub(c.lastAttempt) >= KeyRefetchInterval:
		c.lastAttempt = now
		done := make(chan struct{})
		c.inflight = done
		c.mu.Unlock()
		c.refresh(ctx, now, done)
	default:
		c.mu.Unlock()
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.freshLocked(c.now()) {
		if c.lastErr != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, c.lastErr)
		}
		return nil, ErrUnavailable
	}
	if k, ok := c.keys[kid]; ok {
		return k, nil
	}
	return nil, ErrUnknownKey
}

// errReadPanic is the read error that refresh keeps when the key source panics.
var errReadPanic = errors.New("passport: the key source panicked")

// refresh reads the keys, keeps them, and ends the read in flight: it clears inflight and closes done in a
// deferred call, so a panic in the key source cannot leave the requests that wait for it stuck.
func (c *keyCache) refresh(ctx context.Context, now time.Time, done chan struct{}) {
	var keys map[string]*ecdsa.PublicKey
	err := errReadPanic
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if err == nil {
			c.keys, c.readAt = keys, now
		}
		c.lastErr = err
		c.inflight = nil
		close(done)
	}()
	keys, err = c.read(ctx)
}

// freshLocked reports whether the keys are younger than KeyMaxAge. c.mu must be held.
func (c *keyCache) freshLocked(now time.Time) bool {
	return c.keys != nil && now.Sub(c.readAt) < KeyMaxAge
}

// read reads the key source and keeps the usable keys by kid. A JWK that is not a public ES256 key on
// P-256 with its RFC 7638 kid is left out. An empty set is a good read: every kid is then unknown.
func (c *keyCache) read(ctx context.Context) (map[string]*ecdsa.PublicKey, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()
	jwks, err := c.src.PassportKeys(ctx)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]*ecdsa.PublicKey, len(jwks))
	for _, j := range jwks {
		// PublicKey requires kid to be the thumbprint of the key, so one kid never names two keys.
		if pub, err := j.PublicKey(); err == nil {
			keys[j.Kid] = pub
		}
	}
	return keys, nil
}

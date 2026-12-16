// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/passport"
)

// The paths of the passport issuer's documents (ADR 0073, amendment of 2026-12-10, P3.4 and P3.5).
const (
	OpenIDConfigurationPath = "/.well-known/openid-configuration"
	JWKSPath                = "/.well-known/jwks.json"
)

const (
	// issuerCacheControl lets a receiver keep a document for 300 s (P3.5). The verifier reads its own keys
	// again after the same time (passport.KeyMaxAge).
	issuerCacheControl = "public, max-age=300"
	// jwksReadInterval is the shortest time between two reads of the key source. The documents are public and
	// need no session, so a flood of requests reads the key table at most this often.
	jwksReadInterval = 10 * time.Second
	// jwksReadTimeout bounds one read of the key source.
	jwksReadTimeout = 5 * time.Second
	// jwksFailureHold is how long a failed read answers the next requests, so that a key source that is down
	// is not read again for each request.
	jwksFailureHold = time.Second
)

// openIDConfiguration is the discovery document (P3.4): the minimal provider metadata of OpenID Connect Discovery
// that a receiver needs to find the keys, as the Kubernetes service account issuer serves it. It names no
// authorization endpoint: Koinon is no OAuth authorization server.
type openIDConfiguration struct {
	Issuer                           string   `json:"issuer"`
	JWKSURI                          string   `json:"jwks_uri"`
	ResponseTypesSupported           []string `json:"response_types_supported"`
	SubjectTypesSupported            []string `json:"subject_types_supported"`
	IDTokenSigningAlgValuesSupported []string `json:"id_token_signing_alg_values_supported"`
}

// jwkSet is the JWK set (P3.5). jws.JWK has the public members only: kty, crv, x, y, kid, alg and use.
type jwkSet struct {
	Keys []jws.JWK `json:"keys"`
}

// MountPassportIssuer serves the discovery document and the JWK set of the passport issuer on mux, outside the
// session: a receiver of a passport has no Koinon account. issuer is the install's issuer, an origin (the origin of the
// public URL, or koinon-api's in-cluster URL: ADR 0073 amendment 2026-12-14, D6). keys gives the published keys
// (passportkeys.Table): public keys only. Without an issuer, or with one that is not an origin, both paths answer
// 404, so they never fall through to the web UI.
func MountPassportIssuer(issuer string, keys passport.KeySource) func(*http.ServeMux) {
	if passport.IssuerOf(issuer) != issuer {
		issuer = ""
	}
	doc, _ := json.Marshal(openIDConfiguration{
		Issuer:                           issuer,
		JWKSURI:                          issuer + JWKSPath,
		ResponseTypesSupported:           []string{"id_token"},
		SubjectTypesSupported:            []string{"public", "pairwise"},
		IDTokenSigningAlgValuesSupported: []string{jws.AlgES256},
	})
	set := &jwksCache{src: keys}
	return func(mux *http.ServeMux) {
		mux.HandleFunc("GET "+OpenIDConfigurationPath, func(w http.ResponseWriter, r *http.Request) {
			if issuer == "" {
				http.NotFound(w, r)
				return
			}
			writeIssuerDocument(w, "application/json", doc)
		})
		mux.Handle("GET "+JWKSPath, set.handler(issuer != ""))
	}
}

// MountJWKS serves the JWK set of keys at path on mux, outside the session, as the passport JWK set is served: the
// same cache, headers and failure answer. It serves the client-assertion keys of private_key_jwt (ADR 0096,
// amendment of 2026-12-14 for #1806, item 3), which an authorization server reads at the jwks_uri of the client.
// With enabled false (the install has no https public URL) the path answers 404 and reads no key.
func MountJWKS(path string, enabled bool, keys passport.KeySource) func(*http.ServeMux) {
	set := &jwksCache{src: keys}
	return func(mux *http.ServeMux) { mux.Handle("GET "+path, set.handler(enabled)) }
}

// handler serves the JWK set of the cache, or 404 when enabled is false.
func (c *jwksCache) handler(enabled bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !enabled {
			http.NotFound(w, r)
			return
		}
		body, err := c.body(r.Context())
		if err != nil {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "the keys are not available", http.StatusServiceUnavailable)
			return
		}
		writeIssuerDocument(w, "application/jwk-set+json", body)
	})
}

func writeIssuerDocument(w http.ResponseWriter, contentType string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", issuerCacheControl)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(body)
}

// jwksCache keeps the JWK set it read last for jwksReadInterval, and a failed read for jwksFailureHold. One read
// runs at a time: the requests that come during a read wait for it and share its result, or leave when their
// own client leaves. A set older than the interval is never served.
type jwksCache struct {
	src passport.KeySource

	mu       sync.Mutex
	readAt   time.Time
	cached   []byte
	failedAt time.Time
	failed   error
	inflight *jwksRead
}

// jwksRead is one read of the key source. done closes when body and err are set.
type jwksRead struct {
	done chan struct{}
	body []byte
	err  error
}

// errJWKSRead is the result of a read that did not end, for example because the key source panicked.
var errJWKSRead = errors.New("the read of the passport keys did not end")

func (c *jwksCache) body(ctx context.Context) ([]byte, error) {
	c.mu.Lock()
	if c.cached != nil && time.Since(c.readAt) < jwksReadInterval {
		defer c.mu.Unlock()
		return c.cached, nil
	}
	if c.failed != nil && time.Since(c.failedAt) < jwksFailureHold {
		defer c.mu.Unlock()
		return nil, c.failed
	}
	if r := c.inflight; r != nil {
		c.mu.Unlock()
		select {
		case <-r.done:
			return r.body, r.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	r := &jwksRead{done: make(chan struct{}), err: errJWKSRead}
	c.inflight = r
	c.mu.Unlock()
	defer c.finish(r)
	// The read serves every request that waits for it, so the client of this request that leaves does not
	// stop it. jwksReadTimeout bounds it.
	r.body, r.err = c.read(context.WithoutCancel(ctx))
	return r.body, r.err
}

// finish records the result of r and lets the requests that wait for it go on.
func (c *jwksCache) finish(r *jwksRead) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if r.err != nil {
		c.failed, c.failedAt = r.err, now
	} else {
		c.cached, c.readAt, c.failed = r.body, now, nil
	}
	c.inflight = nil
	close(r.done)
}

func (c *jwksCache) read(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, jwksReadTimeout)
	defer cancel()
	keys, err := c.src.PassportKeys(ctx)
	if err != nil {
		return nil, err
	}
	public := make([]jws.JWK, 0, len(keys))
	for _, k := range keys {
		// Only a usable public ES256 key on P-256 with its RFC 7638 kid (P3.1, P3.3). The JWK type has no
		// private member, so none can be sent.
		if _, err := k.PublicKey(); err == nil {
			public = append(public, k)
		}
	}
	return json.Marshal(jwkSet{Keys: public})
}

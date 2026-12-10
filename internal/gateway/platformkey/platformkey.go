// SPDX-License-Identifier: Apache-2.0

// Package platformkey is the platform key check of the internal routes that koinon-api calls on
// koinon-gateway: the egress probe route (package proberoute, issue #1787) and the sign-in listener
// (package signinroute, issue #1798). The gateway has no Kubernetes API access (ADR 0097 12.3), so it
// cannot check a ServiceAccount token with TokenReview. A platform key takes its place.
//
// The design rules:
//
//   - The ensure-secrets Job makes each key as a hashed-token Secret (package ensuresecrets): key "token"
//     and key "token.sha256". koinon-api mounts only "token", and koinon-gateway mounts only
//     "token.sha256", so the gateway never holds the key.
//   - Each route has its own key. A key for one route opens no other route.
//   - The gateway compares the SHA-256 of the presented key with the hash in constant time.
//   - Both sides read their file on each request, so a new key needs no restart. A hash that cannot be
//     read refuses every request.
//   - An error names the file, never its content.
package platformkey

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/stateracloud/koinon/internal/gateway"
)

// MinKeyLength is the shortest key that a caller sends. The ensure-secrets Job makes 64 hex characters.
const MinKeyLength = 32

// Key names one platform key in errors, for example "egress probe key".
type Key string

// ReadHash reads the hash of the key from file: "sha256:" and 64 lower-case hex characters.
func (k Key) ReadHash(file string) (string, error) {
	b, err := os.ReadFile(file) //nolint:gosec // the path is the operator's flag
	if err != nil {
		return "", fmt.Errorf("read the hash of the %s: %w", k, err)
	}
	h := strings.TrimSpace(string(b))
	hex, ok := strings.CutPrefix(h, "sha256:")
	if !ok || len(hex) != 64 || strings.Trim(hex, "0123456789abcdef") != "" {
		return "", fmt.Errorf("the file %s does not hold the hash of the %s (sha256:<64 hex characters>)", file, k)
	}
	return h, nil
}

// Read reads the key from file. The key must be at least MinKeyLength characters with no white space.
func (k Key) Read(file string) (string, error) {
	b, err := os.ReadFile(file) //nolint:gosec // the path is the operator's flag
	if err != nil {
		return "", fmt.Errorf("read the %s: %w", k, err)
	}
	s := strings.TrimSpace(string(b))
	if len(s) < MinKeyLength || strings.ContainsAny(s, " \t\r\n") {
		return "", fmt.Errorf("the file %s does not hold %s %s of at least %d characters", file, k.article(), k, MinKeyLength)
	}
	return s, nil
}

// article is "an" before a name that starts with a vowel, else "a".
func (k Key) article() string {
	if k != "" && strings.ContainsRune("aeiou", rune(k[0])) {
		return "an"
	}
	return "a"
}

// Bearer returns the key of the one "Authorization: Bearer" header of hd. It reports false for no header,
// two headers, another scheme or an empty key. A route calls it before it reads the hash, so a request
// without a key costs no file read.
func Bearer(hd http.Header) (string, bool) {
	v := hd.Values("Authorization")
	if len(v) != 1 {
		return "", false
	}
	key, ok := strings.CutPrefix(v[0], "Bearer ")
	if !ok || key == "" {
		return "", false
	}
	return key, true
}

// Matches reports whether the hash of key is want ("sha256:<hex>"). The hashes are compared in constant
// time. An empty want matches no key.
func Matches(key, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(gateway.HashKey(key)), []byte(want)) == 1
}

// ValidURL reports whether raw is the URL of a route as koinon-api calls it: http(s), a host, and no
// user, query or fragment.
func ValidURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

// HTTPClient returns a copy of base (a plain client when nil) with timeout. It never follows a
// redirect: the key goes to koinon-gateway only.
func HTTPClient(base *http.Client, timeout time.Duration) *http.Client {
	hc := &http.Client{}
	if base != nil {
		c := *base
		hc = &c
	}
	hc.Timeout = timeout
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return hc
}

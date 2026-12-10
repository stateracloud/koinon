// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/stateracloud/koinon/internal/catalog"
)

// ErrRedirect is the error of a request whose answer was a redirect. No OAuth request of a sign-in follows a
// redirect (ADR 0096, amendment of 2026-12-09, A5.2 and A5.3).
var ErrRedirect = errors.New("the server answered with a redirect, which Koinon does not follow")

// NewHTTPClient returns the client of every OAuth request of a sign-in: discovery in koinon-api, and the
// registration, code exchange, refresh and revocation in the gateway (A5.3). It dials only the addresses that
// policy allows, and it checks them at dial time, so a name that resolves to a refused address later is still
// refused. It uses no proxy, because the policy checks the address that it dials. It follows no redirect: a 3xx
// answer is ErrRedirect. go-sdk's oauthex follows redirects unless the caller sets CheckRedirect, and turns off its
// own address checks when the caller brings a dialer (A5.2); this client does both.
//
// tlsConfig is the trust of the requests; nil is the system roots. Its minimum version is TLS 1.2 at least.
func NewHTTPClient(policy catalog.URLPolicy, tlsConfig *tls.Config) *http.Client {
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if tlsConfig != nil {
		tc = tlsConfig.Clone()
		tc.MinVersion = max(tc.MinVersion, tls.VersionTLS12)
	}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext:            policy.DialContext(&net.Dialer{Timeout: 5 * time.Second}),
			TLSClientConfig:        tc,
			TLSHandshakeTimeout:    5 * time.Second,
			ResponseHeaderTimeout:  8 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
			ForceAttemptHTTP2:      true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return ErrRedirect },
	}
}

// SPDX-License-Identifier: Apache-2.0

package podauth_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/gateway/stateclient"
	"github.com/stateracloud/koinon/internal/tokenreview"
)

const (
	account = "system:serviceaccount:koinon:koinon-model-gateway"
	podA    = "00000000-0000-4000-8000-00000000000a"
	podB    = "00000000-0000-4000-8000-00000000000b"
)

type fake map[string]tokenreview.Identity

func (f fake) Review(_ context.Context, tok string) (tokenreview.Identity, error) {
	if id, ok := f[tok]; ok {
		return id, nil
	}
	return tokenreview.Identity{}, errors.New("not authenticated")
}

func TestMiddleware(t *testing.T) {
	rv := fake{
		"koinon_test_not-a-real-token-a":       {Username: account, PodUID: podA},
		"koinon_test_not-a-real-token-unbound": {Username: account},
		"koinon_test_not-a-real-token-other":   {Username: "system:serviceaccount:koinon:other", PodUID: podA},
	}
	mw, err := podauth.Middleware(podauth.Config{Reviewer: rv, Callers: []string{account}})
	if err != nil {
		t.Fatal(err)
	}
	var seen podauth.Identity
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, _ = podauth.IdentityFrom(r.Context())
	}))
	for _, tc := range []struct {
		name, auth string
		want       int
	}{
		{"no header", "", http.StatusUnauthorized},
		{"not a bearer", "Basic abc", http.StatusUnauthorized},
		{"an unknown token", "Bearer koinon_test_not-a-real-token-x", http.StatusUnauthorized},
		{"no pod binding", "Bearer koinon_test_not-a-real-token-unbound", http.StatusUnauthorized},
		{"another ServiceAccount", "Bearer koinon_test_not-a-real-token-other", http.StatusForbidden},
		{"a gateway pod", "Bearer koinon_test_not-a-real-token-a", http.StatusOK},
	} {
		seen = podauth.Identity{}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/koinon.gateway.v1alpha1.GatewayStateService/Report", nil)
		if tc.auth != "" {
			r.Header.Set("Authorization", tc.auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, w.Code, tc.want)
		}
		if (tc.want == http.StatusOK) != (seen.PodUID == podA) {
			t.Errorf("%s: identity in context = %+v", tc.name, seen)
		}
	}
}

func TestMiddlewareFailsClosed(t *testing.T) {
	if _, err := podauth.Middleware(podauth.Config{Callers: []string{account}}); err == nil {
		t.Error("no Reviewer: want an error")
	}
	if _, err := podauth.Middleware(podauth.Config{Reviewer: fake{}}); err == nil {
		t.Error("no callers: want an error")
	}
}

func TestBindCopy(t *testing.T) {
	ctx := podauth.WithIdentity(context.Background(), podauth.Identity{Username: account, PodUID: podA})
	own, err := stateclient.NewCopyID(podA)
	if err != nil {
		t.Fatal(err)
	}
	other, err := stateclient.NewCopyID(podB)
	if err != nil {
		t.Fatal(err)
	}
	if err := podauth.BindCopy(ctx, own); err != nil {
		t.Errorf("a copy id made by stateclient.NewCopyID(pod UID): %v", err)
	}
	for name, id := range map[string]string{
		"another pod's": other, "empty": "", "the bare UID": podA, "a short nonce": podA + "-ab",
		"an upper-case nonce": podA + "-ABCDEF0123456789", "a trailing part": own + "x",
	} {
		if err := podauth.BindCopy(ctx, id); !errors.Is(err, podauth.ErrCopyNotBound) {
			t.Errorf("%s: %v, want ErrCopyNotBound", name, err)
		}
	}
	if err := podauth.BindCopy(context.Background(), own); !errors.Is(err, podauth.ErrNoIdentity) {
		t.Errorf("no identity: %v, want ErrNoIdentity", err)
	}
	unbound := podauth.WithIdentity(context.Background(), podauth.Identity{Username: account})
	if err := podauth.BindCopy(unbound, own); !errors.Is(err, podauth.ErrNoIdentity) {
		t.Errorf("an identity without a pod UID: %v, want ErrNoIdentity", err)
	}
}

func TestScoped(t *testing.T) {
	mark := func(name string) func(http.Handler) http.Handler {
		return func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(name)) })
		}
	}
	h := podauth.Scoped(mark("pod"), map[string]func(http.Handler) http.Handler{"/v1/traces": mark("traces")})(http.NotFoundHandler())
	for path, want := range map[string]string{"/v1/traces": "traces", "/v1/traces/": "pod", "/v1/logs": "pod"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil))
		if got := w.Body.String(); got != want {
			t.Errorf("%s served by %q, want %q", path, got, want)
		}
	}
}

type counting struct{ n int }

func (c *counting) Review(context.Context, string) (tokenreview.Identity, error) {
	c.n++
	return tokenreview.Identity{Username: account, PodUID: podA}, nil
}

// A listener wrap and a service wrap around the same handler cost one TokenReview per request.
func TestNestedMiddlewareReviewsOnce(t *testing.T) {
	rv := &counting{}
	mw, err := podauth.Middleware(podauth.Config{Reviewer: rv, Callers: []string{account}})
	if err != nil {
		t.Fatal(err)
	}
	h := mw(mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/koinon.gateway.v1alpha1.GatewayStateService/Report", nil)
	r.Header.Set("Authorization", "Bearer koinon_test_not-a-real-token-a")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || rv.n != 1 {
		t.Errorf("status %d with %d reviews, want 200 with 1", w.Code, rv.n)
	}
}

type scripted struct {
	calls int
	err   error
	id    tokenreview.Identity
}

func (s *scripted) Review(context.Context, string) (tokenreview.Identity, error) {
	s.calls++
	return s.id, s.err
}

func serve(t *testing.T, h http.Handler, tok string) int {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/koinon.gateway.v1alpha1.GatewayStateService/Report", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

// A review that fails without a verdict is a 503, not a 401, and nothing is cached from it.
func TestReviewErrorIs503(t *testing.T) {
	rv := &scripted{err: fmt.Errorf("token review: %w: %w", tokenreview.ErrUnavailable, errors.New("timeout"))}
	mw, err := podauth.Middleware(podauth.Config{Reviewer: rv, Callers: []string{account}})
	if err != nil {
		t.Fatal(err)
	}
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for range 2 {
		if got := serve(t, h, "koinon_test_not-a-real-token-a"); got != http.StatusServiceUnavailable {
			t.Fatalf("status %d, want 503", got)
		}
	}
	if rv.calls != 2 {
		t.Errorf("reviews = %d, want 2 (a failure is not cached)", rv.calls)
	}
}

// A successful review is reused for the TTL and then checked again.
func TestReviewCache(t *testing.T) {
	rv := &scripted{id: tokenreview.Identity{Username: account, PodUID: podA}}
	now := time.Unix(1_000_000, 0)
	mw, err := podauth.Middleware(podauth.Config{Reviewer: rv, Callers: []string{account}, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for range 3 {
		if got := serve(t, h, "koinon_test_not-a-real-token-a"); got != http.StatusOK {
			t.Fatalf("status %d, want 200", got)
		}
	}
	if rv.calls != 1 {
		t.Errorf("reviews = %d, want 1", rv.calls)
	}
	now = now.Add(time.Minute)
	rv.err = errors.New("token review: not authenticated")
	if got := serve(t, h, "koinon_test_not-a-real-token-a"); got != http.StatusUnauthorized {
		t.Errorf("after the TTL: status %d, want 401", got)
	}
}

// The cache never outlives the exp of the token.
func TestReviewCacheStopsAtExp(t *testing.T) {
	rv := &scripted{id: tokenreview.Identity{Username: account, PodUID: podA}}
	now := time.Unix(1_000_000, 0)
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, now.Add(5*time.Second).Unix())))
	tok := "koinon_test." + payload + ".not-a-real-signature"
	mw, err := podauth.Middleware(podauth.Config{Reviewer: rv, Callers: []string{account}, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	serve(t, h, tok)
	now = now.Add(10 * time.Second)
	serve(t, h, tok)
	if rv.calls != 2 {
		t.Errorf("reviews = %d, want 2 (the token expired at 5 s)", rv.calls)
	}
}

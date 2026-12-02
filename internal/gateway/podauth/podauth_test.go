// SPDX-License-Identifier: Apache-2.0

package podauth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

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

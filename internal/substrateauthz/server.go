// SPDX-License-Identifier: Apache-2.0

package substrateauthz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/stateracloud/koinon/internal/execution"
)

// AtespacesPath is the ensure path of the provisioner's interface: POST {"name": "<workspace name>"}. The answer is
// 200 when the atespace exists and its policy is right, 400 for a name that is no workspace name, 401 for a
// missing or invalid token, 403 for a caller that is not allowed, 409 when the atespace belongs to another
// install (its access policy names a ServiceAccount that is not this install's), and 502 when Substrate refused
// or was unreachable. The call is idempotent: the caller retries any non-200 answer on its next pass.
const AtespacesPath = "/v1/atespaces"

// Ensurer is what the server runs.
type Ensurer interface {
	EnsureAtespace(ctx context.Context, name string) error
}

// Authenticator turns a bearer token into the caller's username, or fails.
type Authenticator interface {
	Authenticate(ctx context.Context, token string) (string, error)
}

// Server is the provisioner's HTTP side. A token that is valid is not enough: the caller must be one of Callers,
// the usernames ("system:serviceaccount:<ns>:<name>") of the components that may ask. Today that is the reconciler.
type Server struct {
	Ensurer Ensurer
	Auth    Authenticator
	Callers []string
	Log     *slog.Logger
}

// LegacyAtespacesPath cleans up one org atespace of the form from before issue #1548: POST {"name": "kw-<16 hex>"}.
// The answer is 200 with {"outcome": "...", "reason": "..."} (the values of [execution.LegacyCleanup]), 409 when
// the atespace's access policy names another install, and otherwise as for [AtespacesPath]. It is served only when
// the Ensurer is a [LegacyCleaner].
const LegacyAtespacesPath = "/v1/legacy-atespaces/cleanup"

// LegacyCleaner is the clean-up the server runs for [LegacyAtespacesPath] ([Provisioner.CleanupLegacyAtespace]).
type LegacyCleaner interface {
	CleanupLegacyAtespace(ctx context.Context, name string) (execution.LegacyCleanup, string, error)
}

// Handler serves [AtespacesPath] and, when the Ensurer can, [LegacyAtespacesPath].
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+AtespacesPath, s.ensure)
	if c, ok := s.Ensurer.(LegacyCleaner); ok {
		mux.HandleFunc("POST "+LegacyAtespacesPath, func(w http.ResponseWriter, r *http.Request) { s.cleanup(w, r, c) })
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return mux
}

func (s *Server) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// admit authenticates the caller and reads the request's name. It answers the error itself and returns false
// when the request goes no further.
func (s *Server) admit(w http.ResponseWriter, r *http.Request) (string, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		http.Error(w, "a bearer token is required", http.StatusUnauthorized)
		return "", false
	}
	who, err := s.Auth.Authenticate(r.Context(), strings.TrimSpace(token))
	if err != nil {
		// The cause is logged, not answered: a TokenReview the API server forbids shows here.
		s.log().Warn("provisioner: token not accepted", "err", err)
		http.Error(w, "the token is not valid", http.StatusUnauthorized)
		return "", false
	}
	if !slices.Contains(s.Callers, who) {
		s.log().Warn("provisioner: caller not allowed", "caller", who)
		http.Error(w, "this caller may not ask", http.StatusForbidden)
		return "", false
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&req); err != nil {
		http.Error(w, "the body is not the request", http.StatusBadRequest)
		return "", false
	}
	return req.Name, true
}

func (s *Server) cleanup(w http.ResponseWriter, r *http.Request, c LegacyCleaner) {
	name, ok := s.admit(w, r)
	if !ok {
		return
	}
	outcome, reason, err := c.CleanupLegacyAtespace(r.Context(), name)
	switch {
	case errors.Is(err, ErrName):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case errors.Is(err, execution.ErrForeign):
		s.log().Warn("provisioner: legacy atespace belongs to another install; not cleaned up", "atespace", name, "err", err)
		http.Error(w, err.Error(), http.StatusConflict)
		return
	case err != nil:
		s.log().Error("provisioner: clean up legacy atespace", "atespace", name, "err", err)
		http.Error(w, "Substrate refused or was unreachable", http.StatusBadGateway)
		return
	}
	if outcome == execution.LegacyCleaned || outcome == execution.LegacyNotProven {
		s.log().Info("provisioner: legacy atespace", "atespace", name, "outcome", string(outcome), "reason", reason)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"outcome": string(outcome), "reason": reason})
}

func (s *Server) ensure(w http.ResponseWriter, r *http.Request) {
	name, ok := s.admit(w, r)
	if !ok {
		return
	}
	req := struct{ Name string }{name}
	if err := s.Ensurer.EnsureAtespace(r.Context(), req.Name); err != nil {
		if errors.Is(err, ErrName) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if errors.Is(err, execution.ErrForeign) {
			// A policy of another install is on the atespace: a retry gives the same answer until an operator
			// adopts the atespace (issue #1548). The cause is logged and answered: it names no secret.
			s.log().Warn("provisioner: atespace belongs to another install", "atespace", req.Name, "err", err)
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		s.log().Error("provisioner: ensure atespace", "atespace", req.Name, "err", err)
		http.Error(w, "Substrate refused or was unreachable", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// TokenReviewer authenticates a ServiceAccount token with the Kubernetes TokenReview API, for one audience.
// The provisioner's ServiceAccount needs the right to create a TokenReview (a ClusterRole in the chart).
type TokenReviewer struct {
	Kube     kubernetes.Interface
	Audience string
}

// Authenticate implements [Authenticator].
func (t TokenReviewer) Authenticate(ctx context.Context, token string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	got, err := t.Kube.AuthenticationV1().TokenReviews().Create(ctx, &authnv1.TokenReview{
		Spec: authnv1.TokenReviewSpec{Token: token, Audiences: []string{t.Audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("token review: %w", err)
	}
	if !got.Status.Authenticated {
		return "", errors.New("token review: not authenticated")
	}
	// A reviewer that ignores Spec.Audiences returns none: then the token is not for this audience.
	if !slices.Contains(got.Status.Audiences, t.Audience) {
		return "", errors.New("token review: the token is not for this audience")
	}
	return got.Status.User.Username, nil
}

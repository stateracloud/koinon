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

// AtespacesPath is the one path of the provisioner's interface: POST {"name": "<workspace name>"}. The answer is
// 200 when the atespace exists and its policy is right, 400 for a name that is no workspace name, 401 for a
// missing or invalid token, 403 for a caller that is not allowed or a name without this install's owner prefix
// ([ErrOwner]), 409 when the atespace belongs to another
// install (its access policy names a ServiceAccount that is not this install's), and 502 when Substrate refused
// or was unreachable. The call is idempotent: the caller retries any non-200 answer on its next pass.
const AtespacesPath = "/v1/atespaces"

// LegacyAtespacesPath is the path of the clean-up of an atespace of the old form (issue #1563): POST {"name":
// "<kw-16 hex>"}. One call is one bounded step. The answer is 200 with {"step": "<stage>"}: the stage that still
// has an object after the call, "done" when this call deleted the atespace, or "absent" when the atespace was not
// there (never made, or deleted before). It is 400 for a name that is not of the old form, 401 and 403 as for
// [AtespacesPath], 409 when the access policy names a ServiceAccount of another install (the atespace is left
// alone), 409 with the header [RefusalHeader] set to [RefusalBorrowed] when an actor borrows a tag that the step
// would delete (a short state: the caller retries with a backoff), 422 when the policy does not prove that this
// install owns it (also left alone), and 502 when Substrate refused or was unreachable. The caller repeats the call
// until "done" or "absent"; it decides when a call is safe (the fence of the reconciler, ADR 0128 amendment).
const LegacyAtespacesPath = "/v1/legacy-atespaces"

// RefusalHeader names why the provisioner answered 409 when the cause is not another install. Its one value is
// [RefusalBorrowed]; a 409 without it is [execution.ErrForeign].
const RefusalHeader = "Koinon-Refusal"

// RefusalBorrowed is the [RefusalHeader] value for [execution.ErrBorrowed].
const RefusalBorrowed = "borrowed"

// Ensurer is what the server runs.
type Ensurer interface {
	EnsureAtespace(ctx context.Context, name string) error
}

// LegacyCleaner is what the server runs for [LegacyAtespacesPath]. Nil serves no such path.
type LegacyCleaner interface {
	CleanLegacyAtespace(ctx context.Context, name string) (CleanupStep, error)
}

// Authenticator turns a bearer token into the caller's username, or fails.
type Authenticator interface {
	Authenticate(ctx context.Context, token string) (string, error)
}

// Server is the provisioner's HTTP side. A token that is valid is not enough: the caller must be one of Callers,
// the usernames ("system:serviceaccount:<ns>:<name>") of the components that may ask. Today that is the reconciler.
type Server struct {
	Ensurer Ensurer
	// Cleaner removes atespaces of the old form; nil turns that path off.
	Cleaner LegacyCleaner
	Auth    Authenticator
	Callers []string
	Log     *slog.Logger
}

// Handler serves [AtespacesPath].
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+AtespacesPath, s.ensure)
	if s.Cleaner != nil {
		mux.HandleFunc("POST "+LegacyAtespacesPath, s.cleanLegacy)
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

// request authenticates the caller and reads the atespace name of the body. It answers and returns false when
// the call must stop.
func (s *Server) request(w http.ResponseWriter, r *http.Request) (name string, ok bool) {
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

// cleanLegacy serves [LegacyAtespacesPath].
func (s *Server) cleanLegacy(w http.ResponseWriter, r *http.Request) {
	name, ok := s.request(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 100*time.Second)
	defer cancel()
	step, err := s.Cleaner.CleanLegacyAtespace(ctx, name)
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"step": string(step)})
	case errors.Is(err, ErrName):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, execution.ErrForeign):
		s.log().Warn("provisioner: legacy atespace belongs to another install, left alone", "atespace", name, "err", err)
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, execution.ErrBorrowed):
		// An actor was made after the step listed the actors. The tags stay; the next call deletes that actor first.
		s.log().Warn("provisioner: a tag of a legacy atespace is borrowed by an actor, deleted no tag", "atespace", name, "err", err)
		w.Header().Set(RefusalHeader, RefusalBorrowed)
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, execution.ErrUnproven):
		s.log().Warn("provisioner: ownership of a legacy atespace is not proven, left alone", "atespace", name, "err", err)
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	default:
		s.log().Error("provisioner: clean up legacy atespace", "atespace", name, "err", err)
		http.Error(w, "Substrate refused or was unreachable", http.StatusBadGateway)
	}
}

func (s *Server) ensure(w http.ResponseWriter, r *http.Request) {
	name, ok := s.request(w, r)
	if !ok {
		return
	}
	if err := s.Ensurer.EnsureAtespace(r.Context(), name); err != nil {
		if errors.Is(err, ErrName) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if errors.Is(err, ErrOwner) {
			// The name carries another install's owner (or none): this provisioner never acts on it. The
			// reconciler asks only for its own names, so this is a caller with another install mark.
			s.log().Warn("provisioner: atespace name of another install", "atespace", name)
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if errors.Is(err, execution.ErrForeign) {
			// A policy of another install is on the atespace: a retry gives the same answer until an operator
			// adopts the atespace (issue #1548). The cause is logged and answered: it names no secret.
			s.log().Warn("provisioner: atespace belongs to another install", "atespace", name, "err", err)
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		s.log().Error("provisioner: ensure atespace", "atespace", name, "err", err)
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

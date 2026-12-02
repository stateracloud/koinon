// SPDX-License-Identifier: Apache-2.0

// Package tokenreview checks a projected ServiceAccount token with the Kubernetes TokenReview API, for one
// audience. It is the one verifier of Koinon: the Substrate provisioner uses it for the reconciler's token and
// koinon-api uses it for the token of each koinon-gateway pod (ADR 0132, amendment of 2026-12-02).
//
// A token that the kubelet projected into a pod is bound to that pod: the API server puts the pod's name and UID in
// the TokenReview answer (the user "extra" fields below). A ServiceAccount token without that binding (a legacy
// token, or one from the TokenRequest API for the account alone) has none, and [Identity.PodUID] is empty.
package tokenreview

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// ExtraPodUID and ExtraPodName are the keys of the TokenReview user extra fields that name the pod a token is
	// bound to (the claims kubernetes.io/pod/uid and kubernetes.io/pod/name of the token).
	ExtraPodUID  = "authentication.kubernetes.io/pod-uid"
	ExtraPodName = "authentication.kubernetes.io/pod-name"

	reviewTimeout = 10 * time.Second
)

// ErrUnavailable marks a review that did not reach a verdict: the TokenReview call failed (a timeout, a network
// error, a kube-apiserver error). The token may be fine. A caller that serves a request must answer "unavailable",
// not "unauthorized".
var ErrUnavailable = errors.New("token review unavailable")

// Identity is who a reviewed token belongs to.
type Identity struct {
	// Username is "system:serviceaccount:<namespace>:<name>".
	Username string
	// PodUID and PodName are the pod the token is bound to; both are empty for a token that has no pod binding.
	PodUID  string
	PodName string
}

// Reviewer authenticates a ServiceAccount token with the TokenReview API, for one audience. Its ServiceAccount
// needs the right to create a TokenReview (a ClusterRole in the chart).
type Reviewer struct {
	Kube     kubernetes.Interface
	Audience string
}

// Review returns the identity of token, or an error when the API server does not accept it for the audience.
func (t Reviewer) Review(ctx context.Context, token string) (Identity, error) {
	ctx, cancel := context.WithTimeout(ctx, reviewTimeout)
	defer cancel()
	got, err := t.Kube.AuthenticationV1().TokenReviews().Create(ctx, &authnv1.TokenReview{
		Spec: authnv1.TokenReviewSpec{Token: token, Audiences: []string{t.Audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return Identity{}, fmt.Errorf("token review: %w: %w", ErrUnavailable, err)
	}
	if !got.Status.Authenticated {
		return Identity{}, errors.New("token review: not authenticated")
	}
	// A reviewer that ignores Spec.Audiences returns none: then the token is not for this audience.
	if !slices.Contains(got.Status.Audiences, t.Audience) {
		return Identity{}, errors.New("token review: the token is not for this audience")
	}
	id := Identity{Username: got.Status.User.Username}
	if v := got.Status.User.Extra[ExtraPodUID]; len(v) == 1 {
		id.PodUID = v[0]
	}
	if v := got.Status.User.Extra[ExtraPodName]; len(v) == 1 {
		id.PodName = v[0]
	}
	return id, nil
}

// Authenticate returns the username of token's owner. The provisioner's Authenticator interface.
func (t Reviewer) Authenticate(ctx context.Context, token string) (string, error) {
	id, err := t.Review(ctx, token)
	return id.Username, err
}

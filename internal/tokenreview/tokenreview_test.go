// SPDX-License-Identifier: Apache-2.0

package tokenreview_test

import (
	"context"
	"testing"

	authnv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/stateracloud/koinon/internal/tokenreview"
)

const user = "system:serviceaccount:koinon:koinon-reconciler"

func reviewing(status authnv1.TokenReviewStatus) *fake.Clientset {
	k := fake.NewSimpleClientset()
	k.PrependReactor("create", "tokenreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authnv1.TokenReview{Status: status}, nil
	})
	return k
}

func TestReview(t *testing.T) {
	ctx := context.Background()
	const aud = "koinon-api"
	ok := authnv1.TokenReviewStatus{Authenticated: true, Audiences: []string{aud}, User: authnv1.UserInfo{
		Username: user,
		Extra: map[string]authnv1.ExtraValue{
			tokenreview.ExtraPodUID: {"uid-1"}, tokenreview.ExtraPodName: {"pod-1"},
		},
	}}
	id, err := tokenreview.Reviewer{Kube: reviewing(ok), Audience: aud}.Review(ctx, "koinon_test_not-a-real-token")
	if err != nil || id != (tokenreview.Identity{Username: user, PodUID: "uid-1", PodName: "pod-1"}) {
		t.Fatalf("a pod-bound token: %+v, %v", id, err)
	}

	unbound := ok
	unbound.User = authnv1.UserInfo{Username: user}
	id, err = tokenreview.Reviewer{Kube: reviewing(unbound), Audience: aud}.Review(ctx, "t")
	if err != nil || id.PodUID != "" || id.Username != user {
		t.Fatalf("a token without a pod binding: %+v, %v", id, err)
	}

	name, err := tokenreview.Reviewer{Kube: reviewing(ok), Audience: aud}.Authenticate(ctx, "t")
	if err != nil || name != user {
		t.Fatalf("Authenticate: %q, %v", name, err)
	}

	for label, st := range map[string]authnv1.TokenReviewStatus{
		"not authenticated":  {Authenticated: false},
		"another audience":   {Authenticated: true, Audiences: []string{"api.ate-system.svc"}, User: authnv1.UserInfo{Username: user}},
		"a reviewer without": {Authenticated: true, User: authnv1.UserInfo{Username: user}},
	} {
		if _, err := (tokenreview.Reviewer{Kube: reviewing(st), Audience: aud}).Review(ctx, "t"); err == nil {
			t.Errorf("%s: want an error", label)
		}
	}
}

// SPDX-License-Identifier: Apache-2.0

package substrateauthz_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"

	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/execution/substrate/fakeate"
	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
	"github.com/stateracloud/koinon/internal/substrateauthz"
)

// order records the delete calls of the clean-up in the order Substrate got them.
type order struct {
	ateapiv1.ControlClient
	mu    sync.Mutex
	calls []string
}

// cleanerFunc is a [substrateauthz.LegacyCleaner] from a function.
type cleanerFunc func(context.Context, string) (substrateauthz.CleanupStep, error)

func (f cleanerFunc) CleanLegacyAtespace(ctx context.Context, name string) (substrateauthz.CleanupStep, error) {
	return f(ctx, name)
}

func (o *order) note(s string) { o.mu.Lock(); defer o.mu.Unlock(); o.calls = append(o.calls, s) }

func (o *order) seen() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.calls...)
}

func (o *order) DeleteActor(ctx context.Context, in *ateapiv1.DeleteActorRequest, opts ...grpc.CallOption) (*ateapiv1.Actor, error) {
	o.note("actor")
	return o.ControlClient.DeleteActor(ctx, in, opts...)
}

func (o *order) DeleteTag(ctx context.Context, in *ateapiv1.DeleteTagRequest, opts ...grpc.CallOption) (*ateapiv1.Tag, error) {
	o.note("tag")
	return o.ControlClient.DeleteTag(ctx, in, opts...)
}

func (o *order) DeleteActorTemplate(ctx context.Context, in *ateapiv1.DeleteActorTemplateRequest, opts ...grpc.CallOption) (*ateapiv1.ActorTemplate, error) {
	o.note("template")
	return o.ControlClient.DeleteActorTemplate(ctx, in, opts...)
}

func (o *order) DeleteAtespace(ctx context.Context, in *ateapiv1.DeleteAtespaceRequest, opts ...grpc.CallOption) (*ateapiv1.Atespace, error) {
	o.note("atespace")
	return o.ControlClient.DeleteAtespace(ctx, in, opts...)
}

// Issue #1563: the provisioner removes an atespace of the old form (kw-<16 hex>) only when its access policy proves
// that this install owns it, in the order actors, tags, templates, atespace.
var _ = Describe("the clean-up of a legacy atespace (issue #1563)", func() {
	const (
		legacy = "kw-0123456789abcdef"
		other  = "system:serviceaccount:koinon-other:koinon-reconciler"
	)
	var (
		cl      *fakeate.Cluster
		ctlBoot ateapiv1.ControlClient
		rec     *order
		prov    *substrateauthz.Provisioner
	)

	policy := func(ctx context.Context, name string, bindings ...*ateapiv1.Binding) {
		GinkgoHelper()
		if len(bindings) == 0 {
			bindings = []*ateapiv1.Binding{
				{Role: "editor", Members: []string{member(reconciler)}},
				{Role: "viewer", Members: []string{member(agentd)}},
			}
		}
		_, err := ctlBoot.CreateAtespaceAccessPolicy(ctx, &ateapiv1.CreateAtespaceAccessPolicyRequest{
			Atespace:     &ateapiv1.ObjectRef{Name: name},
			AccessPolicy: &ateapiv1.AccessPolicy{Metadata: &ateapiv1.ResourceMetadata{Name: "default"}, Bindings: bindings},
		})
		Expect(err).NotTo(HaveOccurred())
	}
	// fill makes the atespace with the policy an old provisioner wrote, a template, two actors and two tags.
	fill := func(ctx context.Context, name string, bindings ...*ateapiv1.Binding) {
		GinkgoHelper()
		_, err := ctlBoot.CreateAtespace(ctx, &ateapiv1.CreateAtespaceRequest{Atespace: &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: name}}})
		Expect(err).NotTo(HaveOccurred())
		policy(ctx, name, bindings...)
		_, err = ctlBoot.CreateActorTemplate(ctx, &ateapiv1.CreateActorTemplateRequest{ActorTemplate: &ateapiv1.ActorTemplate{
			Metadata:  &ateapiv1.ResourceMetadata{Atespace: name, Name: "tpl"},
			Resources: &ateapiv1.ResourceRequirements{},
		}})
		Expect(err).NotTo(HaveOccurred())
		for _, a := range []string{"ka-one", "ka-two"} {
			_, err = ctlBoot.CreateActor(ctx, &ateapiv1.CreateActorRequest{Actor: &ateapiv1.Actor{
				Metadata:      &ateapiv1.ResourceMetadata{Atespace: name, Name: a},
				ActorTemplate: &ateapiv1.ObjectRef{Atespace: name, Name: "tpl"},
			}})
			Expect(err).NotTo(HaveOccurred())
		}
		cl.SeedTag(name, "snap-one", ateapiv1.TagScope_TAG_SCOPE_ATESPACE)
		cl.SeedTag(name, "snap-two", ateapiv1.TagScope_TAG_SCOPE_ATESPACE)
	}
	// finish calls the clean-up until it says done, at most n times.
	finish := func(ctx context.Context, name string, n int) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			step, err := prov.CleanLegacyAtespace(ctx, name)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(step).To(Equal(substrateauthz.StepDone))
		}).WithContext(ctx).WithPolling(10 * time.Millisecond).Should(Succeed())
	}

	BeforeEach(func(ctx SpecContext) {
		cl = fakeate.New()
		cl.EnforceAuthz(bootstrap)
		_, router, err := cl.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = router.Close(); cl.Stop() })
		as := func(who string) ateapiv1.ControlClient {
			c, err := cl.ControlAs(who)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = c.Close() })
			return ateapiv1.NewControlClient(c)
		}
		ctlBoot = as(bootstrap)
		_, err = substrateauthz.EnsureGlobalMember(ctx, ctlBoot, substrateauthz.RoleOwner, member(provisioner))
		Expect(err).NotTo(HaveOccurred())
		rec = &order{ControlClient: as(provisioner)}
		prov = &substrateauthz.Provisioner{
			Control: rec,
			Editors: []string{member(reconciler)}, Viewers: []string{member(agentd)},
			Owner: owner,
		}
	})

	It("deletes the actors, then the tags, then the templates, then the atespace, and never an object out of order", func(ctx SpecContext) {
		fill(ctx, legacy)
		finish(ctx, legacy, 10)
		Expect(cl.HasAtespace(legacy)).To(BeFalse())
		got := rec.seen()
		Expect(got).To(Equal([]string{"actor", "actor", "tag", "tag", "template", "atespace"}))
		Expect(cl.Policy(legacy)).To(BeNil(), "the access policy goes with the atespace")
	})

	It("does one bounded step per call: the stage that still has an object", func(ctx SpecContext) {
		fill(ctx, legacy)
		step, err := prov.CleanLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(step).To(Equal(substrateauthz.StepActors), "the actors are gone only when the next listing is empty")
		Expect(cl.Actors(legacy)).To(BeEmpty())
		Expect(cl.Tags(legacy)).To(HaveLen(2), "no tag was touched in the call that deleted the actors")
	})

	It("deletes many tags in bounded batches, one page of 50 per call, across calls", func(ctx SpecContext) {
		const batch = 50 // cleanupBatch
		fill(ctx, legacy)
		for i := range 2*batch + 20 {
			cl.SeedTag(legacy, fmt.Sprintf("snap-%03d", i), ateapiv1.TagScope_TAG_SCOPE_ATESPACE)
		}
		step, err := prov.CleanLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(step).To(Equal(substrateauthz.StepActors))
		tagDeletes := func(calls []string) int {
			return len(slices.DeleteFunc(slices.Clone(calls), func(s string) bool { return s != "tag" }))
		}
		left := len(cl.Tags(legacy))
		Expect(left).To(Equal(2*batch + 22))
		for left > 0 {
			before := len(rec.seen())
			step, err = prov.CleanLegacyAtespace(ctx, legacy)
			Expect(err).NotTo(HaveOccurred())
			Expect(step).To(Equal(substrateauthz.StepTags))
			n := tagDeletes(rec.seen()[before:])
			Expect(n).To(Equal(min(left, batch)), "one call deletes one page of tags at most")
			left -= n
			Expect(cl.Tags(legacy)).To(HaveLen(left))
		}
		Expect(cl.Calls("ListTags")).To(Equal(3), "three calls, each with one page of tags")
		finish(ctx, legacy, 10)
		Expect(cl.HasAtespace(legacy)).To(BeFalse())
	})

	It("deletes no tag while an actor is left, one that is still going away too", func(ctx SpecContext) {
		cl.AsyncDelete, cl.Latency = true, 400*time.Millisecond
		fill(ctx, legacy)
		step, err := prov.CleanLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(step).To(Equal(substrateauthz.StepActors))
		Expect(cl.Actors(legacy)).To(HaveLen(2), "both actors are in state deleting")
		for range 3 {
			step, err = prov.CleanLegacyAtespace(ctx, legacy)
			Expect(err).NotTo(HaveOccurred())
			Expect(step).To(Equal(substrateauthz.StepActors))
			Expect(cl.Tags(legacy)).To(HaveLen(2), "a tag stays while the actors that may borrow it exist")
		}
		Expect(rec.seen()).To(Equal([]string{"actor", "actor"}), "the actors in state deleting are not deleted again")
		finish(ctx, legacy, 20)
		Expect(cl.HasAtespace(legacy)).To(BeFalse())
	})

	It("goes back to the actors when one is made in the middle (an old reconciler), and deletes no tag", func(ctx SpecContext) {
		fill(ctx, legacy)
		step, err := prov.CleanLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(step).To(Equal(substrateauthz.StepActors))
		step, err = prov.CleanLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(step).To(Equal(substrateauthz.StepTags))
		Expect(cl.Tags(legacy)).To(BeEmpty())

		By("a late actor of an old reconciler, and a tag it made")
		cl.SeedTag(legacy, "snap-late", ateapiv1.TagScope_TAG_SCOPE_ATESPACE)
		_, err = ctlBoot.CreateActor(ctx, &ateapiv1.CreateActorRequest{Actor: &ateapiv1.Actor{
			Metadata:      &ateapiv1.ResourceMetadata{Atespace: legacy, Name: "ka-late"},
			ActorTemplate: &ateapiv1.ObjectRef{Atespace: legacy, Name: "tpl"},
		}})
		Expect(err).NotTo(HaveOccurred())
		before := len(rec.seen())
		step, err = prov.CleanLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(step).To(Equal(substrateauthz.StepActors))
		Expect(rec.seen()[before:]).To(Equal([]string{"actor"}), "the actor goes first; the new tag stays")
		Expect(cl.Tags(legacy)).To(Equal([]string{"snap-late"}))
		finish(ctx, legacy, 10)
	})

	It("answers absent, not done, for an atespace that is not there, and for a second call", func(ctx SpecContext) {
		step, err := prov.CleanLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(step).To(Equal(substrateauthz.StepAbsent), "nothing was deleted")
		Expect(step.Gone()).To(BeTrue())
		Expect(cl.Calls("DeleteAtespace")).To(BeZero())

		By("the call that deletes it answers done, the call after it absent")
		fill(ctx, legacy)
		finish(ctx, legacy, 10)
		step, err = prov.CleanLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(step).To(Equal(substrateauthz.StepAbsent))
	})

	It("leaves an atespace alone whose policy names a ServiceAccount of another install (foreign)", func(ctx SpecContext) {
		fill(ctx, legacy,
			&ateapiv1.Binding{Role: "editor", Members: []string{member(reconciler), member(other)}},
			&ateapiv1.Binding{Role: "viewer", Members: []string{member(agentd)}})
		_, err := prov.CleanLegacyAtespace(ctx, legacy)
		Expect(err).To(MatchError(execution.ErrForeign))
		Expect(rec.seen()).To(BeEmpty(), "nothing was deleted")
		Expect(cl.Actors(legacy)).To(HaveLen(2))
		Expect(cl.Tags(legacy)).To(HaveLen(2))
	})

	It("leaves an atespace alone whose policy is only another install's (foreign)", func(ctx SpecContext) {
		fill(ctx, legacy,
			&ateapiv1.Binding{Role: "editor", Members: []string{member(other)}},
			&ateapiv1.Binding{Role: "viewer", Members: []string{member("system:serviceaccount:koinon-other:koinon-agentd")}})
		_, err := prov.CleanLegacyAtespace(ctx, legacy)
		Expect(err).To(MatchError(execution.ErrForeign))
		Expect(rec.seen()).To(BeEmpty())
	})

	It("leaves an atespace alone whose policy does not prove ownership (unproven): a person, a missing member, no policy", func(ctx SpecContext) {
		fill(ctx, legacy,
			&ateapiv1.Binding{Role: "editor", Members: []string{member(reconciler), member("alice")}},
			&ateapiv1.Binding{Role: "viewer", Members: []string{member(agentd)}})
		_, err := prov.CleanLegacyAtespace(ctx, legacy)
		Expect(err).To(MatchError(execution.ErrUnproven))
		Expect(err).NotTo(MatchError(execution.ErrForeign))

		const second = "kw-fedcba9876543210"
		fill(ctx, second, &ateapiv1.Binding{Role: "editor", Members: []string{member(reconciler)}})
		_, err = prov.CleanLegacyAtespace(ctx, second)
		Expect(err).To(MatchError(execution.ErrUnproven), "agentd is missing: this is not the policy the provisioner writes")

		const third = "kw-aaaaaaaaaaaaaaaa"
		_, err = ctlBoot.CreateAtespace(ctx, &ateapiv1.CreateAtespaceRequest{Atespace: &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: third}}})
		Expect(err).NotTo(HaveOccurred())
		_, err = prov.CleanLegacyAtespace(ctx, third)
		Expect(err).To(MatchError(execution.ErrUnproven), "an atespace with no policy has nothing that proves an owner")

		Expect(rec.seen()).To(BeEmpty())
		Expect(cl.HasAtespace(third)).To(BeTrue())
	})

	It("leaves an atespace alone whose policy names a person, also when the provisioner was given that person (unproven)", func(ctx SpecContext) {
		person := member("alice")
		prov.Editors = append(prov.Editors, person)
		fill(ctx, legacy,
			&ateapiv1.Binding{Role: "editor", Members: []string{member(reconciler), person}},
			&ateapiv1.Binding{Role: "viewer", Members: []string{member(agentd)}})
		_, err := prov.CleanLegacyAtespace(ctx, legacy)
		Expect(err).To(MatchError(execution.ErrUnproven), "the members equal the configured ones, but a person proves no install")
		Expect(err).To(MatchError(ContainSubstring(person)))
		Expect(rec.seen()).To(BeEmpty(), "nothing was deleted")
		Expect(cl.HasAtespace(legacy)).To(BeTrue())
	})

	It("leaves a tag alone that is not scoped to the atespace: another atespace may borrow it", func(ctx SpecContext) {
		fill(ctx, legacy)
		cl.SeedTag(legacy, "snap-wide", ateapiv1.TagScope_TAG_SCOPE_PUBLISHED)
		Expect(rec.seen()).To(BeEmpty())
		var err error
		Eventually(func() error {
			_, err = prov.CleanLegacyAtespace(ctx, legacy)
			return err
		}).WithContext(ctx).Should(MatchError(execution.ErrUnproven))
		Expect(cl.Tags(legacy)).To(HaveLen(3), "no tag was deleted: the check is before the first tag delete")
		Expect(cl.Actors(legacy)).To(BeEmpty())
	})

	It("takes only a name of the old form, with no call to Substrate", func(ctx SpecContext) {
		for _, n := range []string{org, "kw-89abcdef-0123456789abcdef", "ate-system", "kw-0123", "KW-0123456789ABCDEF"} {
			_, err := prov.CleanLegacyAtespace(ctx, n)
			Expect(err).To(MatchError(substrateauthz.ErrName), n)
		}
		Expect(cl.Calls("GetAtespace")).To(BeZero())
	})

	Describe("over HTTP", func() {
		var (
			srv   *httptest.Server
			token string
		)
		BeforeEach(func() {
			srv = httptest.NewServer((&substrateauthz.Server{
				Ensurer: prov, Cleaner: prov,
				Auth: authFunc(func(_ context.Context, t string) (string, error) {
					if t == "t-rec" {
						return reconciler, nil
					}
					if t == "t-agentd" {
						return agentd, nil
					}
					return "", http.ErrNoCookie
				}), Callers: []string{reconciler},
			}).Handler())
			DeferCleanup(srv.Close)
			token = filepath.Join(GinkgoT().TempDir(), "token")
		})
		client := func(tok string) *substrateauthz.Client {
			Expect(os.WriteFile(token, []byte(tok+"\n"), 0o600)).To(Succeed())
			return &substrateauthz.Client{URL: srv.URL, TokenFile: token}
		}

		It("answers the stage, and done when the atespace is gone", func(ctx SpecContext) {
			fill(ctx, legacy)
			c := client("t-rec")
			Eventually(func(g Gomega) {
				step, err := c.CleanLegacyAtespace(ctx, legacy)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(step).To(Equal(substrateauthz.StepDone))
			}).WithContext(ctx).WithPolling(10 * time.Millisecond).Should(Succeed())
		})
		It("answers 409 for a foreign policy and 422 for an unproven one, and the client names them", func(ctx SpecContext) {
			fill(ctx, legacy, &ateapiv1.Binding{Role: "editor", Members: []string{member(other)}})
			_, err := client("t-rec").CleanLegacyAtespace(ctx, legacy)
			Expect(err).To(MatchError(execution.ErrForeign))
			const second = "kw-fedcba9876543210"
			fill(ctx, second, &ateapiv1.Binding{Role: "editor", Members: []string{member(reconciler)}})
			_, err = client("t-rec").CleanLegacyAtespace(ctx, second)
			Expect(err).To(MatchError(execution.ErrUnproven))
			Expect(rec.seen()).To(BeEmpty())
		})
		It("answers 409 with the borrowed refusal for a borrowed tag, and the client names it borrowed, not foreign", func(ctx SpecContext) {
			// The step lists the actors before the tags, so an actor that borrows a tag shows only in a race: the
			// cleaner here gives the error of DeleteTags for it.
			borrowed := httptest.NewServer((&substrateauthz.Server{
				Ensurer: prov,
				Cleaner: cleanerFunc(func(context.Context, string) (substrateauthz.CleanupStep, error) {
					return "", fmt.Errorf("%w: tag t1 of atespace %s is borrowed by ka-late", execution.ErrBorrowed, legacy)
				}),
				Auth:    authFunc(func(context.Context, string) (string, error) { return reconciler, nil }),
				Callers: []string{reconciler},
			}).Handler())
			DeferCleanup(borrowed.Close)

			req, err := http.NewRequestWithContext(ctx, http.MethodPost, borrowed.URL+substrateauthz.LegacyAtespacesPath,
				strings.NewReader(`{"name":"`+legacy+`"}`))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer t-rec")
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			_ = resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusConflict))
			Expect(resp.Header.Get(substrateauthz.RefusalHeader)).To(Equal(substrateauthz.RefusalBorrowed))

			c := client("t-rec")
			c.URL = borrowed.URL
			_, err = c.CleanLegacyAtespace(ctx, legacy)
			Expect(err).To(MatchError(execution.ErrBorrowed))
			Expect(err).NotTo(MatchError(execution.ErrForeign), "a borrowed tag is a short state, not another install")
			Expect(err).To(MatchError(ContainSubstring("ka-late")))
		})
		It("refuses another component and a bad name", func(ctx SpecContext) {
			fill(ctx, legacy)
			_, err := client("t-agentd").CleanLegacyAtespace(ctx, legacy)
			Expect(err).To(MatchError(ContainSubstring("403")))
			_, err = client("t-rec").CleanLegacyAtespace(ctx, "kw-0123456789abcdef-x")
			Expect(err).To(MatchError(ContainSubstring("400")))
			Expect(rec.seen()).To(BeEmpty())
		})
	})
})

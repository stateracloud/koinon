// SPDX-License-Identifier: Apache-2.0

package substrateauthz_test

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/execution/substrate"
	"github.com/stateracloud/koinon/internal/execution/substrate/fakeate"
	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
	"github.com/stateracloud/koinon/internal/substrateauthz"
)

// Issue #1548: an org atespace of the form from before the change ("kw-" and 16 hex) is cleaned up only when its
// access policy proves that this install owns it, and only in the order Substrate needs (lab proof, 2026-11-29).
var _ = Describe("the clean-up of a legacy atespace", func() {
	const (
		legacy      = "kw-0123456789abcdef"
		bReconciler = "system:serviceaccount:koinon-restore:koinon-reconciler"
		bAgentd     = "system:serviceaccount:koinon-restore:koinon-agentd"
	)
	var (
		cl              *fakeate.Cluster
		ctlBoot, ctlRec ateapiv1.ControlClient
		prov            *substrateauthz.Provisioner
	)

	// makeAtespace makes the legacy atespace as the old provisioner did, with a policy for the given principals.
	makeAtespace := func(ctx context.Context, editor, viewer string) {
		GinkgoHelper()
		_, err := ctlBoot.CreateAtespace(ctx, &ateapiv1.CreateAtespaceRequest{Atespace: &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: legacy}}})
		Expect(err).NotTo(HaveOccurred())
		if editor == "" {
			return
		}
		_, err = ctlBoot.CreateAtespaceAccessPolicy(ctx, &ateapiv1.CreateAtespaceAccessPolicyRequest{
			Atespace: &ateapiv1.ObjectRef{Name: legacy},
			AccessPolicy: &ateapiv1.AccessPolicy{
				Metadata: &ateapiv1.ResourceMetadata{Name: substrateauthz.PolicyName},
				Bindings: []*ateapiv1.Binding{{Role: "editor", Members: []string{editor}}, {Role: "viewer", Members: []string{viewer}}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
	}

	// fill gives the atespace what an old install left: a template, an actor a1 that was suspended and tagged (tag
	// g1), and an actor a2 made from g1, which borrows the tag's snapshot as its home.
	fill := func(ctx context.Context, ctl ateapiv1.ControlClient) {
		GinkgoHelper()
		_, err := ctl.CreateActorTemplate(ctx, &ateapiv1.CreateActorTemplateRequest{ActorTemplate: &ateapiv1.ActorTemplate{
			Metadata:  &ateapiv1.ResourceMetadata{Atespace: legacy, Name: "t1"},
			Resources: &ateapiv1.ResourceRequirements{},
		}})
		Expect(err).NotTo(HaveOccurred())
		actor := func(name, tag string) {
			req := &ateapiv1.CreateActorRequest{Actor: &ateapiv1.Actor{
				Metadata:      &ateapiv1.ResourceMetadata{Atespace: legacy, Name: name},
				ActorTemplate: &ateapiv1.ObjectRef{Atespace: legacy, Name: "t1"},
			}}
			if tag != "" {
				req.Actor.SourceTag = &ateapiv1.ObjectRef{Atespace: legacy, Name: tag}
			}
			_, err := ctl.CreateActor(ctx, req)
			Expect(err).NotTo(HaveOccurred())
		}
		actor("a1", "")
		_, err = ctl.ResumeActor(ctx, &ateapiv1.ResumeActorRequest{Actor: &ateapiv1.ObjectRef{Atespace: legacy, Name: "a1"}})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() ateapiv1.ActorState { return cl.State(legacy, "a1") }).Should(Equal(ateapiv1.ActorState_ACTOR_STATE_RUNNING))
		_, err = ctl.SuspendActor(ctx, &ateapiv1.SuspendActorRequest{Actor: &ateapiv1.ObjectRef{Atespace: legacy, Name: "a1"}})
		Expect(err).NotTo(HaveOccurred())
		_, err = ctl.CreateTag(ctx, &ateapiv1.CreateTagRequest{Tag: &ateapiv1.Tag{
			Metadata:    &ateapiv1.ResourceMetadata{Atespace: legacy, Name: "g1"},
			Scope:       ateapiv1.TagScope_TAG_SCOPE_ATESPACE,
			SourceActor: &ateapiv1.ObjectRef{Atespace: legacy, Name: "a1"},
		}})
		Expect(err).NotTo(HaveOccurred())
		actor("a2", "g1")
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
		ctlBoot, ctlRec = as(bootstrap), as(reconciler)
		_, err = substrateauthz.EnsureGlobalMember(ctx, ctlBoot, substrateauthz.RoleOwner, member(provisioner))
		Expect(err).NotTo(HaveOccurred())
		prov = &substrateauthz.Provisioner{
			Control: as(provisioner),
			Editors: []string{member(reconciler)}, Viewers: []string{member(agentd)},
		}
	})

	It("deletes an atespace of this install in order: actors, then tags, then templates, then the atespace", func(ctx SpecContext) {
		makeAtespace(ctx, member(reconciler), member(agentd))
		fill(ctx, ctlRec)

		By("the first call deletes the actors and leaves the tag that a2 borrows")
		outcome, reason, err := prov.CleanupLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(execution.LegacyInProgress))
		Expect(reason).To(ContainSubstring("actors"))
		Expect(cl.Tags(legacy)).To(Equal([]string{"g1"}), "no tag goes while an actor exists")
		Expect(cl.Templates(legacy)).To(ConsistOf("t1"))

		By("the next call deletes the tag, the template and the atespace")
		outcome, _, err = prov.CleanupLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(execution.LegacyCleaned))
		Expect(cl.HasAtespace(legacy)).To(BeFalse())
		Expect(cl.BorrowedTagDeletes()).To(BeZero(), "the tag was never deleted while a2 borrowed it")
		d := cl.Deletes()
		Expect(d).To(HaveLen(5))
		Expect(d[:2]).To(ConsistOf("actor/a1", "actor/a2"))
		Expect(d[2:]).To(Equal([]string{"tag/g1", "template/t1", "atespace/" + legacy}))

		By("a call after that finds nothing to do")
		outcome, _, err = prov.CleanupLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(execution.LegacyGone))
	})

	It("waits while an actor is still being deleted, and does not touch the tag meanwhile", func(ctx SpecContext) {
		makeAtespace(ctx, member(reconciler), member(agentd))
		fill(ctx, ctlRec)
		cl.AsyncDelete = true
		cl.Latency = 200 * time.Millisecond
		outcome, _, err := prov.CleanupLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(execution.LegacyInProgress))
		outcome, _, err = prov.CleanupLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(execution.LegacyInProgress), "the actors are DELETING: still no tag delete")
		Expect(cl.Tags(legacy)).To(Equal([]string{"g1"}))
		Eventually(func() execution.LegacyCleanup {
			o, _, err := prov.CleanupLegacyAtespace(ctx, legacy)
			Expect(err).NotTo(HaveOccurred())
			return o
		}).Should(Equal(execution.LegacyCleaned))
		Expect(cl.BorrowedTagDeletes()).To(BeZero())
	})

	It("refuses an atespace whose policy names another install, and deletes nothing", func(ctx SpecContext) {
		makeAtespace(ctx, member(bReconciler), member(bAgentd))
		fill(ctx, controlAs(cl, bReconciler))
		_, _, err := prov.CleanupLegacyAtespace(ctx, legacy)
		Expect(err).To(MatchError(execution.ErrForeign))
		Expect(err).To(MatchError(ContainSubstring(bReconciler)))
		Expect(cl.Deletes()).To(BeEmpty())
		Expect(cl.HasAtespace(legacy)).To(BeTrue())
		Expect(cl.Calls("DeleteActor")).To(BeZero())
	})

	It("refuses a policy that names this install next to another install", func(ctx SpecContext) {
		makeAtespace(ctx, member(reconciler), member(bAgentd))
		_, _, err := prov.CleanupLegacyAtespace(ctx, legacy)
		Expect(err).To(MatchError(execution.ErrForeign))
		Expect(cl.HasAtespace(legacy)).To(BeTrue())
	})

	It("does nothing, and says why, when no policy proves the owner", func(ctx SpecContext) {
		By("no policy")
		makeAtespace(ctx, "", "")
		outcome, reason, err := prov.CleanupLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(execution.LegacyNotProven))
		Expect(reason).To(ContainSubstring("no access policy"))

		By("a policy that names only a person")
		_, err = ctlBoot.CreateAtespaceAccessPolicy(ctx, &ateapiv1.CreateAtespaceAccessPolicyRequest{
			Atespace: &ateapiv1.ObjectRef{Name: legacy},
			AccessPolicy: &ateapiv1.AccessPolicy{
				Metadata: &ateapiv1.ResourceMetadata{Name: substrateauthz.PolicyName},
				Bindings: []*ateapiv1.Binding{{Role: "editor", Members: []string{member("alice")}}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		outcome, reason, err = prov.CleanupLegacyAtespace(ctx, legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(execution.LegacyNotProven))
		Expect(reason).To(ContainSubstring("no principal of this install"))
		Expect(cl.Deletes()).To(BeEmpty())
		Expect(cl.HasAtespace(legacy)).To(BeTrue())
	})

	It("takes no name but the legacy form", func(ctx SpecContext) {
		Expect(prov.EnsureAtespace(ctx, org)).To(Succeed())
		for _, bad := range []string{org, "", "kw-0123456789ABCDEF", "kw-0123456789abcde", "kw-0123456789abcdef0", "ate-system"} {
			_, _, err := prov.CleanupLegacyAtespace(ctx, bad)
			Expect(err).To(MatchError(substrateauthz.ErrName), bad)
		}
		Expect(cl.HasAtespace(org)).To(BeTrue())
		Expect(cl.Deletes()).To(BeEmpty())
	})

	Describe("through the HTTP interface and the driver", func() {
		var d *substrate.Driver
		BeforeEach(func() {
			srv := httptest.NewServer((&substrateauthz.Server{
				Ensurer: prov, Auth: authFunc(func(context.Context, string) (string, error) { return reconciler, nil }), Callers: []string{reconciler},
			}).Handler())
			DeferCleanup(srv.Close)
			tok := filepath.Join(GinkgoT().TempDir(), "token")
			Expect(os.WriteFile(tok, []byte("t\n"), 0o600)).To(Succeed())
			conn, err := cl.ControlAs(reconciler)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = conn.Close() })
			d = substrate.New(conn, conn, substrate.Config{
				Owner:       "0123abcd0123abcd",
				Provisioner: &substrateauthz.Client{URL: srv.URL, TokenFile: tok},
			})
		})

		It("cleans up an atespace of this install, past the driver's owner guard", func(ctx SpecContext) {
			makeAtespace(ctx, member(reconciler), member(agentd))
			fill(ctx, ctlRec)
			_, err := d.GetSandbox(ctx, legacy, "a1")
			Expect(err).To(MatchError(execution.ErrForeign), "every other call still refuses the legacy name")
			Eventually(func() execution.LegacyCleanup {
				o, _, err := d.CleanupLegacyWorkspace(ctx, legacy)
				Expect(err).NotTo(HaveOccurred())
				return o
			}).Should(Equal(execution.LegacyCleaned))
			Expect(cl.BorrowedTagDeletes()).To(BeZero())
		})

		It("answers foreign for another install's atespace", func(ctx SpecContext) {
			makeAtespace(ctx, member(bReconciler), member(bAgentd))
			_, _, err := d.CleanupLegacyWorkspace(ctx, legacy)
			Expect(err).To(MatchError(execution.ErrForeign))
			Expect(cl.HasAtespace(legacy)).To(BeTrue())
		})

		It("refuses a name that is not of the legacy form before any call", func(ctx SpecContext) {
			before := cl.Calls("GetAtespace")
			for _, bad := range []string{org, "kw-fedcba98-0123456789abcdef", "other"} {
				_, _, err := d.CleanupLegacyWorkspace(ctx, bad)
				Expect(err).To(MatchError(execution.ErrInvalid), bad)
			}
			Expect(cl.Calls("GetAtespace")).To(Equal(before))
			Expect(strings.Join(cl.Deletes(), ",")).To(BeEmpty())
		})
	})
})

// controlAs is a control client of the fake as a principal.
func controlAs(cl *fakeate.Cluster, who string) ateapiv1.ControlClient {
	GinkgoHelper()
	c, err := cl.ControlAs(who)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = c.Close() })
	return ateapiv1.NewControlClient(c)
}

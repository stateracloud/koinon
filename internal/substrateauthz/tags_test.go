// SPDX-License-Identifier: Apache-2.0

package substrateauthz_test

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/execution/substrate/fakeate"
	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
	"github.com/stateracloud/koinon/internal/substrateauthz"
)

// Issue #1560: one code path deletes Substrate tags, and it never deletes a tag while an actor made from it has not
// been suspended once after it was made (Substrate itself only warns, and the actor loses its home).
var _ = Describe("the delete of a tag (issue #1560)", func() {
	const space = "kw-0123456789abcdef"
	var (
		cl   *fakeate.Cluster
		ctl  ateapiv1.ControlClient
		rec  *order
		prov *substrateauthz.Provisioner
	)

	suspendOnce := func(ctx context.Context, name string) {
		GinkgoHelper()
		ref := &ateapiv1.ObjectRef{Atespace: space, Name: name}
		_, err := ctl.ResumeActor(ctx, &ateapiv1.ResumeActorRequest{Actor: ref})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() ateapiv1.ActorState { return cl.State(space, name) }).WithContext(ctx).
			WithPolling(5 * time.Millisecond).Should(Equal(ateapiv1.ActorState_ACTOR_STATE_RUNNING))
		_, err = ctl.SuspendActor(ctx, &ateapiv1.SuspendActorRequest{Actor: ref})
		Expect(err).NotTo(HaveOccurred())
	}
	createActor := func(ctx context.Context, name, tag string) {
		GinkgoHelper()
		a := &ateapiv1.Actor{
			Metadata:      &ateapiv1.ResourceMetadata{Atespace: space, Name: name},
			ActorTemplate: &ateapiv1.ObjectRef{Atespace: space, Name: "tpl"},
		}
		if tag != "" {
			a.SourceTag = &ateapiv1.ObjectRef{Atespace: space, Name: tag}
		}
		_, err := ctl.CreateActor(ctx, &ateapiv1.CreateActorRequest{Actor: a})
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeEach(func(ctx SpecContext) {
		cl = fakeate.New()
		cl.EnforceAuthz(bootstrap)
		_, router, err := cl.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = router.Close(); cl.Stop() })
		c, err := cl.ControlAs(bootstrap)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = c.Close() })
		ctl = ateapiv1.NewControlClient(c)
		_, err = substrateauthz.EnsureGlobalMember(ctx, ctl, substrateauthz.RoleOwner, member(provisioner))
		Expect(err).NotTo(HaveOccurred())
		pc, err := cl.ControlAs(provisioner)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = pc.Close() })
		rec = &order{ControlClient: ateapiv1.NewControlClient(pc)}
		prov = &substrateauthz.Provisioner{Control: rec, Editors: []string{member(reconciler)}, Viewers: []string{member(agentd)}, Owner: owner}

		_, err = ctl.CreateAtespace(ctx, &ateapiv1.CreateAtespaceRequest{Atespace: &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: space}}})
		Expect(err).NotTo(HaveOccurred())
		_, err = ctl.CreateActorTemplate(ctx, &ateapiv1.CreateActorTemplateRequest{ActorTemplate: &ateapiv1.ActorTemplate{
			Metadata: &ateapiv1.ResourceMetadata{Atespace: space, Name: "tpl"}, Resources: &ateapiv1.ResourceRequirements{},
		}})
		Expect(err).NotTo(HaveOccurred())
		// A source actor that was suspended once, and the tag that its snapshot made.
		createActor(ctx, "src", "")
		suspendOnce(ctx, "src")
		_, err = ctl.CreateTag(ctx, &ateapiv1.CreateTagRequest{Tag: &ateapiv1.Tag{
			Metadata:    &ateapiv1.ResourceMetadata{Atespace: space, Name: "snap"},
			Scope:       ateapiv1.TagScope_TAG_SCOPE_ATESPACE,
			SourceActor: &ateapiv1.ObjectRef{Atespace: space, Name: "src"},
		}})
		Expect(err).NotTo(HaveOccurred())
	})

	It("refuses a tag that an actor borrows, deletes nothing and leaves the actor with its home", func(ctx SpecContext) {
		createActor(ctx, "clone", "snap")
		err := prov.DeleteTag(ctx, space, "snap")
		Expect(err).To(MatchError(execution.ErrBorrowed))
		Expect(err).To(MatchError(ContainSubstring("clone")))
		Expect(cl.Tags(space)).To(Equal([]string{"snap"}))
		Expect(cl.Calls("DeleteTag")).To(BeZero(), "the refusal happens before the call to Substrate")
		Expect(cl.HomeLost(space, "clone")).To(BeFalse())
	})

	It("refuses the whole batch when one tag of it is borrowed", func(ctx SpecContext) {
		cl.SeedTag(space, "free", ateapiv1.TagScope_TAG_SCOPE_ATESPACE)
		createActor(ctx, "clone", "snap")
		got, err := ctl.ListTags(ctx, &ateapiv1.ListTagsRequest{Atespace: space})
		Expect(err).NotTo(HaveOccurred())
		Expect(prov.DeleteTags(ctx, space, got.GetTags())).To(MatchError(execution.ErrBorrowed))
		Expect(cl.Tags(space)).To(Equal([]string{"free", "snap"}), "no tag is deleted before every tag is checked")
	})

	It("allows the tag once the borrower was suspended once", func(ctx SpecContext) {
		createActor(ctx, "clone", "snap")
		suspendOnce(ctx, "clone")
		Expect(prov.DeleteTag(ctx, space, "snap")).To(Succeed())
		Expect(cl.Tags(space)).To(BeEmpty())
		Expect(cl.HomeLost(space, "clone")).To(BeFalse())
	})

	It("allows the tag once the borrower is deleted", func(ctx SpecContext) {
		createActor(ctx, "clone", "snap")
		_, err := ctl.DeleteActor(ctx, &ateapiv1.DeleteActorRequest{Actor: &ateapiv1.ObjectRef{Atespace: space, Name: "clone"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(prov.DeleteTag(ctx, space, "snap")).To(Succeed())
		Expect(cl.Tags(space)).To(BeEmpty())
	})

	It("is not a borrower: an actor that was not made from the tag", func(ctx SpecContext) {
		createActor(ctx, "other", "")
		Expect(prov.DeleteTag(ctx, space, "snap")).To(Succeed())
	})

	It("is not a borrower: an actor made from the PUBLISHED tag of the same name in another atespace", func(ctx SpecContext) {
		const other = "kw-fedcba9876543210"
		_, err := ctl.CreateAtespace(ctx, &ateapiv1.CreateAtespaceRequest{Atespace: &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: other}}})
		Expect(err).NotTo(HaveOccurred())
		_, err = ctl.CreateActorTemplate(ctx, &ateapiv1.CreateActorTemplateRequest{ActorTemplate: &ateapiv1.ActorTemplate{
			Metadata: &ateapiv1.ResourceMetadata{Atespace: other, Name: "tpl"}, Resources: &ateapiv1.ResourceRequirements{},
		}})
		Expect(err).NotTo(HaveOccurred())
		_, err = ctl.CreateActor(ctx, &ateapiv1.CreateActorRequest{Actor: &ateapiv1.Actor{
			Metadata:      &ateapiv1.ResourceMetadata{Atespace: other, Name: "src"},
			ActorTemplate: &ateapiv1.ObjectRef{Atespace: other, Name: "tpl"},
		}})
		Expect(err).NotTo(HaveOccurred())
		ref := &ateapiv1.ObjectRef{Atespace: other, Name: "src"}
		_, err = ctl.ResumeActor(ctx, &ateapiv1.ResumeActorRequest{Actor: ref})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() ateapiv1.ActorState { return cl.State(other, "src") }).WithContext(ctx).
			WithPolling(5 * time.Millisecond).Should(Equal(ateapiv1.ActorState_ACTOR_STATE_RUNNING))
		_, err = ctl.SuspendActor(ctx, &ateapiv1.SuspendActorRequest{Actor: ref})
		Expect(err).NotTo(HaveOccurred())
		_, err = ctl.CreateTag(ctx, &ateapiv1.CreateTagRequest{Tag: &ateapiv1.Tag{
			Metadata:    &ateapiv1.ResourceMetadata{Atespace: other, Name: "snap"},
			Scope:       ateapiv1.TagScope_TAG_SCOPE_PUBLISHED,
			SourceActor: ref,
		}})
		Expect(err).NotTo(HaveOccurred())
		// An actor of this atespace, made from the template and the PUBLISHED tag of the other atespace.
		_, err = ctl.CreateActor(ctx, &ateapiv1.CreateActorRequest{Actor: &ateapiv1.Actor{
			Metadata:      &ateapiv1.ResourceMetadata{Atespace: space, Name: "foreign"},
			ActorTemplate: &ateapiv1.ObjectRef{Atespace: other, Name: "tpl"},
			SourceTag:     &ateapiv1.ObjectRef{Atespace: other, Name: "snap"},
		}})
		Expect(err).NotTo(HaveOccurred())

		Expect(prov.DeleteTag(ctx, space, "snap")).To(Succeed())
		Expect(cl.Tags(space)).To(BeEmpty())
		Expect(cl.Tags(other)).To(Equal([]string{"snap"}))
		Expect(cl.HomeLost(space, "foreign")).To(BeFalse(), "the tag of the other atespace is still there")
	})

	It("takes a tag that is already gone as done", func(ctx SpecContext) {
		Expect(prov.DeleteTag(ctx, space, "nothing")).To(Succeed())
	})

	It("refuses a tag whose scope is not the atespace, before any delete", func(ctx SpecContext) {
		cl.SeedTag(space, "pub", ateapiv1.TagScope_TAG_SCOPE_PUBLISHED)
		err := prov.DeleteTag(ctx, space, "pub")
		Expect(errors.Is(err, execution.ErrUnproven)).To(BeTrue())
		Expect(cl.Calls("DeleteTag")).To(BeZero())
	})

	It("shows that Substrate itself loses the home of a borrower (the fake models the real behaviour)", func(ctx SpecContext) {
		createActor(ctx, "clone", "snap")
		// The guard is bypassed on purpose: the call goes to Substrate directly.
		_, err := ctl.DeleteTag(ctx, &ateapiv1.DeleteTagRequest{Tag: &ateapiv1.ObjectRef{Atespace: space, Name: "snap"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(cl.HomeLost(space, "clone")).To(BeTrue())
		_, err = ctl.ResumeActor(ctx, &ateapiv1.ResumeActorRequest{Actor: &ateapiv1.ObjectRef{Atespace: space, Name: "clone"}})
		Expect(err).To(HaveOccurred())
	})

	It("keeps the teardown order of the legacy clean-up: a borrower is deleted before its tag, so the tag goes", func(ctx SpecContext) {
		_, err := ctl.CreateAtespaceAccessPolicy(ctx, &ateapiv1.CreateAtespaceAccessPolicyRequest{
			Atespace: &ateapiv1.ObjectRef{Name: space},
			AccessPolicy: &ateapiv1.AccessPolicy{Metadata: &ateapiv1.ResourceMetadata{Name: "default"}, Bindings: []*ateapiv1.Binding{
				{Role: "editor", Members: []string{member(reconciler)}},
				{Role: "viewer", Members: []string{member(agentd)}},
			}},
		})
		Expect(err).NotTo(HaveOccurred())
		createActor(ctx, "clone", "snap")
		Eventually(func(g Gomega) {
			step, err := prov.CleanLegacyAtespace(ctx, space)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(step).To(Equal(substrateauthz.StepDone))
		}).WithContext(ctx).WithPolling(10 * time.Millisecond).Should(Succeed())
		Expect(rec.seen()).To(Equal([]string{"actor", "actor", "tag", "template", "atespace"}))
		Expect(cl.HasAtespace(space)).To(BeFalse())
	})
})

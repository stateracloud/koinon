// SPDX-License-Identifier: Apache-2.0

package substrateinstall_test

import (
	"bytes"
	"context"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/execution"
	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
	"github.com/stateracloud/koinon/internal/substrateauthz"
	"github.com/stateracloud/koinon/internal/substrateinstall"
)

// The adopt step (issue #1548) writes this install's policy over the atespaces whose name carries the owner ID of the
// mark, and over no other atespace.
func TestAdoptTakesOverTheAtespacesOfTheMarkOnly(t *testing.T) {
	g := NewWithT(t)
	f := grantCluster([]*ateapiv1.Binding{{Role: "owner", Members: []string{"user:alice"}}})
	defer f.cl.Stop()
	ctx := context.Background()

	const mark = "koinon_test_not-a-real-mark"
	owner := execution.OwnerID(mark)
	mine1 := execution.InstallWorkspaceName(owner, [16]byte{1})
	mine2 := execution.InstallWorkspaceName(owner, [16]byte{2})
	otherOwner := execution.OwnerID("koinon_test_not-a-real-other-mark")
	theirs := execution.InstallWorkspaceName(otherOwner, [16]byte{1})
	live := substrateauthz.Member("koinon", "koinon-reconciler")
	liveViewer := substrateauthz.Member("koinon", "koinon-agentd")

	// The live install A made all three atespaces with its policy.
	ctl, closeFn, err := f.dial(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	defer closeFn()
	for n, o := range map[string]string{mine1: owner, mine2: owner, theirs: otherOwner} {
		g.Expect((&substrateauthz.Provisioner{Control: ctl, Editors: []string{live}, Viewers: []string{liveViewer}, Owner: o}).EnsureAtespace(ctx, n)).To(Succeed())
	}

	restored := substrateauthz.Member("koinon-restore", "koinon-reconciler")
	restoredViewer := substrateauthz.Member("koinon-restore", "koinon-agentd")
	adopt := substrateinstall.Adopt{
		Mark: mark, Editors: []string{restored}, Viewers: []string{restoredViewer}, Replaces: []string{live, liveViewer},
	}
	var out bytes.Buffer

	// Without --yes it prints the members it would replace and writes nothing.
	_, err = installerWith(f, &out).AdoptAtespaces(ctx, adopt)
	g.Expect(err).To(MatchError(substrateinstall.ErrAdoptNotConfirmed))
	g.Expect(out.String()).To(ContainSubstring("atespace " + mine1 + ": replace " + liveViewer + ", " + live + " with " + restored))
	for _, n := range []string{mine1, mine2} {
		g.Expect(substrateauthz.HasMember(f.cl.Policy(n), "editor", live)).To(BeTrue(), n)
	}
	g.Expect(f.cl.Calls("UpdateAtespaceAccessPolicy")).To(BeZero())

	adopt.Yes = true
	out.Reset()
	names, err := installerWith(f, &out).AdoptAtespaces(ctx, adopt)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(names).To(ConsistOf(mine1, mine2))
	for _, n := range []string{mine1, mine2} {
		p := f.cl.Policy(n)
		g.Expect(substrateauthz.HasMember(p, "editor", restored)).To(BeTrue(), n)
		g.Expect(substrateauthz.HasMember(p, "viewer", restoredViewer)).To(BeTrue(), n)
		g.Expect(substrateauthz.HasMember(p, "editor", live)).To(BeFalse(), n)
	}
	// An atespace of another mark keeps the live policy.
	g.Expect(substrateauthz.HasMember(f.cl.Policy(theirs), "editor", live)).To(BeTrue())
	g.Expect(out.String()).To(ContainSubstring("adopted atespace " + mine1))

	// It is repeatable.
	again, err := installerWith(f, &out).AdoptAtespaces(ctx, adopt)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(again).To(HaveLen(2))

	_, err = installerWith(f, &out).AdoptAtespaces(ctx, substrateinstall.Adopt{Yes: true})
	g.Expect(err).To(HaveOccurred())
	_, err = installerWith(f, &out).AdoptAtespaces(ctx, substrateinstall.Adopt{Mark: mark, Editors: adopt.Editors, Viewers: adopt.Viewers, Yes: true})
	g.Expect(err).To(HaveOccurred(), "adopt needs the members of the install it replaces")
}

// Adopt overwrites only a policy whose ServiceAccount members are exactly the replaced install's: a policy that names
// any other ServiceAccount (a third install) refuses the whole takeover, with no write, also with --yes.
func TestAdoptRefusesAPolicyWithOtherMembers(t *testing.T) {
	g := NewWithT(t)
	f := grantCluster([]*ateapiv1.Binding{{Role: "owner", Members: []string{"user:alice"}}})
	defer f.cl.Stop()
	ctx := context.Background()

	const mark = "koinon_test_not-a-real-mark"
	owner := execution.OwnerID(mark)
	plain := execution.InstallWorkspaceName(owner, [16]byte{1})
	mixed := execution.InstallWorkspaceName(owner, [16]byte{2})
	live := substrateauthz.Member("koinon", "koinon-reconciler")
	liveViewer := substrateauthz.Member("koinon", "koinon-agentd")
	third := substrateauthz.Member("koinon-third", "koinon-reconciler")

	ctl, closeFn, err := f.dial(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	defer closeFn()
	g.Expect((&substrateauthz.Provisioner{Control: ctl, Editors: []string{live}, Viewers: []string{liveViewer}, Owner: owner}).EnsureAtespace(ctx, plain)).To(Succeed())
	g.Expect((&substrateauthz.Provisioner{Control: ctl, Editors: []string{live, third}, Viewers: []string{liveViewer}, Owner: owner}).EnsureAtespace(ctx, mixed)).To(Succeed())
	writes := f.cl.Calls("UpdateAtespaceAccessPolicy")

	restored := substrateauthz.Member("koinon-restore", "koinon-reconciler")
	restoredViewer := substrateauthz.Member("koinon-restore", "koinon-agentd")
	var out bytes.Buffer
	names, err := installerWith(f, &out).AdoptAtespaces(ctx, substrateinstall.Adopt{
		Mark: mark, Editors: []string{restored}, Viewers: []string{restoredViewer}, Replaces: []string{live, liveViewer}, Yes: true,
	})
	g.Expect(err).To(MatchError(execution.ErrForeign))
	g.Expect(names).To(BeEmpty())
	g.Expect(out.String()).To(ContainSubstring("refuse atespace " + mixed))
	g.Expect(f.cl.Calls("UpdateAtespaceAccessPolicy")).To(Equal(writes), "nothing is written")
	for _, n := range []string{plain, mixed} {
		g.Expect(substrateauthz.HasMember(f.cl.Policy(n), "editor", live)).To(BeTrue(), n)
		g.Expect(substrateauthz.HasMember(f.cl.Policy(n), "editor", restored)).To(BeFalse(), n)
	}

	// Members of only part of the replaced install, or of another release, are refused too.
	_, err = installerWith(f, &out).AdoptAtespaces(ctx, substrateinstall.Adopt{
		Mark: mark, Editors: []string{restored}, Viewers: []string{restoredViewer}, Replaces: []string{live}, Yes: true,
	})
	g.Expect(err).To(MatchError(execution.ErrForeign))
	g.Expect(f.cl.Calls("UpdateAtespaceAccessPolicy")).To(Equal(writes))
}

// An atespace of the mark that has no access policy (its policy was deleted, or its creation stopped before the
// policy) is listed in the plan as "no access policy", not as this install's already, and adopt creates the policy.
func TestAdoptPlansAndCreatesAMissingPolicy(t *testing.T) {
	g := NewWithT(t)
	f := grantCluster([]*ateapiv1.Binding{{Role: "owner", Members: []string{"user:alice"}}})
	defer f.cl.Stop()
	ctx := context.Background()

	const mark = "koinon_test_not-a-real-mark"
	bare := execution.InstallWorkspaceName(execution.OwnerID(mark), [16]byte{3})
	ctl, closeFn, err := f.dial(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	defer closeFn()
	_, err = ctl.CreateAtespace(ctx, &ateapiv1.CreateAtespaceRequest{Atespace: &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: bare}}})
	g.Expect(err).NotTo(HaveOccurred())

	restored := substrateauthz.Member("koinon-restore", "koinon-reconciler")
	restoredViewer := substrateauthz.Member("koinon-restore", "koinon-agentd")
	adopt := substrateinstall.Adopt{
		Mark: mark, Editors: []string{restored}, Viewers: []string{restoredViewer},
		Replaces: []string{substrateauthz.Member("koinon", "koinon-reconciler"), substrateauthz.Member("koinon", "koinon-agentd")},
	}
	var out bytes.Buffer
	_, err = installerWith(f, &out).AdoptAtespaces(ctx, adopt)
	g.Expect(err).To(MatchError(substrateinstall.ErrAdoptNotConfirmed))
	g.Expect(out.String()).To(ContainSubstring("atespace " + bare + ": no access policy; create one with " + restored))
	g.Expect(out.String()).NotTo(ContainSubstring("this install's already"))
	g.Expect(f.cl.Calls("CreateAtespaceAccessPolicy")).To(BeZero(), "the plan writes nothing")

	adopt.Yes = true
	names, err := installerWith(f, &out).AdoptAtespaces(ctx, adopt)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(names).To(ConsistOf(bare))
	g.Expect(substrateauthz.HasMember(f.cl.Policy(bare), "editor", restored)).To(BeTrue())
	g.Expect(substrateauthz.HasMember(f.cl.Policy(bare), "viewer", restoredViewer)).To(BeTrue())
}

// A release installed with fullnameOverride (or nameOverride) names its ServiceAccounts with it: adopt grants the
// names that the chart gave both releases, not names made from the release name only.
func TestAdoptGrantsTheNamesOfAReleaseWithNameOverrides(t *testing.T) {
	g := NewWithT(t)
	f := grantCluster([]*ateapiv1.Binding{{Role: "owner", Members: []string{"user:alice"}}})
	defer f.cl.Stop()
	ctx := context.Background()

	const mark = "koinon_test_not-a-real-mark"
	owner := execution.OwnerID(mark)
	name := execution.InstallWorkspaceName(owner, [16]byte{1})
	from := substrateauthz.ChartNames{Release: "prod", NameOverride: "agents"}
	to := substrateauthz.ChartNames{Release: "prod", FullnameOverride: "team-a"}
	ctl, closeFn, err := f.dial(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	defer closeFn()
	liveSA := substrateauthz.Member("koinon", "prod-agents-reconciler")
	g.Expect((&substrateauthz.Provisioner{Control: ctl, Editors: []string{liveSA}, Viewers: []string{substrateauthz.Member("koinon", "prod-agents-agentd")}, Owner: owner}).EnsureAtespace(ctx, name)).To(Succeed())

	a := substrateinstall.AdoptReleases("koinon-restore", to, "koinon", from)
	a.Mark, a.Yes = mark, true
	var out bytes.Buffer
	names, err := installerWith(f, &out, "koinon-restore/team-a-reconciler", "koinon-restore/team-a-agentd").AdoptAtespaces(ctx, a)
	g.Expect(err).NotTo(HaveOccurred(), out.String())
	g.Expect(names).To(ConsistOf(name))
	p := f.cl.Policy(name)
	g.Expect(substrateauthz.HasMember(p, "editor", substrateauthz.Member("koinon-restore", "team-a-reconciler"))).To(BeTrue())
	g.Expect(substrateauthz.HasMember(p, "viewer", substrateauthz.Member("koinon-restore", "team-a-agentd"))).To(BeTrue())
	g.Expect(substrateauthz.HasMember(p, "editor", liveSA)).To(BeFalse())
}

// Adopt refuses, before any call to Substrate, when a ServiceAccount it would grant does not exist in this
// install's namespace (a name that the operator got wrong, such as a missed fullnameOverride): a wrong name never
// reports success.
func TestAdoptRefusesAMissingServiceAccountWithNoWrite(t *testing.T) {
	g := NewWithT(t)
	f := grantCluster([]*ateapiv1.Binding{{Role: "owner", Members: []string{"user:alice"}}})
	defer f.cl.Stop()
	ctx := context.Background()

	const mark = "koinon_test_not-a-real-mark"
	owner := execution.OwnerID(mark)
	name := execution.InstallWorkspaceName(owner, [16]byte{1})
	ctl, closeFn, err := f.dial(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	defer closeFn()
	live := substrateauthz.Member("koinon", "koinon-reconciler")
	g.Expect((&substrateauthz.Provisioner{Control: ctl, Editors: []string{live}, Viewers: []string{substrateauthz.Member("koinon", "koinon-agentd")}, Owner: owner}).EnsureAtespace(ctx, name)).To(Succeed())
	opens := f.opens

	// The restored release has fullnameOverride team-a, but the operator passed only the release name.
	a := substrateinstall.AdoptReleases("koinon-restore", substrateauthz.ChartNames{Release: "koinon"}, "koinon", substrateauthz.ChartNames{Release: "koinon"})
	a.Mark, a.Yes = mark, true
	var out bytes.Buffer
	names, err := installerWith(f, &out, "koinon-restore/team-a-reconciler", "koinon-restore/team-a-agentd").AdoptAtespaces(ctx, a)
	g.Expect(err).To(MatchError(ContainSubstring("no ServiceAccount koinon-restore/koinon-reconciler")))
	g.Expect(names).To(BeEmpty())
	g.Expect(f.opens).To(Equal(opens), "no call to Substrate")
	g.Expect(f.cl.Calls("UpdateAtespaceAccessPolicy")).To(BeZero())
	g.Expect(substrateauthz.HasMember(f.cl.Policy(name), "editor", live)).To(BeTrue())
}

// A policy that names no other install's ServiceAccount but differs from this install's (only a person in it) is
// planned as a repair, not as this install's already, and the takeover repairs it.
func TestAdoptPlansARepair(t *testing.T) {
	g := NewWithT(t)
	f := grantCluster([]*ateapiv1.Binding{{Role: "owner", Members: []string{"user:alice"}}})
	defer f.cl.Stop()
	ctx := context.Background()

	const mark = "koinon_test_not-a-real-mark"
	name := execution.InstallWorkspaceName(execution.OwnerID(mark), [16]byte{4})
	ctl, closeFn, err := f.dial(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	defer closeFn()
	_, err = ctl.CreateAtespace(ctx, &ateapiv1.CreateAtespaceRequest{Atespace: &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: name}}})
	g.Expect(err).NotTo(HaveOccurred())
	_, err = ctl.CreateAtespaceAccessPolicy(ctx, &ateapiv1.CreateAtespaceAccessPolicyRequest{
		Atespace:     &ateapiv1.ObjectRef{Name: name},
		AccessPolicy: &ateapiv1.AccessPolicy{Metadata: &ateapiv1.ResourceMetadata{Name: substrateauthz.PolicyName}, Bindings: []*ateapiv1.Binding{{Role: "owner", Members: []string{"user:alice"}}}},
	})
	g.Expect(err).NotTo(HaveOccurred())

	restored := substrateauthz.Member("koinon-restore", "koinon-reconciler")
	restoredViewer := substrateauthz.Member("koinon-restore", "koinon-agentd")
	adopt := substrateinstall.Adopt{
		Mark: mark, Editors: []string{restored}, Viewers: []string{restoredViewer},
		Replaces: []string{substrateauthz.Member("koinon", "koinon-reconciler"), substrateauthz.Member("koinon", "koinon-agentd")},
	}
	var out bytes.Buffer
	_, err = installerWith(f, &out).AdoptAtespaces(ctx, adopt)
	g.Expect(err).To(MatchError(substrateinstall.ErrAdoptNotConfirmed))
	g.Expect(out.String()).To(ContainSubstring("atespace " + name + ": repair the policy to " + restored))
	g.Expect(out.String()).NotTo(ContainSubstring("this install's already"))
	g.Expect(f.cl.Calls("UpdateAtespaceAccessPolicy")).To(BeZero(), "the plan writes nothing")

	adopt.Yes = true
	out.Reset()
	names, err := installerWith(f, &out).AdoptAtespaces(ctx, adopt)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(names).To(ConsistOf(name))
	p := f.cl.Policy(name)
	g.Expect(substrateauthz.HasMember(p, "editor", restored)).To(BeTrue())
	g.Expect(substrateauthz.HasMember(p, "viewer", restoredViewer)).To(BeTrue())
	g.Expect(substrateauthz.HasMember(p, "owner", "user:alice")).To(BeFalse())

	out.Reset()
	_, err = installerWith(f, &out).AdoptAtespaces(ctx, substrateinstall.Adopt{Mark: mark, Editors: adopt.Editors, Viewers: adopt.Viewers, Replaces: adopt.Replaces})
	g.Expect(err).To(MatchError(substrateinstall.ErrAdoptNotConfirmed))
	g.Expect(out.String()).To(ContainSubstring("the policy is this install's already"))
}

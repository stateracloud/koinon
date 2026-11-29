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
	theirs := execution.InstallWorkspaceName(execution.OwnerID("koinon_test_not-a-real-other-mark"), [16]byte{1})
	live := substrateauthz.Member("koinon", "koinon-reconciler")
	liveViewer := substrateauthz.Member("koinon", "koinon-agentd")

	// The live install A made all three atespaces with its policy.
	ctl, closeFn, err := f.dial(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	defer closeFn()
	for _, n := range []string{mine1, mine2, theirs} {
		g.Expect((&substrateauthz.Provisioner{Control: ctl, Editors: []string{live}, Viewers: []string{liveViewer}}).EnsureAtespace(ctx, n)).To(Succeed())
	}

	restored := substrateauthz.Member("koinon-restore", "koinon-reconciler")
	restoredViewer := substrateauthz.Member("koinon-restore", "koinon-agentd")
	var out bytes.Buffer
	names, err := installerWith(f, &out).AdoptAtespaces(ctx, mark, []string{restored}, []string{restoredViewer})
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
	again, err := installerWith(f, &out).AdoptAtespaces(ctx, mark, []string{restored}, []string{restoredViewer})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(again).To(HaveLen(2))

	_, err = installerWith(f, &out).AdoptAtespaces(ctx, "", nil, nil)
	g.Expect(err).To(HaveOccurred())
}

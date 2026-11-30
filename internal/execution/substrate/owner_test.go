// SPDX-License-Identifier: Apache-2.0

package substrate_test

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/execution/substrate"
	"github.com/stateracloud/koinon/internal/execution/substrate/fakeate"
)

// The owner guard (issue #1548): a driver that has an Owner refuses every call on an atespace whose name does not
// carry it, before any Substrate call. An actor of another install is then not read, resumed, suspended, repointed,
// snapshotted, given egress or exec'd by this install's driver, whatever a restored database records.
var _ = Describe("a driver with an install owner", func() {
	const (
		owner = "0123abcd0123abcd" // the shape of execution.OwnerID: 16 hex characters
		other = "fedcba98fedcba98"
	)
	var (
		live, mine *substrate.Driver
		ours       string
	)

	BeforeEach(func(ctx SpecContext) {
		cl := fakeate.New()
		control, router, err := cl.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(cl.Stop)
		DeferCleanup(control.Close)
		DeferCleanup(router.Close)
		// The live install's driver has no owner check and made an actor in atespace org-acme (a name that no
		// owner prefix matches), as a driver of another install does.
		live = substrate.New(control, router, specConfig())
		_, err = live.EnsureWorkspace(ctx, ws, nil)
		Expect(err).NotTo(HaveOccurred())
		ready(ctx, live, "a")
		// This install's driver shares the Substrate and the actor name ledger of the fake.
		mine = substrate.New(control, router, specConfig(substrate.Config{
			Owner: owner, PollInterval: 5 * time.Millisecond, GuestReadyTimeout: 2 * time.Second, DrainTimeout: 200 * time.Millisecond,
		}))
		ours = execution.InstallWorkspaceName(owner, [16]byte{1})
	})

	It("names an org's atespace with the owner, in 28 characters", func() {
		Expect(ours).To(HavePrefix("kw-0123abcd-"))
		Expect(ours).To(HaveLen(28))
		Expect(execution.OwnsWorkspace(owner, ours)).To(BeTrue())
		Expect(execution.OwnsWorkspace(other, ours)).To(BeFalse())
		Expect(execution.OwnsWorkspace("", ours)).To(BeFalse())
		Expect(execution.InstallWorkspaceName(other, [16]byte{1})).NotTo(Equal(ours))
		Expect(execution.InstallWorkspaceName(owner, [16]byte{2})).NotTo(Equal(ours))
		Expect(execution.InstallWorkspaceName(owner, [16]byte{1})).To(Equal(ours))
	})

	It("refuses every call on an atespace of another install, and leaves its actor as it was", func(ctx SpecContext) {
		before, err := live.GetSandbox(ctx, ws, "a")
		Expect(err).NotTo(HaveOccurred())

		calls := map[string]func() error{
			"EnsureWorkspace": func() error { _, err := mine.EnsureWorkspace(ctx, ws, nil); return err },
			"CreateSandbox":   func() error { _, err := mine.CreateSandbox(ctx, ws, spec("b")); return err },
			"GetSandbox":      func() error { _, err := mine.GetSandbox(ctx, ws, "a"); return err },
			"StartSandbox":    func() error { _, err := mine.StartSandbox(ctx, ws, "a"); return err },
			"StopSandbox":     func() error { _, err := mine.StopSandbox(ctx, ws, "a"); return err },
			"SuspendSandbox":  func() error { _, err := mine.SuspendSandbox(ctx, ws, "a"); return err },
			"ResumeSandbox":   func() error { _, err := mine.ResumeSandbox(ctx, ws, "a"); return err },
			"DeleteSandbox":   func() error { _, err := mine.DeleteSandbox(ctx, ws, "a"); return err },
			"RepointSandbox":  func() error { _, err := mine.RepointSandbox(ctx, ws, "a", spec("a")); return err },
			"RevertSandbox":   func() error { _, err := mine.RevertSandbox(ctx, ws, "a"); return err },
			"SnapshotSandbox": func() error { _, err := mine.SnapshotSandbox(ctx, ws, "a"); return err },
			"RestoreSandbox": func() error {
				_, err := mine.RestoreSandbox(ctx, ws, execution.SnapshotRef{ID: "s", Digest: "sha256:00"}, spec("c"))
				return err
			},
			"SetGatewayAccess": func() error { return mine.SetGatewayAccess(ctx, ws, "a", execution.GatewayAccess{}) },
			"Exec": func() error {
				_, err := mine.Exec(ctx, ws, "a", execution.ExecRequest{Command: []string{"true"}})
				return err
			},
			"Upload":               func() error { return mine.Upload(ctx, ws, "a", "/home", strings.NewReader("")) },
			"CheckFront":           func() error { return mine.CheckFront(ctx, ws, "a") },
			"Observe":              func() error { _, err := mine.Observe(ctx, ws, "a"); return err },
			"WaitPhase":            func() error { _, err := mine.WaitPhase(ctx, ws, "a", execution.PhaseReady); return err },
			"DeleteUnusedTemplate": func() error { return mine.DeleteUnusedTemplate(ctx, ws, "kt-0123456789abcdef0123") },
		}
		for name, call := range calls {
			Expect(call()).To(MatchError(execution.ErrForeign), name)
		}

		after, err := live.GetSandbox(ctx, ws, "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(after.Phase).To(Equal(before.Phase))
		Expect(after.ID).To(Equal(before.ID))
	})

	It("works on an atespace that carries its owner", func(ctx SpecContext) {
		_, err := mine.EnsureWorkspace(ctx, ours, nil)
		Expect(err).NotTo(HaveOccurred())
		_, err = mine.CreateSandbox(ctx, ours, spec("m"))
		Expect(err).NotTo(HaveOccurred())
		_, err = mine.WaitPhase(ctx, ours, "m", execution.PhaseReady)
		Expect(err).NotTo(HaveOccurred())
	})
})

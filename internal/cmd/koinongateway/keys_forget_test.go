// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"bytes"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// The forget action of the key-admin Job (ADR 0097, amendment of 2026-12-17, items 9 and 10): what it reports, and
// when it fails.
var _ = Describe("keys forget", func() {
	var (
		admin gatewaykeys.Admin
		sec   gatewaykeys.SecretStore
		out   *bytes.Buffer
		o     *keysOptions
	)
	BeforeEach(func(ctx SpecContext) {
		pool := pgtest.Start(ctx)
		sec = gatewaykeys.SecretStore{Client: fake.NewClientset(), Namespace: "koinon", Name: "rel-gateway-recipient-key"}
		ws, err := secretstore.NewKeyAdminWrappers(secretstore.StaticBoundOnly(secretstore.BoundOnly{}), secretstore.Local{})
		Expect(err).NotTo(HaveOccurred())
		out = &bytes.Buffer{}
		admin = gatewaykeys.Admin{DB: pool, Secrets: sec, Wrap: ws, Replicas: 1, Now: time.Now, Logf: func(string, ...any) {}}
		o = &keysOptions{}
	})
	activate := func(ctx SpecContext) string {
		GinkgoHelper()
		id, err := admin.Add(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(gatewaykeys.ReportLoaded(ctx, admin.DB, id, "gw-a")).To(Succeed())
		_, err = admin.Activate(ctx)
		Expect(err).NotTo(HaveOccurred())
		return id
	}

	It("fails the Job when no key is active and the new key stays pending, also with no wait", func(ctx SpecContext) {
		lost := activate(ctx)
		Expect(sec.Delete(ctx, lost)).To(Succeed())
		o.forgetKey = lost
		err := o.forget(ctx, admin, out)
		Expect(err).To(MatchError(gatewaykeys.ErrNotLoaded))
		Expect(err.Error()).To(ContainSubstring("no gateway key is active"))
		Expect(out.String()).To(ContainSubstring("stays pending"))
	})

	It("succeeds when an active key stays (the control)", func(ctx SpecContext) {
		lost := activate(ctx)
		activate(ctx) // lost is retiring now
		Expect(sec.Delete(ctx, lost)).To(Succeed())
		o.forgetKey = lost
		Expect(o.forget(ctx, admin, out)).To(Succeed())
		Expect(out.String()).NotTo(ContainSubstring("is the new key"))
	})

	It("names the new key on a run that finds the key forgotten already", func(ctx SpecContext) {
		lost := activate(ctx)
		Expect(sec.Delete(ctx, lost)).To(Succeed())
		o.forgetKey = lost
		Expect(o.forget(ctx, admin, out)).To(MatchError(gatewaykeys.ErrNotLoaded))
		rows, err := gatewaykeys.List(ctx, admin.DB)
		Expect(err).NotTo(HaveOccurred())
		var pending string
		for _, r := range rows {
			if r.State == gatewaykeys.Pending {
				pending = r.KeyID
			}
		}
		Expect(pending).NotTo(BeEmpty())

		By("the next run: the key is forgotten already, and the new key is reported")
		out.Reset()
		Expect(gatewaykeys.ReportLoaded(ctx, admin.DB, pending, "gw-a")).To(Succeed())
		Expect(o.forget(ctx, admin, out)).To(Succeed())
		Expect(out.String()).To(SatisfyAll(ContainSubstring("forgotten already"), ContainSubstring("gateway key "+pending+" is the new key"),
			ContainSubstring("gateway key "+pending+" is active")))

		By("the control: a run with an active key names no new key")
		out.Reset()
		Expect(o.forget(ctx, admin, out)).To(Succeed())
		Expect(out.String()).To(ContainSubstring("forgotten already"))
		Expect(out.String()).NotTo(ContainSubstring("is the new key"))
	})
})

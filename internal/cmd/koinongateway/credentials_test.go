// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"bytes"
	"context"
	"log/slog"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credfetch"
)

var _ = Describe("stateCredentials", func() {
	var (
		buf bytes.Buffer
		log *slog.Logger
	)
	BeforeEach(func() {
		buf.Reset()
		log = slog.New(slog.NewTextHandler(&buf, nil))
	})

	It("uses the fetching store of a copy with the gateway keys", func() {
		s := credfetch.New(credfetch.Config{})
		Expect(stateCredentials(s, true, true, log)).To(BeIdenticalTo(s))
		Expect(buf.String()).To(BeEmpty())
	})

	It("fails closed on an MCP half with egress routes and no recipient key", func() {
		c := stateCredentials(nil, true, true, log)
		Expect(c).To(BeAssignableToTypeOf(&credfetch.Keyless{}))
		Expect(buf.String()).To(ContainSubstring("level=WARN"))
		Expect(buf.String()).To(ContainSubstring("--recipient-key-dir"))

		// The copy never acks a forge credential it cannot open: each one of the applied revision is a fault.
		refs := []gateway.SealedRef{{OrgID: "o", ID: "forge-a", Hash: "sha256:a"}}
		c.Sync(context.Background(), refs)
		c.Activate(refs)
		Expect(c.Faults()).To(Equal([]gateway.CredentialFault{
			{ID: "forge-a", Hash: "sha256:a", Reason: gateway.FaultUnknownKey},
		}))
	})

	It("names no store when the copy has no egress listener or no MCP half", func() {
		Expect(stateCredentials(nil, false, true, log)).To(BeNil())
		Expect(stateCredentials(nil, true, false, log)).To(BeNil())
		Expect(buf.String()).To(BeEmpty())
	})
})

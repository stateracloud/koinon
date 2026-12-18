// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"bytes"
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("the egress-callout mode (ADR 0139 slice 1)", func() {
	valid := func() calloutConfig {
		return calloutConfig{
			listenAddr: ":9443", listeners: []string{"koinon-model-gateway.koinon.svc.cluster.local:8080"},
			credentialBundle: "/etc/koinon/callout/tls/credential-bundle.pem", clientCA: "/etc/koinon/callout/tls/client-ca.pem",
			clientIDs: []string{"spiffe://cluster.local/ns/ate-system/sa/atenet-egress"}, drainTimeout: 1,
			decisionLimit: time.Second,
		}
	}

	It("accepts a complete configuration", func() {
		c := valid()
		Expect(c.validate()).To(Succeed())
	})

	DescribeTable("refuses an incomplete configuration",
		func(change func(*calloutConfig), want string) {
			c := valid()
			change(&c)
			Expect(c.validate()).To(MatchError(ContainSubstring(want)))
		},
		Entry("no gateway listener", func(c *calloutConfig) { c.listeners = nil }, "--gateway-listener is required"),
		Entry("a listener without a port", func(c *calloutConfig) { c.listeners = []string{"koinon.example.com"} }, "want host:port"),
		Entry("a listener with a wildcard", func(c *calloutConfig) { c.listeners = []string{"*.koinon.svc:8080"} }, "--gateway-listener"),
		Entry("a listener at an IP address", func(c *calloutConfig) { c.listeners = []string{"10.0.0.1:8080"} }, "--gateway-listener"),
		Entry("no certificate", func(c *calloutConfig) { c.credentialBundle = "" }, "mTLS only"),
		Entry("no client CA", func(c *calloutConfig) { c.clientCA = "" }, "mTLS only"),
		Entry("no client ID", func(c *calloutConfig) { c.clientIDs = nil }, "--client-id is required"),
		Entry("a client ID that is not a SPIFFE ID", func(c *calloutConfig) { c.clientIDs = []string{"atenet-egress"} }, "SPIFFE ID"),
		Entry("no decision limit", func(c *calloutConfig) { c.decisionLimit = 0 }, "--decision-limit"),
		Entry("a decision limit as long as Substrate's", func(c *calloutConfig) { c.decisionLimit = 2 * time.Second }, "--decision-limit"),
	)

	It("is a subcommand of koinon-gateway that needs no State stream", func() {
		cmd := NewRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{
			"egress-callout", "--gateway-listener", "koinon-model-gateway.koinon.svc.cluster.local:8080",
			"--client-id", "spiffe://cluster.local/ns/ate-system/sa/atenet-egress",
		})
		err := cmd.ExecuteContext(context.Background())
		Expect(err).To(MatchError(ContainSubstring("--credential-bundle and --client-ca are required")))
	})
})

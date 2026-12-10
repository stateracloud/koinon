// SPDX-License-Identifier: Apache-2.0

//go:build load

package loadtest_test

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/loadtest"
)

// The reference of the MCP path: the same calls to the fake MCP server with no gateway between, so a
// gateway's overhead is its numbers minus these (issue 280).
var _ = Describe("the fake MCP server, called directly", Label("load"), func() {
	It("serves the reference load", func(ctx SpecContext) {
		fake, err := loadtest.StartFakeMCP(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(fake.Stop)
		ep := loadtest.Endpoint{
			Driver: "direct (no gateway)", URL: fmt.Sprintf("http://127.0.0.1:%d/mcp", fake.Port),
			Headers: map[string]string{"X-Api-Key": loadtest.FakeMCPToken},
			Tool:    "read_item", StreamTool: "stream_progress",
		}
		var results []loadtest.Result
		for _, conc := range loadtest.Levels() {
			res, err := ep.ToolCalls(ctx, conc, 2*time.Second, loadtest.Duration())
			Expect(err).NotTo(HaveOccurred())
			results = append(results, res)
			Expect(res.Calls).To(BeNumerically(">", 0), "calls are served at %d sessions", conc)
			Expect(res.Errors).To(BeZero(), "the fake MCP server drops no call at %d sessions: %v", conc, res.ErrorKinds)
		}
		res, err := ep.Streams(ctx, 64, 20, 500*time.Millisecond, loadtest.Duration()+10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Errors).To(BeZero(), "the fake server completes every stream: %v", res.ErrorKinds)
		Expect(res.Notes["progressReceived"]).To(BeNumerically(">=", res.Notes["progressExpected"]), "the fake server sends every notification")
		results = append(results, res)
		Expect(loadtest.Save(results)).To(Succeed())
	}, SpecTimeout(30*time.Minute))
})

// The reference of the model path: the same calls to the fake model server with no gateway between.
var _ = Describe("the fake model server, called directly", Label("load"), func() {
	It("serves the reference load", func(ctx SpecContext) {
		fake, err := loadtest.StartFakeModel(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(fake.Stop)
		ep := loadtest.ModelEndpoint{Driver: "direct (no gateway)", BaseURL: fake.BaseURL()}
		var results []loadtest.Result
		for _, conc := range loadtest.Levels() {
			res, err := ep.ChatCalls(ctx, conc, 2*time.Second, loadtest.Duration())
			Expect(err).NotTo(HaveOccurred())
			results = append(results, res)
			Expect(res.Calls).To(BeNumerically(">", 0), "calls are served at %d callers", conc)
			Expect(res.Errors).To(BeZero(), "the fake model server drops no call at %d callers: %v", conc, res.ErrorKinds)
		}
		res, err := ep.Streams(ctx, 64, loadtest.Duration()+10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Errors).To(BeZero(), "the fake server completes every stream")
		Expect(res.Notes["eventsReceived"]).To(Equal(res.Notes["eventsExpected"]), "every stream has all its events")
		results = append(results, res)
		Expect(loadtest.Save(results)).To(Succeed())
	}, SpecTimeout(30*time.Minute))
})

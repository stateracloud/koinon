// SPDX-License-Identifier: Apache-2.0

package agentd_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"

	sdk "github.com/coder/acp-go-sdk"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/acp"
	"github.com/stateracloud/koinon/internal/agentd"
)

var _ = Describe("Error classification", func() {
	rpc := func(msg string, data map[string]any) error {
		return sdk.NewRequestError(-32603, msg, data)
	}

	DescribeTable("prompt errors",
		func(err error, want string) {
			got, _ := agentd.ClassifyError(err)
			Expect(got).To(Equal(want))
		},
		Entry("a structured 400 that mentions a timeout is not retried",
			rpc("invalid_request: the timeout field must be positive", map[string]any{"statusCode": 400}), "fatal"),
		Entry("a structured 400 that mentions a 5xx-looking number is not retried",
			rpc("invalid_request: max 500 tokens", map[string]any{"statusCode": 400}), "fatal"),
		Entry("a structured 503 is transient", rpc("boom", map[string]any{"statusCode": 503}), "transient"),
		Entry("a structured 429 is throttled", rpc("slow down", map[string]any{"status": 429}), "throttled"),
		Entry("context_length_exceeded overrides the status",
			rpc("context_length_exceeded", map[string]any{"statusCode": 400}), "context_overflow"),
		Entry("insufficient_quota overrides the status",
			rpc("insufficient_quota", map[string]any{"statusCode": 429}), "budget"),
		Entry("koinon-gateway's open breaker is throttled",
			rpc("provider_unavailable: calls paused", map[string]any{"statusCode": 503}), "throttled"),
		Entry("koinon-gateway's open breaker without a status is throttled",
			errors.New("provider_unavailable: calls paused"), "throttled"),
		Entry("koinon-gateway's open breaker as OpenCode reports it: the message text only",
			rpc("Internal error: the model provider failed repeatedly, so koinon-gateway pauses calls to it; retry after the Retry-After",
				map[string]any{"service": "session"}), "throttled"),
		Entry("provider_unavailable under another status is not the breaker",
			rpc("upstream says provider_unavailable", map[string]any{"statusCode": 400}), "fatal"),
		Entry("without a status, the text decides: timeout", errors.New("request timed out"), "transient"),
		Entry("without a status, the text decides: 529", errors.New("HTTP 529 overloaded"), "transient"),
		Entry("unknown errors are fatal", errors.New("nope"), "fatal"),
	)

	DescribeTable("errors that may be the gateway refusing a spent budget's key",
		func(err error, gateway bool) { Expect(agentd.ClassifyGateway(err)).To(Equal(gateway)) },
		Entry("a structured 401", rpc("Authentication required", map[string]any{"statusCode": 401}), true),
		Entry("OpenCode's 401 without a status",
			rpc("Authentication required: provider authentication required", nil), true),
		Entry("a structured 429", rpc("slow down", map[string]any{"status": 429}), true),
		Entry("a 429 in the text", errors.New("429 Too Many Requests"), true),
		Entry("a provider's rate limit phrase", errors.New("rate limit exceeded"), true),
		Entry("a 403", rpc("denied", map[string]any{"statusCode": 403}), false),
		Entry("a 503", rpc("boom", map[string]any{"statusCode": 503}), false),
		Entry("an unknown error", errors.New("nope"), false),
	)

	DescribeTable("errors the gateway's record can improve (an authentication failure worded by the harness)",
		func(err error, want bool) { Expect(agentd.IsAuthLike(err)).To(Equal(want)) },
		Entry("OpenCode's error without a status", rpc("Authentication required: provider authentication required", nil), true),
		Entry("a structured 401", rpc("Authentication required", map[string]any{"statusCode": 401}), true),
		Entry("a 403 names itself", rpc("denied", map[string]any{"statusCode": 403}), false),
		Entry("a 429", rpc("slow down", map[string]any{"status": 429}), false),
		Entry("an unknown error", errors.New("nope"), false),
	)

	Describe("the gateway's record of the provider refusing the request", func() {
		opencode := rpc("Authentication required: provider authentication required", nil)
		// refused403 is the reason of a provider 403: neutral, since a 403 is often a content or policy
		// refusal and sometimes a key without a permission, and with no harness text.
		refused403 := func(from string) string {
			return from + " refused the request (HTTP 403): often a content or policy refusal; check the provider's key permissions if this repeats."
		}

		It("makes a provider 403 a policy failure, not a gateway-key fault", func() {
			class, gateway, reason := agentd.RefusedByProvider(opencode, 403, "openrouter")
			Expect(class).To(Equal("policy"))
			Expect(gateway).To(BeFalse(), "a spent budget's check must not take it")
			Expect(reason).To(Equal(refused403("The model provider (openrouter)")))
		})

		// The corpus holds provider refusals in the shapes providers send and the words a harness
		// reports for them: OpenCode's fixed text for every refusal, and for a 401 also that text
		// followed by the provider's body, as a harness that passes the body on would say it.
		It("gives a provider 403 the neutral reason without the harness's words; a 401 keeps them", func() {
			var corpus struct {
				Harness struct {
					Message string `json:"message"`
				} `json:"harness"`
				Errors []struct {
					Name         string          `json:"name"`
					ProviderType string          `json:"provider_type"`
					Status       int             `json:"status"`
					Message      string          `json:"message"`
					Body         json.RawMessage `json:"body"`
				} `json:"errors"`
			}
			raw, err := os.ReadFile("testdata/provider_errors.json")
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Unmarshal(raw, &corpus)).To(Succeed())
			Expect(corpus.Errors).NotTo(BeEmpty())
			for _, e := range corpus.Errors {
				var body bytes.Buffer
				Expect(json.Compact(&body, e.Body)).To(Succeed())
				switch e.Status {
				case 403:
					class, _, reason := agentd.RefusedByProvider(rpc(corpus.Harness.Message, nil), e.Status, e.ProviderType)
					Expect(class).To(Equal("policy"), e.Name)
					Expect(reason).To(Equal(refused403("The model provider ("+e.ProviderType+")")), e.Name)
					Expect(reason).NotTo(ContainSubstring("Authentication required"), e.Name)
				case 401:
					for _, withBody := range []bool{false, true} {
						said := corpus.Harness.Message
						if withBody {
							said += ": " + body.String()
						}
						class, _, reason := agentd.RefusedByProvider(rpc(said, nil), e.Status, e.ProviderType)
						Expect(class).To(Equal("fatal"), e.Name)
						Expect(reason).To(ContainSubstring("(HTTP 401)"), e.Name)
						Expect(reason).To(ContainSubstring("[as reported by the harness: "), e.Name)
						Expect(reason).To(ContainSubstring(corpus.Harness.Message), e.Name)
						if withBody {
							Expect(reason).To(ContainSubstring(e.Message), e.Name)
						}
					}
				default:
					Fail("the corpus has a status this spec does not check: " + e.Name)
				}
			}
		})

		It("makes a provider 401 a provider-key fault, fatal, not the agent's gateway key", func() {
			class, gateway, reason := agentd.RefusedByProvider(opencode, 401, "anthropic")
			Expect(class).To(Equal("fatal"))
			Expect(gateway).To(BeFalse())
			Expect(reason).To(And(ContainSubstring("rejected the API key Koinon holds for it (HTTP 401)"), ContainSubstring("provider's key in the catalog")))
			Expect(reason).NotTo(ContainSubstring("gateway key"))
		})

		It("names the provider only when it is known", func() {
			_, _, reason := agentd.RefusedByProvider(opencode, 403, "")
			Expect(reason).To(Equal(refused403("The model provider")))
		})
	})

	DescribeTable("ACP stop reasons",
		func(stop acp.StopReason, want string) { Expect(agentd.StopClass(stop)).To(Equal(want)) },
		Entry("refusal is policy", acp.StopRefusal, "policy"),
		Entry("max_tokens is budget", acp.StopMaxTokens, "budget"),
		Entry("max_turn_requests is budget", acp.StopMaxTurnRequests, "budget"),
		Entry("anything else is fatal", acp.StopReason("weird"), "fatal"),
	)
})

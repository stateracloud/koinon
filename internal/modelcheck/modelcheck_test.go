// SPDX-License-Identifier: Apache-2.0

package modelcheck_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/modelcheck"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
)

var _ = Describe("Compare", func() {
	It("accepts the line, with surrounding whitespace or one pair of quotes", func() {
		for _, reply := range []string{modelcheck.Line, "  " + modelcheck.Line + "\n", "\"" + modelcheck.Line + "\"", "`" + modelcheck.Line + "`"} {
			ok, diff := modelcheck.Compare(modelcheck.Line, reply)
			Expect(ok).To(BeTrue(), reply)
			Expect(diff).To(Equal([]modelcheck.Segment{{Op: modelcheck.Equal, Text: modelcheck.Line}}))
		}
	})

	It("reports any other change, character for character", func() {
		for _, reply := range []string{
			"Maria Schneider, Hauptstrasse 12, 10115 Berlin, namespace payments-prod-eu.",
			"maria Schneider, Hauptstrasse 12, 10115 Berlin, namespace payments-prod-eu",
			"Sure! " + modelcheck.Line,
			"",
		} {
			ok, _ := modelcheck.Compare(modelcheck.Line, reply)
			Expect(ok).To(BeFalse(), reply)
		}
	})

	It("shows masked words as deleted and inserted, and the rest as equal", func() {
		_, diff := modelcheck.Compare("name Maria Schneider, namespace dev", "name [NAME], namespace dev")
		Expect(diff).To(Equal([]modelcheck.Segment{
			{Op: modelcheck.Equal, Text: "name "},
			{Op: modelcheck.Deleted, Text: "Maria Schneider"},
			{Op: modelcheck.Inserted, Text: "[NAME]"},
			{Op: modelcheck.Equal, Text: ", namespace dev"},
		}))
	})

	It("rebuilds both texts from the segments", func() {
		sent, got := "a b c d", "a x c y d"
		_, diff := modelcheck.Compare(sent, got)
		var left, right string
		for _, s := range diff {
			if s.Op != modelcheck.Inserted {
				left += s.Text
			}
			if s.Op != modelcheck.Deleted {
				right += s.Text
			}
		}
		Expect(left).To(Equal(sent))
		Expect(right).To(Equal(got))
	})
})

type key string

// org is an org ID for the specs that need one.
var org = pgtype.UUID{Bytes: [16]byte{1}, Valid: true}

func (k key) Key(context.Context, pgtype.UUID) (string, error) { return string(k), nil }

var _ = Describe("GatewayChat", func() {
	It("posts one chat completion with the org's key and returns the reply", func(ctx SpecContext) {
		var auth, path string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth, path = r.Header.Get("Authorization"), r.URL.Path
			writeSSE(w, "", `{"choices":[{"delta":{"role":"assistant","content":"hel"}}]}`, "", `{"choices":[{"delta":{"content":"lo"}}]}`, "", "[DONE]")
		}))
		DeferCleanup(srv.Close)
		got, err := modelcheck.GatewayChat{URL: srv.URL + "/", Keys: key("koinon_test_not-a-real-token")}.Complete(ctx, pgtype.UUID{}, "m", modelformat.OpenAI, "hi")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("hello"))
		Expect(path).To(Equal("/v1/chat/completions"))
		Expect(auth).To(Equal("Bearer koinon_test_not-a-real-token"))
	})

	// The check only compares text, so it sends no sampling parameters: newer models reject them
	// (Anthropic: "temperature is deprecated for this model").
	DescribeTable("sends only model, messages, max_tokens and stream",
		func(ctx SpecContext, format modelformat.Format, path string) {
			var gotPath string
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				_ = json.NewDecoder(r.Body).Decode(&body)
				if gotPath == "/v1/messages" {
					writeSSE(w, "content_block_start", `{"type":"content_block_start","content_block":{"type":"text","text":"x"}}`,
						"message_stop", `{"type":"message_stop"}`)
					return
				}
				writeSSE(w, "", `{"choices":[{"delta":{"content":"x"}}]}`, "", "[DONE]")
			}))
			DeferCleanup(srv.Close)
			_, err := modelcheck.GatewayChat{URL: srv.URL, Keys: key("k")}.Complete(ctx, pgtype.UUID{}, "m", format, "hi")
			Expect(err).NotTo(HaveOccurred())
			Expect(gotPath).To(Equal(path))
			Expect(body).NotTo(HaveKey("temperature"))
			Expect(body).NotTo(HaveKey("top_p"))
			Expect(body).NotTo(HaveKey("top_k"))
			Expect(body).To(HaveLen(4))
			Expect(body).To(HaveKey("model"))
			Expect(body).To(HaveKey("messages"))
			Expect(body).To(HaveKey("max_tokens"))
			Expect(body).To(HaveKeyWithValue("stream", true), "the check streams (#1889)")
		},
		Entry("openai: chat completions", modelformat.OpenAI, "/v1/chat/completions"),
		Entry("anthropic: Messages", modelformat.Anthropic, "/v1/messages"),
	)

	// The Responses API takes input and max_output_tokens. The check is stateless as a run is (ADR
	// 0069, amendment of 2026-12-10), though the gateway sets store: false itself.
	It("posts one stateless response on the responses route and returns its output text", func(ctx SpecContext) {
		var gotPath string
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&body)
			writeResponse(w, `{"object":"response","status":"completed","output":[`+
				`{"type":"reasoning","summary":[],"encrypted_content":"opaque"},`+
				`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hel"},{"type":"refusal","refusal":"no"},{"type":"output_text","text":"lo"}]}]}`)
		}))
		DeferCleanup(srv.Close)
		got, err := modelcheck.GatewayChat{URL: srv.URL, Keys: key("k")}.Complete(ctx, pgtype.UUID{}, "m", modelformat.Responses, "hi")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("hello"))
		Expect(gotPath).To(Equal("/v1/responses"))
		Expect(body).To(Equal(map[string]any{
			"model": "m", "input": "hi", "max_output_tokens": float64(4096), "store": false, "stream": true,
		}))
	})

	// The reasoning tokens of a model that always reasons count against max_output_tokens. The probe
	// sends no reasoning setting (a model that does not reason refuses one, and the efforts accepted
	// differ by model), so its limit leaves room for the reasoning before the line.
	It("leaves room for the reasoning of a model that always reasons", func(ctx SpecContext) {
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&body)
			writeResponse(w, `{"object":"response","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"x"}]}]}`)
		}))
		DeferCleanup(srv.Close)
		_, err := modelcheck.GatewayChat{URL: srv.URL, Keys: key("k")}.Complete(ctx, pgtype.UUID{}, "gpt-6-astra", modelformat.Responses, "hi")
		Expect(err).NotTo(HaveOccurred())
		Expect(body).NotTo(HaveKey("reasoning"))
		Expect(body["max_output_tokens"]).To(BeNumerically(">=", 4096))
	})

	DescribeTable("reports a response with no output text",
		func(ctx SpecContext, reply string, want []string) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeResponse(w, reply)
			}))
			DeferCleanup(srv.Close)
			_, err := modelcheck.GatewayChat{URL: srv.URL, Keys: key("k")}.Complete(ctx, pgtype.UUID{}, "m", modelformat.Responses, "hi")
			for _, w := range want {
				Expect(err).To(MatchError(ContainSubstring(w)))
			}
		},
		Entry("completed", `{"object":"response","status":"completed","output":[{"type":"reasoning","summary":[]}]}`,
			[]string{"no text"}),
		Entry("incomplete at the output limit: says the reasoning used it",
			`{"object":"response","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"reasoning","summary":[]}]}`,
			[]string{"incomplete", "max_output_tokens", "reasoning", "before any text"}),
		Entry("incomplete for another reason: names it",
			`{"object":"response","status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]}`,
			[]string{"incomplete", "content_filter", "no text"}),
		Entry("failed: names the code and the message",
			`{"object":"response","status":"failed","error":{"code":"server_error","message":"The model failed."},"output":[]}`,
			[]string{"the reply failed (server_error)", "The model failed."}),
		Entry("failed with text: still a failure",
			`{"object":"response","status":"failed","error":{"code":"rate_limit_exceeded","message":"slow down"},`+
				`"output":[{"type":"message","content":[{"type":"output_text","text":"part"}]}]}`,
			[]string{"the reply failed (rate_limit_exceeded)", "slow down"}),
		Entry("failed without an error object",
			`{"object":"response","status":"failed","output":[]}`,
			[]string{"the reply failed (unknown)"}),
	)

	It("cuts a long failure message", func(ctx SpecContext) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeResponse(w, `{"object":"response","status":"failed","error":{"code":"server_error","message":"`+
				strings.Repeat("x", 1000)+`"},"output":[]}`)
		}))
		DeferCleanup(srv.Close)
		_, err := modelcheck.GatewayChat{URL: srv.URL, Keys: key("k")}.Complete(ctx, pgtype.UUID{}, "m", modelformat.Responses, "hi")
		Expect(err).To(MatchError(ContainSubstring("...")))
		Expect(len(err.Error())).To(BeNumerically("<", 400))
	})

	It("returns the text of an incomplete response, so the comparison shows the cut", func(ctx SpecContext) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeResponse(w, `{"object":"response","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},`+
				`"output":[{"type":"message","content":[{"type":"output_text","text":"hel"}]}]}`)
		}))
		DeferCleanup(srv.Close)
		got, err := modelcheck.GatewayChat{URL: srv.URL, Keys: key("k")}.Complete(ctx, pgtype.UUID{}, "m", modelformat.Responses, "hi")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("hel"))
	})

	// koinon-reconciler writes the org's check key into a Secret on a pass; until then the Secret is
	// missing or holds no key. The check says that it is not ready yet, and names no Secret.
	DescribeTable("says the check is not ready yet while the org's key is not set up",
		func(ctx SpecContext, secrets ...runtime.Object) {
			kube := kubefake.NewClientset(secrets...)
			_, err := modelcheck.GatewayChat{
				URL:  "http://gateway.invalid",
				Keys: mcpservers.KubeExecKeys{Client: kube, Namespace: "koinon", SecretName: mcpservers.ModelCheckSecretName},
			}.Complete(ctx, org, "m", modelformat.OpenAI, "hi")
			Expect(err).To(MatchError(modelcheck.ErrNotReady))
			Expect(err).To(MatchError(ContainSubstring("the check is not ready yet")))
			Expect(err).To(MatchError(ContainSubstring("try again shortly")), "the admin API asks for a retry after 30 s")
			Expect(err.Error()).NotTo(ContainSubstring("Secret"))
			Expect(err.Error()).NotTo(ContainSubstring(mcpservers.ModelCheckSecretName(org)))
		},
		Entry("no Secret yet"),
		Entry("a Secret without the key", &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "koinon", Name: mcpservers.ModelCheckSecretName(org)}}),
	)

	It("reports a gateway refusal", func(ctx SpecContext) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":"unknown model"}`, http.StatusNotFound)
		}))
		DeferCleanup(srv.Close)
		_, err := modelcheck.GatewayChat{URL: srv.URL, Keys: key("k")}.Complete(ctx, pgtype.UUID{}, "m", modelformat.OpenAI, "hi")
		Expect(err).To(MatchError(ContainSubstring("404")))
	})

	// The check posts to the route of the model's format, as a run does (ADR 0069), against the
	// fake model server's own routes, which answer in each API's shape.
	Describe("against the fake model server", func() {
		masked := strings.NewReplacer("Maria Schneider", "[NAME]", "Hauptstrasse 12, 10115 Berlin", "[ADDRESS]").Replace(modelcheck.Line)
		var fake *fakemodel.Server
		var srv *httptest.Server
		BeforeEach(func() {
			var err error
			fake, err = fakemodel.New(
				fakemodel.Script{Model: "faithful", Turns: []fakemodel.Turn{{Text: modelcheck.Line}}},
				fakemodel.Script{Model: "masking", Turns: []fakemodel.Turn{{Text: masked}}},
			)
			Expect(err).NotTo(HaveOccurred())
			srv = httptest.NewServer(fake)
			DeferCleanup(srv.Close)
		})
		gw := func() modelcheck.GatewayChat {
			return modelcheck.GatewayChat{URL: srv.URL, Keys: key("koinon_test_not-a-real-token")}
		}
		paths := func() []string {
			var out []string
			for _, r := range fake.Requests() {
				out = append(out, r.Path)
			}
			return out
		}

		DescribeTable("returns the reply, and posts to the route of the format",
			func(ctx SpecContext, format modelformat.Format, path string) {
				got, err := gw().Complete(ctx, pgtype.UUID{}, "faithful", format, modelcheck.Prompt)
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal(modelcheck.Line))
				Expect(paths()).To(Equal([]string{path}))
			},
			Entry("openai: chat completions", modelformat.OpenAI, "/v1/chat/completions"),
			Entry("anthropic: Messages", modelformat.Anthropic, "/v1/messages"),
			Entry("no format: chat completions", modelformat.Format(""), "/v1/chat/completions"),
		)

		DescribeTable("shows what a masking filter changed, in either format",
			func(ctx SpecContext, format modelformat.Format) {
				got, err := gw().Complete(ctx, pgtype.UUID{}, "masking", format, modelcheck.Prompt)
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal(masked))
				ok, diff := modelcheck.Compare(modelcheck.Line, got)
				Expect(ok).To(BeFalse())
				Expect(diff).To(Equal([]modelcheck.Segment{
					{Op: modelcheck.Deleted, Text: "Maria Schneider, Hauptstrasse 12"},
					{Op: modelcheck.Inserted, Text: "[NAME]"},
					{Op: modelcheck.Equal, Text: ", "},
					{Op: modelcheck.Deleted, Text: "10115 Berlin"},
					{Op: modelcheck.Inserted, Text: "[ADDRESS]"},
					{Op: modelcheck.Equal, Text: ", namespace payments-prod-eu"},
				}))
			},
			Entry("openai", modelformat.OpenAI),
			Entry("anthropic", modelformat.Anthropic),
		)

		It("reports a Messages reply with no text", func(ctx SpecContext) {
			bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeSSE(w, "message_start", `{"type":"message_start","message":{"content":[]}}`, "message_stop", `{"type":"message_stop"}`)
			}))
			DeferCleanup(bad.Close)
			_, err := modelcheck.GatewayChat{URL: bad.URL, Keys: key("k")}.Complete(ctx, pgtype.UUID{}, "m", modelformat.Anthropic, "hi")
			Expect(err).To(MatchError(ContainSubstring("no text")))
		})
	})
})

// SPDX-License-Identifier: Apache-2.0

package harnesses_test

import (
	"encoding/json"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/acp"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
)

// ADR 0069, amendment of 2026-12-10: a model in the responses format runs on the koinon-responses
// entry, which posts OpenAI Responses requests to <gateway>/v1/responses. koinon-gateway keeps them
// stateless, so the entry sends every request in full: store false, no previous_response_id, and the
// reasoning items of the earlier calls, with their encrypted content, next to the tool outputs.

const (
	responsesMarker = "KOINON-RESPONSES"
	responsesPrompt = responsesMarker + ": add notes.txt, then read it back."
	responsesReply  = "notes.txt holds koinon-two."
	// responsesModel is a name OpenCode's own heuristics know (GPT-6), so the spec runs what a real
	// model of the family gets.
	responsesModel = "gpt-6-astra"
)

// responsesScript makes two tool calls in a row, each with a reasoning item, then answers. The
// read's result holds what the patch wrote, which tells the last step apart. OpenCode offers a GPT
// model its patch tool, not write.
func responsesScript() fakemodel.Script {
	thinks := fakemodel.Usage{InputTokens: 100, OutputTokens: 20, ReasoningTokens: 8}
	return fakemodel.Script{Model: responsesModel, Turns: []fakemodel.Turn{
		{When: fakemodel.When{ToolResult: fakemodel.AnyTool, ToolResultContains: "koinon-two"}, Text: responsesReply, Usage: thinks},
		{
			When:      fakemodel.When{ToolResult: fakemodel.AnyTool, UserContains: responsesMarker},
			ToolCalls: []fakemodel.ToolCall{{Name: "read", Arguments: map[string]any{"path": workdir + "/notes.txt"}}},
			Usage:     thinks,
		},
		{
			When: fakemodel.When{UserContains: responsesMarker},
			ToolCalls: []fakemodel.ToolCall{{Name: "patch", Arguments: map[string]any{
				"patchText": "*** Begin Patch\n*** Add File: " + workdir + "/notes.txt\n+koinon-two\n*** End Patch",
			}}},
			Usage: thinks,
		},
		{Text: helloReply},
	}}
}

// responsesItem is the part of an input item the spec reads.
type responsesItem struct {
	Type             string          `json:"type"`
	ID               string          `json:"id"`
	CallID           string          `json:"call_id"`
	EncryptedContent json.RawMessage `json:"encrypted_content"`
}

// responsesBody is the part of a Responses request the spec reads.
type responsesBody struct {
	Store   *bool             `json:"store"`
	Include []string          `json:"include"`
	Input   []responsesItem   `json:"input"`
	Tools   []json.RawMessage `json:"tools"`
	Other   map[string]json.RawMessage
}

func readResponsesBody(raw []byte) responsesBody {
	GinkgoHelper()
	var b responsesBody
	Expect(json.Unmarshal(raw, &b)).To(Succeed())
	Expect(json.Unmarshal(raw, &b.Other)).To(Succeed())
	return b
}

// itemsOf returns the input items of type typ.
func (b responsesBody) itemsOf(typ string) []responsesItem {
	var out []responsesItem
	for _, it := range b.Input {
		if it.Type == typ {
			out = append(out, it)
		}
	}
	return out
}

var _ = Describe("koinon-opencode with --model-format responses", func() {
	It("refuses a chat-completions cache switch with Responses", func(ctx SpecContext) {
		sb := newOpencodeSandbox(ctx, instructionsMarker+"\n")
		base := opencode.command("http://gw.test/v1", "m-1", "http://gw.test/mcp")
		for _, cache := range []string{"--cache-anthropic", "--cache-alibaba"} {
			_, stderr, code := sb.try(ctx, append(slices.Clone(base), "--model-format", "responses", cache)...)
			Expect(code).To(Equal(64), "%s: %s", cache, stderr)
			Expect(stderr).To(ContainSubstring("applies to the openai model format only"), cache)
		}
	}, SpecTimeout(2*time.Minute))

	It("completes a turn of two tool calls with stateless requests to /v1/responses that carry the reasoning back", func(ctx SpecContext) {
		gw := newGateway(responsesScript())
		// The fake refuses with 400 what OpenAI would refuse or could not resolve without stored state:
		// store not false, previous_response_id, an item_reference, a reasoning item without its
		// encrypted content, and a tool output without the reasoning item of its call.
		gw.model.SetStrictResponses(true)
		sb := newOpencodeSandbox(ctx, instructionsMarker+"\n")
		h, session := harnessFor(ctx, sb, gw, responsesModel, modelformat.Responses, "")

		stop, err := h.conn.Prompt(ctx, session, responsesPrompt)
		Expect(err).NotTo(HaveOccurred())
		Expect(stop).To(Equal(acp.StopEndTurn))
		updates, _ := h.client.take()
		Expect(acp.Text(updates, "agent_message_chunk")).To(ContainSubstring(responsesReply))
		Expect(sb.run(ctx, "cat", workdir+"/notes.txt")).To(Equal("koinon-two\n"))

		reqs := gw.model.Requests()
		Expect(len(reqs)).To(BeNumerically(">=", 3), "the prompt, the answer to each tool output")
		Expect(requestsOn(gw, "/v1/chat/completions")).To(BeEmpty(), "chat completions was not used")
		Expect(requestsOn(gw, "/v1/messages")).To(BeEmpty(), "Messages was not used")
		Expect(requestsOn(gw, "/v1/responses")).To(HaveLen(len(reqs)), "every model request is a Responses request")

		var last responsesBody
		for i, r := range reqs {
			b := readResponsesBody(r.Body)
			Expect(b.Store).NotTo(BeNil(), "request %d sends no store", i)
			Expect(*b.Store).To(BeFalse(), "request %d", i)
			Expect(b.Include).To(ContainElement("reasoning.encrypted_content"), "request %d", i)
			for _, f := range []string{"previous_response_id", "conversation", "background", "prompt"} {
				Expect(b.Other).NotTo(HaveKey(f), "request %d", i)
			}
			for _, it := range b.Input {
				Expect(it.Type).NotTo(Equal("item_reference"), "request %d", i)
			}
			for _, t := range b.Tools {
				var tool struct{ Type string }
				Expect(json.Unmarshal(t, &tool)).To(Succeed())
				Expect(tool.Type).To(Equal("function"), "request %d offers a tool OpenAI would run itself", i)
			}
			if len(b.itemsOf("function_call_output")) > len(last.itemsOf("function_call_output")) {
				last = b
			}
			// The key is a bearer token, the header the gateway's key policy reads.
			Expect(r.Header.Values("Authorization")).To(Equal([]string{"Bearer " + fakeKey}), "request %d", i)
		}

		By("the last request sends both calls again in full: each call, its output and its reasoning item")
		Expect(last.itemsOf("function_call")).To(HaveLen(2))
		Expect(last.itemsOf("function_call_output")).To(HaveLen(2))
		reasoning := last.itemsOf("reasoning")
		Expect(reasoning).To(HaveLen(2))
		for _, it := range reasoning {
			var enc string
			Expect(json.Unmarshal(it.EncryptedContent, &enc)).To(Succeed(), "reasoning item %s", it.ID)
			Expect(enc).To(Equal("enc_fake_"+it.ID), "the encrypted content as the provider returned it")
		}
		Expect(gw.anonymous()).To(BeEmpty())
	}, SpecTimeout(4*time.Minute))
})

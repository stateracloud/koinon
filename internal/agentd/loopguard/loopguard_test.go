// SPDX-License-Identifier: Apache-2.0

package loopguard_test

import (
	"encoding/json"
	"fmt"

	sdk "github.com/coder/acp-go-sdk"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentd/loopguard"
)

var _ = Describe("the loop guard", func() {
	var d *loopguard.Detector
	var seq int

	BeforeEach(func() {
		d = loopguard.New(loopguard.DefaultThresholds)
		seq = 0
	})

	feed := func(u sdk.SessionUpdate) { d.Observe(sdk.SessionNotification{SessionId: "s", Update: u}) }
	id := func() sdk.ToolCallId { seq++; return sdk.ToolCallId(fmt.Sprintf("t%d", seq)) }

	// start announces a call; finish ends it with a status and an output.
	start := func(tid sdk.ToolCallId, cmd string) {
		feed(sdk.StartToolCall(tid, "bash", sdk.WithStartKind(sdk.ToolKindExecute), sdk.WithStartRawInput(map[string]any{"cmd": cmd})))
	}
	finish := func(tid sdk.ToolCallId, st sdk.ToolCallStatus, out string) {
		feed(sdk.UpdateToolCall(tid, sdk.WithUpdateStatus(st), sdk.WithUpdateRawOutput(out)))
	}
	call := func(cmd string, st sdk.ToolCallStatus, out string) {
		tid := id()
		start(tid, cmd)
		finish(tid, st, out)
	}
	// msg is a message chunk with a message id.
	msg := func(mid, text string) sdk.SessionUpdate {
		u := sdk.UpdateAgentMessageText(text)
		id := sdk.MessageId(mid)
		u.AgentMessageChunk.MessageId = &id
		return u
	}
	detected := func() loopguard.Pattern {
		select {
		case p := <-d.Signal():
			return p
		default:
			return ""
		}
	}

	It("finds the same action with the same result after four steps", func() {
		for range 3 {
			call("ls", sdk.ToolCallStatusCompleted, "a b")
		}
		Expect(detected()).To(BeEmpty())
		call("ls", sdk.ToolCallStatusCompleted, "a b")
		Expect(detected()).To(Equal(loopguard.SameAction))
	})

	It("does not call the same action a loop when the result changes", func() {
		for i := range 8 {
			call("tail log", sdk.ToolCallStatusCompleted, fmt.Sprintf("line %d", i))
		}
		Expect(detected()).To(BeEmpty())
	})

	It("finds the same failing action after three steps, whatever the error text", func() {
		call("make", sdk.ToolCallStatusFailed, "error 1")
		call("make", sdk.ToolCallStatusFailed, "error 2")
		Expect(detected()).To(BeEmpty())
		call("make", sdk.ToolCallStatusFailed, "error 3")
		Expect(detected()).To(Equal(loopguard.SameError))
	})

	It("does not mix a failure with a success", func() {
		call("make", sdk.ToolCallStatusFailed, "boom")
		call("make", sdk.ToolCallStatusCompleted, "ok")
		call("make", sdk.ToolCallStatusFailed, "boom")
		Expect(detected()).To(BeEmpty())
	})

	It("finds messages with no tool call between them after three", func() {
		feed(msg("m1", "I will look"))
		feed(sdk.UpdateAgentThoughtText("hm"))
		feed(msg("m2", "I will look again"))
		Expect(detected()).To(BeEmpty())
		feed(sdk.UpdateAgentThoughtText("hm"))
		feed(msg("m3", "Still looking"))
		Expect(detected()).To(Equal(loopguard.Monologue))
	})

	It("does not split one message at its reasoning (one messageId)", func() {
		for range 3 {
			feed(sdk.UpdateAgentThoughtText("hm"))
			feed(msg("m1", "part "))
		}
		Expect(detected()).To(BeEmpty())
	})

	It("does not split one message at its reasoning (no messageId)", func() {
		for range 3 {
			feed(sdk.UpdateAgentThoughtText("hm"))
			feed(sdk.UpdateAgentMessageText("part "))
		}
		Expect(detected()).To(BeEmpty())
	})

	It("counts the chunks of one message once", func() {
		for range 20 {
			feed(sdk.UpdateAgentMessageText("word "))
		}
		Expect(detected()).To(BeEmpty())
	})

	It("ends a monologue with a tool call", func() {
		feed(sdk.UpdateAgentMessageText("one"))
		feed(sdk.UpdateAgentThoughtText("t"))
		feed(sdk.UpdateAgentMessageText("two"))
		call("ls", sdk.ToolCallStatusCompleted, "x")
		feed(sdk.UpdateAgentThoughtText("t"))
		feed(sdk.UpdateAgentMessageText("three"))
		Expect(detected()).To(BeEmpty())
	})

	It("ignores a late update of a call whose step is counted", func() {
		for range 3 {
			tid := id()
			start(tid, "ls")
			finish(tid, sdk.ToolCallStatusCompleted, "a b")
			// More output after the final status, with no status of its own.
			feed(sdk.UpdateToolCall(tid, sdk.WithUpdateRawOutput("late")))
		}
		Expect(detected()).To(BeEmpty())
		call("ls", sdk.ToolCallStatusCompleted, "a b")
		Expect(detected()).To(Equal(loopguard.SameAction))
	})

	It("does not split one message at a late update of a counted call", func() {
		tid := id()
		start(tid, "ls")
		finish(tid, sdk.ToolCallStatusCompleted, "a b")
		for range 4 {
			feed(msg("m1", "part "))
			feed(sdk.UpdateToolCall(tid, sdk.WithUpdateRawOutput("late")))
		}
		Expect(detected()).To(BeEmpty())
	})

	It("finds two actions taking turns after six steps", func() {
		for i := range 6 {
			if i%2 == 0 {
				call("cat a", sdk.ToolCallStatusCompleted, "A")
			} else {
				call("cat b", sdk.ToolCallStatusCompleted, "B")
			}
			if i < 5 {
				Expect(detected()).To(BeEmpty(), "step %d", i)
			}
		}
		Expect(detected()).To(Equal(loopguard.Alternating))
	})

	It("counts parallel calls as one step", func() {
		// Three calls announced together, then finished, are one step: nine calls are three steps.
		round := func() {
			a, b, c := id(), id(), id()
			start(a, "ls")
			start(b, "ls")
			start(c, "ls")
			finish(c, sdk.ToolCallStatusCompleted, "x")
			finish(a, sdk.ToolCallStatusCompleted, "x")
			finish(b, sdk.ToolCallStatusCompleted, "x")
		}
		for range 3 {
			round()
		}
		Expect(detected()).To(BeEmpty())
		round()
		Expect(detected()).To(Equal(loopguard.SameAction))
	})

	It("starts counting again after a reset (a new user message)", func() {
		for range 3 {
			call("ls", sdk.ToolCallStatusCompleted, "a b")
		}
		d.Reset()
		call("ls", sdk.ToolCallStatusCompleted, "a b")
		Expect(detected()).To(BeEmpty())
		for range 3 {
			call("ls", sdk.ToolCallStatusCompleted, "a b")
		}
		Expect(detected()).To(Equal(loopguard.SameAction))
	})

	It("reports a stretch once and drops a signal on reset", func() {
		for range 4 {
			call("ls", sdk.ToolCallStatusCompleted, "a b")
		}
		d.Reset()
		Expect(detected()).To(BeEmpty())
		for range 4 {
			call("ls", sdk.ToolCallStatusCompleted, "a b")
		}
		Expect(detected()).To(Equal(loopguard.SameAction))
		call("ls", sdk.ToolCallStatusCompleted, "a b")
		Expect(detected()).To(BeEmpty(), "the stretch was reported and forgotten")
	})

	// The SDK keeps rawInput and rawOutput as the agent wrote them (acp-go-sdk v0.20.0), so these
	// specs feed wire lines, not the SDK's helpers, which encode a Go map with sorted keys.
	wire := func(update string) {
		GinkgoHelper()
		var n sdk.SessionNotification
		Expect(json.Unmarshal([]byte(`{"sessionId":"s","update":`+update+`}`), &n)).To(Succeed())
		d.Observe(n)
	}
	startWire := func(tid, input string) {
		wire(`{"sessionUpdate":"tool_call","toolCallId":"` + tid + `","title":"bash","kind":"execute","status":"pending","rawInput":` + input + `}`)
	}
	doneWire := func(tid, extra string) {
		wire(`{"sessionUpdate":"tool_call_update","toolCallId":"` + tid + `","status":"completed","rawOutput":"a b"` + extra + `}`)
	}

	It("keeps a call's input when a later update has rawInput null or leaves it out", func() {
		// Calls 1 and 2 repeat their input in the last update; calls 3 and 4 send null, then nothing.
		// The four are the same action only if neither null nor absent clears the input.
		for i := 1; i <= 2; i++ {
			tid := fmt.Sprintf("w%d", i)
			startWire(tid, `{"cmd":"ls"}`)
			doneWire(tid, `,"rawInput":{"cmd":"ls"}`)
		}
		Expect(detected()).To(BeEmpty())
		for i := 3; i <= 4; i++ {
			tid := fmt.Sprintf("w%d", i)
			startWire(tid, `{"cmd":"ls"}`)
			wire(`{"sessionUpdate":"tool_call_update","toolCallId":"` + tid + `","status":"in_progress","rawInput":null}`)
			doneWire(tid, ``)
		}
		Expect(detected()).To(Equal(loopguard.SameAction))
	})

	It("finds the same action when the agent writes the input's keys in another order", func() {
		for i := 1; i <= 4; i++ {
			tid := fmt.Sprintf("k%d", i)
			input := `{"cmd":"ls","cwd":"/sandbox/work"}`
			if i%2 == 0 {
				input = `{"cwd":"/sandbox/work","cmd":"ls"}`
			}
			startWire(tid, input)
			doneWire(tid, `,"rawInput":`+input)
		}
		Expect(detected()).To(Equal(loopguard.SameAction))
	})

	It("turns a pattern off with a threshold of zero", func() {
		d = loopguard.New(loopguard.Thresholds{})
		for range 10 {
			call("ls", sdk.ToolCallStatusCompleted, "a b")
		}
		Expect(detected()).To(BeEmpty())
	})
})

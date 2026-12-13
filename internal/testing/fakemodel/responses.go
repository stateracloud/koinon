// SPDX-License-Identifier: Apache-2.0

package fakemodel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// The OpenAI Responses API (POST /v1/responses, ADR 0069 amendment 2026-12-10).

type responsesRequest struct {
	Model        string `json:"model"`
	Instructions string `json:"instructions"`
	// Input is a string (one user message) or an array of items.
	Input           json.RawMessage `json:"input"`
	Stream          bool            `json:"stream"`
	MaxOutputTokens int             `json:"max_output_tokens"`
	Tools           []struct {
		Name string `json:"name"`
	} `json:"tools"`
}

// responsesItem is an input item: a message, a reasoning item, a function_call or a
// function_call_output. A message may have no type (role and content only).
type responsesItem struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	ID      string          `json:"id"`
	CallID  string          `json:"call_id"`
	Name    string          `json:"name"`
	Content json.RawMessage `json:"content"`
	Output  json.RawMessage `json:"output"`
	// EncryptedContent is the opaque state of a reasoning item.
	EncryptedContent json.RawMessage `json:"encrypted_content"`
}

// responsesItems returns the input as items; a plain string is one user message.
func responsesItems(input json.RawMessage) []responsesItem {
	var s string
	if json.Unmarshal(input, &s) == nil {
		c, _ := json.Marshal(s)
		return []responsesItem{{Type: "message", Role: "user", Content: c}}
	}
	var items []responsesItem
	_ = json.Unmarshal(input, &items)
	return items
}

// responsesText returns content as plain text: a string, or the text parts of an array.
func responsesText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text":
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// fromModel reports whether the item is something the model produced: a reasoning item, a tool
// call, or an assistant message.
func (it responsesItem) fromModel() bool {
	switch it.Type {
	case "reasoning", "function_call":
		return true
	case "", "message":
		return it.Role == "assistant"
	}
	return false
}

func (req responsesRequest) conversation() conversation {
	var c conversation
	if req.Instructions != "" {
		c.systemText = req.Instructions + "\n"
	}
	for _, t := range req.Tools {
		if t.Name != "" {
			c.tools = append(c.tools, t.Name)
		}
	}
	items := responsesItems(req.Input)
	names := map[string]string{}
	prevModel := false
	for _, it := range items {
		// A run of consecutive model items (reasoning, calls, text) is one assistant turn.
		if m := it.fromModel(); m && !prevModel {
			c.assistantTurns++
			prevModel = true
		} else if !m {
			prevModel = false
		}
		switch it.Type {
		case "function_call":
			names[it.CallID] = it.Name
		case "", "message":
			switch it.Role {
			case "user":
				if t := responsesText(it.Content); t != "" {
					c.lastUserText = t
				}
			case "system", "developer":
				c.systemText += responsesText(it.Content) + "\n"
			}
		}
	}
	// Trailing function_call_output items are the results the model is answering.
	for i := len(items) - 1; i >= 0 && items[i].Type == "function_call_output"; i-- {
		c.toolResults = append(c.toolResults, names[items[i].CallID])
		c.toolResultTexts = append(c.toolResultTexts, responsesText(items[i].Output))
	}
	return c
}

// responsesUsage is the ResponseUsage object: input_tokens includes the cached ones.
func responsesUsage(u Usage) map[string]any {
	return map[string]any{
		"input_tokens":          u.InputTokens,
		"input_tokens_details":  map[string]any{"cached_tokens": u.CachedInputTokens},
		"output_tokens":         u.OutputTokens,
		"output_tokens_details": map[string]any{"reasoning_tokens": u.ReasoningTokens},
		"total_tokens":          u.InputTokens + u.OutputTokens,
	}
}

func (r reply) responseID() string { return fmt.Sprintf("resp_fake_%d", r.seq) }

// reasoningID is the ID of the reasoning item of the turn. It is the same on every request that
// selects the turn, so a retry sees the same item.
func (r reply) reasoningID() string { return fmt.Sprintf("rs_fake_%d", r.turnIdx) }

// hasReasoning reports whether the turn thinks: a turn with reasoning tokens carries a reasoning
// item with encrypted content, as an OpenAI reasoning model does, before its text and tool calls.
func (r reply) hasReasoning() bool { return r.turn.Usage.ReasoningTokens > 0 }

func (r reply) reasoningItem() map[string]any {
	it := map[string]any{
		"type": "reasoning", "id": r.reasoningID(), "summary": []any{},
		"encrypted_content": "enc_fake_" + r.reasoningID(),
	}
	if r.incomplete && r.turn.Text == "" && len(r.turn.ToolCalls) == 0 {
		it["status"] = "incomplete"
	}
	return it
}

func (r reply) messageItem(text string, final bool) map[string]any {
	content := []any{}
	status := "in_progress"
	if final {
		content = []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}
		status = r.itemStatus(len(r.turn.ToolCalls) == 0)
	}
	return map[string]any{
		"type": "message", "id": fmt.Sprintf("msg_fake_%d", r.seq), "status": status, "role": "assistant", "content": content,
	}
}

func (r reply) callItem(i int, final bool) map[string]any {
	args, status := "", "in_progress"
	if final {
		args, status = r.arguments(i), r.itemStatus(i == len(r.turn.ToolCalls)-1)
	}
	return map[string]any{
		"type": "function_call", "id": fmt.Sprintf("fc_fake_%d_%d", r.turnIdx, i), "status": status,
		"call_id": r.toolCallID("call", i), "name": r.turn.ToolCalls[i].Name, "arguments": args,
	}
}

// responsesOutput is the output array of a finished response: reasoning, then text, then calls.
func (r reply) responsesOutput() []any {
	out := []any{}
	if r.hasReasoning() {
		out = append(out, r.reasoningItem())
	}
	if r.turn.Text != "" {
		out = append(out, r.messageItem(r.turn.Text, true))
	}
	for i := range r.turn.ToolCalls {
		out = append(out, r.callItem(i, true))
	}
	return out
}

// capped cuts the turn to the request's max_output_tokens when its output is longer: the usage
// reports the cap, and the last output item, whose text or arguments keep the same share of their
// length as the cap keeps of the output tokens, ends "incomplete". The cut is by length, not by
// tokenizer, as the fake estimates tokens.
func (r reply) capped(maxOutput int) reply {
	out := r.turn.Usage.OutputTokens
	if maxOutput <= 0 || out <= maxOutput {
		return r
	}
	t := r.turn
	t.Usage.OutputTokens = maxOutput
	t.Usage.ReasoningTokens = min(t.Usage.ReasoningTokens, maxOutput)
	if len(t.ToolCalls) == 0 && t.Text != "" {
		// The text is the last item; with calls, the last call's arguments are cut (arguments).
		rs := []rune(t.Text)
		t.Text = string(rs[:len(rs)*maxOutput/out])
	}
	r.turn, r.incomplete = t, true
	r.cutShare = [2]int{maxOutput, out}
	return r
}

// arguments is the arguments string of call i, cut when it is the last item of a capped reply.
func (r reply) arguments(i int) string {
	a := r.turn.ToolCalls[i].argumentsJSON()
	if r.incomplete && i == len(r.turn.ToolCalls)-1 {
		rs := []rune(a)
		return string(rs[:len(rs)*r.cutShare[0]/r.cutShare[1]])
	}
	return a
}

// itemStatus is the status of a finished output item: "incomplete" for the last item of a capped
// reply. last tells whether the item is the last of the output.
func (r reply) itemStatus(last bool) string {
	if r.incomplete && last {
		return "incomplete"
	}
	return "completed"
}

// status is the status of the response.
func (r reply) status() string {
	if r.incomplete {
		return "incomplete"
	}
	return "completed"
}

// responseObject is the Response object. A response in progress has no output and no usage.
func (r reply) responseObject(status string) map[string]any {
	o := map[string]any{
		"id": r.responseID(), "object": "response", "created_at": r.created, "status": status,
		"model": r.model, "output": []any{}, "error": nil, "incomplete_details": nil, "usage": nil,
	}
	if status == "in_progress" {
		return o
	}
	o["output"], o["usage"] = r.responsesOutput(), responsesUsage(r.turn.Usage)
	switch status {
	case "incomplete":
		o["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
	case "failed":
		o["usage"] = nil
	}
	return o
}

// responsesFailed is the terminal event of a stream that fails after it started.
func (r reply) responsesFailed(seq int) sseEvent {
	o := r.responseObject("in_progress")
	o["status"], o["error"] = "failed", map[string]any{"code": "server_error", "message": overloadedMessage}
	return sseEvent{name: "response.failed", data: mustJSON(map[string]any{
		"type": "response.failed", "sequence_number": seq, "response": o,
	})}
}

// responsesEvents renders the turn as the documented event flow: response.created, then per output
// item output_item.added, its deltas and output_item.done, then the terminal event with the usage
// (response.completed, or response.incomplete). It sends no "data: [DONE]": no official source
// says that a Responses stream has one.
func (r reply) responsesEvents(status string) []sseEvent {
	var events []sseEvent
	add := func(name string, data map[string]any) {
		data["type"], data["sequence_number"] = name, len(events)
		events = append(events, sseEvent{name: name, data: mustJSON(data)})
	}

	add("response.created", map[string]any{"response": r.responseObject("in_progress")})
	idx := 0
	if r.hasReasoning() {
		it := r.reasoningItem()
		add("response.output_item.added", map[string]any{"output_index": idx, "item": it})
		add("response.output_item.done", map[string]any{"output_index": idx, "item": it})
		idx++
	}
	if r.turn.Text != "" {
		id := r.messageItem("", false)["id"]
		add("response.output_item.added", map[string]any{"output_index": idx, "item": r.messageItem("", false)})
		part := map[string]any{"type": "output_text", "text": "", "annotations": []any{}}
		add("response.content_part.added", map[string]any{"item_id": id, "output_index": idx, "content_index": 0, "part": part})
		for _, piece := range chunkText(r.turn.Text) {
			if piece != "" {
				add("response.output_text.delta", map[string]any{"item_id": id, "output_index": idx, "content_index": 0, "delta": piece})
			}
		}
		add("response.output_text.done", map[string]any{"item_id": id, "output_index": idx, "content_index": 0, "text": r.turn.Text})
		done := map[string]any{"type": "output_text", "text": r.turn.Text, "annotations": []any{}}
		add("response.content_part.done", map[string]any{"item_id": id, "output_index": idx, "content_index": 0, "part": done})
		add("response.output_item.done", map[string]any{"output_index": idx, "item": r.messageItem(r.turn.Text, true)})
		idx++
	}
	for i := range r.turn.ToolCalls {
		id := r.callItem(i, false)["id"]
		add("response.output_item.added", map[string]any{"output_index": idx, "item": r.callItem(i, false)})
		for _, frag := range splitHalf(r.arguments(i)) {
			add("response.function_call_arguments.delta", map[string]any{"item_id": id, "output_index": idx, "delta": frag})
		}
		add("response.function_call_arguments.done", map[string]any{"item_id": id, "output_index": idx, "arguments": r.arguments(i)})
		add("response.output_item.done", map[string]any{"output_index": idx, "item": r.callItem(i, true)})
		idx++
	}
	terminal := "response." + status
	add(terminal, map[string]any{"response": r.responseObject(status)})
	return events
}

// noteReasoning remembers which reasoning item came with each tool call of the reply, for strict
// mode.
func (s *Server) noteReasoning(rep reply) {
	if !rep.hasReasoning() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reasoningFor == nil {
		s.reasoningFor = map[string]string{}
	}
	for i := range rep.turn.ToolCalls {
		s.reasoningFor[reasoningKey(rep.model, rep.toolCallID("call", i))] = rep.reasoningID()
	}
}

func (s *Server) responses(w http.ResponseWriter, r *http.Request) {
	var req responsesRequest
	body, err := s.readBody(w, r, &req)
	if err != nil {
		writeOpenAIError(w, err)
		return
	}
	if err := s.strictResponsesCheck(body); err != nil {
		s.record(r.URL.Path, r.Header, req.Model, body)
		writeOpenAIError(w, &apiError{kind: errBadRequest, message: err.Error()})
		return
	}
	rep, err := s.plan(r.URL.Path, r.URL.RawQuery, r.Header, req.Model, body, req.conversation())
	if err != nil {
		writeOpenAIError(w, err)
		return
	}
	if !s.hold(r, rep, req.Stream) || !wait(r, rep.faults.Delay) {
		return
	}
	if rep.faults.OverloadedMidStream && !req.Stream {
		writeOpenAIError(w, &apiError{kind: errOverloaded, message: overloadedMessage})
		return
	}
	s.noteReasoning(rep)
	rep = rep.capped(req.MaxOutputTokens)
	status := rep.status()
	if req.Stream {
		events := rep.responsesEvents(status)
		if rep.faults.OverloadedMidStream {
			// The failure replaces the tail; its sequence number follows the events kept.
			kept := max(1, len(events)/2)
			events = append(slices.Clone(events[:kept]), rep.responsesFailed(kept))
		}
		writeSSE(r, w, events, rep.faults, func() bool { return s.holdStream(r, rep) })
		return
	}
	writeBody(w, rep.responseObject(status), rep.faults.Truncate)
}

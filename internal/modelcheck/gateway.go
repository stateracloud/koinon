// SPDX-License-Identifier: Apache-2.0

package modelcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
)

// KeySource yields the gateway key the check's request is sent with. While the org's key is not
// stored yet, its error wraps gateway.ErrKeyNotIssued.
type KeySource interface {
	Key(ctx context.Context, org pgtype.UUID) (string, error)
}

// GatewayError is a reply of the gateway with a status other than 200 OK. Check reads the status
// code: a 401 for a provider that the gateway does not serve yet is not a failure.
type GatewayError struct {
	StatusCode int
	// Status is the status line, for example "401 Unauthorized".
	Status string
	// Body is the start of the reply body.
	Body string
}

func (e *GatewayError) Error() string {
	return fmt.Sprintf("the gateway answered %s: %s", e.Status, e.Body)
}

// GatewayChat sends the check through the gateway, with the org's key, so the request is subject
// to the gateway's model list, its pricing and the spend ledger like any other. It uses the route
// of the model's wire format, as a run does (ADR 0069): Messages (/v1/messages) for an anthropic
// model, Responses (/v1/responses) for a responses model, chat completions (/v1/chat/completions)
// for the rest.
type GatewayChat struct {
	// URL is the gateway's LLM listener, for example http://koinon-gateway.koinon.svc:8080.
	URL  string
	Keys KeySource
	HTTP *http.Client
}

// Complete implements Chat.
func (g GatewayChat) Complete(ctx context.Context, org pgtype.UUID, model string, format modelformat.Format, prompt string) (string, error) {
	key, err := g.Keys.Key(ctx, org)
	if errors.Is(err, gateway.ErrKeyNotIssued) {
		return "", ErrNotReady // the error names a Secret, which is not for the person who asked
	}
	if err != nil {
		return "", err
	}
	// The check sends no sampling parameters (temperature, top_p, ...): it only compares the reply
	// with the line it asked for, and newer models reject them outright (Anthropic answers 400
	// "temperature is deprecated for this model"). Keep the body to what every model accepts.
	path, payload := "/v1/chat/completions", map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": prompt}},
		"max_tokens": 200,
		"stream":     false,
	}
	switch format {
	case modelformat.Anthropic:
		path = "/v1/messages"
	case modelformat.Responses:
		// Stateless, as a run is (ADR 0069, amendment of 2026-12-10); the gateway sets store too.
		// The reasoning of a model that always reasons (gpt-6-astra) counts against max_output_tokens,
		// so the limit leaves room for it before the line. No reasoning setting: a model that does not
		// reason refuses one, and the efforts a reasoning model accepts differ by model. The limit is
		// a cap, not a charge: the ledger counts the tokens used.
		path, payload = "/v1/responses", map[string]any{
			"model":             model,
			"input":             prompt,
			"max_output_tokens": responsesCheckLimit,
			"store":             false,
			"stream":            false,
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(g.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	if format == modelformat.Anthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	client := g.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", &GatewayError{StatusCode: resp.StatusCode, Status: resp.Status, Body: snippet(raw)}
	}
	switch format {
	case modelformat.Anthropic:
		return messagesText(raw)
	case modelformat.Responses:
		return responsesText(raw)
	}
	return completionText(raw)
}

// responsesCheckLimit is the check's max_output_tokens on the Responses route: the line is short, the
// rest is room for reasoning.
const responsesCheckLimit = 4096

// responsesText joins the output_text parts of the message items of a Responses reply. A failed reply
// is an error with its code and message. An incomplete reply with text returns the text, so the
// comparison shows where it was cut; one with no text says why it ended.
func responsesText(raw []byte) (string, error) {
	var out struct {
		Status string `json:"status"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Output []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("the reply is not a Responses reply: %w", err)
	}
	// A failed reply is a failure whatever text it holds: the check names the provider's code and a
	// cut of its message.
	if out.Status == "failed" {
		code, msg := "unknown", ""
		if out.Error != nil {
			if out.Error.Code != "" {
				code = snippet([]byte(out.Error.Code))
			}
			msg = snippet([]byte(out.Error.Message))
		}
		if msg == "" {
			return "", fmt.Errorf("the reply failed (%s)", code)
		}
		return "", fmt.Errorf("the reply failed (%s): %s", code, msg)
	}
	var sb strings.Builder
	n := 0
	for _, item := range out.Output {
		if item.Type != "message" {
			continue
		}
		for _, c := range item.Content {
			if c.Type == "output_text" {
				sb.WriteString(c.Text)
				n++
			}
		}
	}
	if n == 0 && out.Status == "incomplete" {
		reason := "unknown"
		if out.IncompleteDetails != nil && out.IncompleteDetails.Reason != "" {
			reason = out.IncompleteDetails.Reason
		}
		if reason == "max_output_tokens" {
			return "", fmt.Errorf("the reply ended incomplete (max_output_tokens) before any text: "+
				"the model used the check's limit of %d output tokens on reasoning", responsesCheckLimit)
		}
		return "", fmt.Errorf("the reply ended incomplete (%s) with no text content", snippet([]byte(reason)))
	}
	if n == 0 {
		return "", errors.New("the reply has no text content")
	}
	return sb.String(), nil
}

func completionText(raw []byte) (string, error) {
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("the reply is not a chat completion: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", errors.New("the reply has no choices")
	}
	return out.Choices[0].Message.Content, nil
}

// messagesText joins the text blocks of a Messages reply.
func messagesText(raw []byte) (string, error) {
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("the reply is not a Messages reply: %w", err)
	}
	var sb strings.Builder
	n := 0
	for _, c := range out.Content {
		if c.Type == "text" {
			sb.WriteString(c.Text)
			n++
		}
	}
	if n == 0 {
		return "", errors.New("the reply has no text content")
	}
	return sb.String(), nil
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

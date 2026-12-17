// SPDX-License-Identifier: Apache-2.0

// Package passportcheck is the agent passport check of Koinon's own tool servers (ADR 0073 amendment 2026-12-14):
// the GitHub tools, the agent tools (ask_user) and the approval-gated proxy of an org's server. Each serves a
// tools/call or a tools/list only with one valid passport in gateway.PassportHeader, for its own audience, whose
// agent and org are the caller of the agent header, whose scope is the method and, for a tools/call, whose tool is
// the called tool. The other messages of the session carry no passport and pass (D4.2). There is no fallback to the
// agent header alone (D6.2).
package passportcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/project"
)

// MaxBody is the most bytes of a request body the check reads to find the JSON-RPC method. A larger body is
// refused.
const MaxBody = 4 << 20

// Config configures the check of one server.
type Config struct {
	// Verifier checks the passport on the key table (P3.6). Nil refuses every tools/call and tools/list: the
	// install has no issuer.
	Verifier *passport.Verifier
	// Audience gives the server's audience for a request, as koinon-gateway names it. "" refuses.
	Audience func(r *http.Request) string
	// OrgID finds the UUID of the org that the agent header names by its slug.
	OrgID func(ctx context.Context, slug string) (string, error)
	// Log gets one line for each refusal, with its fixed reason. Nil is slog.Default().
	Log *slog.Logger
}

// The fixed reasons of a refusal, besides the reasons of the verifier (passport.Reason).
const (
	ReasonMissing    = "missing"
	ReasonNoVerifier = "no_issuer"
	ReasonNoAudience = "no_audience"
	ReasonNoAgent    = "no_agent_header"
	ReasonAgent      = "agent"
	ReasonOrg        = "org"
	ReasonScope      = "scope"
	ReasonTool       = "tool"
	ReasonBody       = "body"
)

// Handler checks the passport of each tools/call and tools/list before next serves it.
func Handler(cfg Config, next http.Handler) http.Handler {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxBody+1))
		if err != nil || len(body) > MaxBody {
			refuse(w, log, ReasonBody)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		// The check reads the body as the MCP SDK does: one JSON object, keys with their exact names. A body that
		// is anything else (a batch, two values, a key twice) is refused, so the SDK never runs a call that the
		// check read another way.
		method, tool, ok := readCall(body)
		if !ok {
			refuse(w, log, ReasonBody)
			return
		}
		if method != "tools/call" && method != "tools/list" {
			next.ServeHTTP(w, r)
			return
		}
		if reason := cfg.check(r, method, tool); reason != "" {
			refuse(w, log, reason)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// check gives the reason to refuse r, or "".
func (cfg Config) check(r *http.Request, method, tool string) string {
	if cfg.Verifier == nil {
		return ReasonNoVerifier
	}
	vals := r.Header.Values(gateway.PassportHeader)
	if len(vals) != 1 || vals[0] == "" {
		return ReasonMissing
	}
	agent, err := gateway.AgentFromHeader(r.Header)
	if err != nil {
		return ReasonNoAgent
	}
	aud := ""
	if cfg.Audience != nil {
		aud = cfg.Audience(r)
	}
	if aud == "" {
		return ReasonNoAudience
	}
	v, err := cfg.Verifier.WithAudience(aud)
	if err != nil {
		return ReasonNoAudience
	}
	claims, err := v.Verify(r.Context(), vals[0])
	if err != nil {
		if reason := passport.Reason(err); reason != "" {
			return reason
		}
		return "unavailable"
	}
	var top map[string]json.RawMessage
	var k struct {
		Org   string `json:"org"`
		Agent string `json:"agent"`
		Scope string `json:"scope"`
		Tool  string `json:"tool"`
	}
	if json.Unmarshal(claims.Payload, &top) != nil || json.Unmarshal(top[project.Domain], &k) != nil {
		return "malformed"
	}
	switch {
	case k.Agent == "" || k.Agent != agent.Name:
		return ReasonAgent
	case k.Scope != method:
		return ReasonScope
	case method == "tools/call" && k.Tool != tool:
		return ReasonTool
	case method == "tools/list" && k.Tool != "":
		return ReasonTool
	}
	org, err := cfg.OrgID(r.Context(), agent.Org)
	if err != nil || org == "" || k.Org != org {
		return ReasonOrg
	}
	return ""
}

func refuse(w http.ResponseWriter, log *slog.Logger, reason string) {
	// The fixed reason only: never the passport.
	log.Info("refused an MCP request: agent passport", "reason", reason)
	http.Error(w, "refused: agent passport: "+reason, http.StatusForbidden)
}

// readCall reads the method and, for a tools/call, the tool name of one JSON-RPC message. It is false for a body that
// is not exactly one JSON object, or that has a key twice at the top level or in params.
func readCall(body []byte) (method, tool string, ok bool) {
	top, ok := object(body)
	if !ok {
		return "", "", false
	}
	if raw, found := top["method"]; found && json.Unmarshal(raw, &method) != nil {
		return "", "", false
	}
	if raw, found := top["params"]; found && method == "tools/call" {
		params, ok := object(raw)
		if !ok {
			return "", "", false
		}
		if raw, found := params["name"]; found && json.Unmarshal(raw, &tool) != nil {
			return "", "", false
		}
	}
	return method, tool, true
}

// object reads raw as exactly one JSON object with no key twice, keyed by the exact key names.
func object(raw []byte) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		key, isKey := t.(string)
		if err != nil || !isKey {
			return nil, false
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, false
		}
		if _, dup := out[key]; dup {
			return nil, false
		}
		out[key] = v
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return out, true
}

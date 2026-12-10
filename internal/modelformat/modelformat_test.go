// SPDX-License-Identifier: Apache-2.0

package modelformat_test

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stateracloud/koinon/internal/modelformat"
)

func TestDefault(t *testing.T) {
	cases := []struct {
		provider, model string
		want            modelformat.Format
	}{
		{"openai", "gpt-5", modelformat.OpenAI},
		{"openai", "claude-sonnet-4", modelformat.OpenAI}, // not offered: the provider's first format
		{"ollama", "qwen3:8b", modelformat.OpenAI},
		{"anthropic", "claude-haiku-4-5", modelformat.Anthropic},
		{"anthropic", "anything", modelformat.Anthropic}, // the only format offered
		{"openrouter", "deepseek/deepseek-v4", modelformat.OpenAI},
		{"openrouter", "openai/gpt-5", modelformat.OpenAI},
		{"openrouter", "anthropic/claude-sonnet-4", modelformat.Anthropic}, // the live Messages check passed (old issue 242)
		{"openrouter", "claude-sonnet-4", modelformat.Anthropic},
		{"ollama", "claude-sonnet-4", modelformat.OpenAI},
		{"custom-vendor", "Claude-Opus", modelformat.OpenAI},
	}
	for _, c := range cases {
		if got := modelformat.Default(c.provider, c.model); got != c.want {
			t.Errorf("Default(%s, %s) = %s, want %s", c.provider, c.model, got, c.want)
		}
	}
}

func TestPreferredIgnoresWhatIsOffered(t *testing.T) {
	if got := modelformat.Preferred("openai", "claude-sonnet-4"); got != modelformat.Anthropic {
		t.Errorf("Preferred = %s, want anthropic", got)
	}
	if got := modelformat.Preferred("openrouter", "anthropic/claude-sonnet-4"); got != modelformat.Anthropic {
		t.Errorf("Preferred = %s, want anthropic (the OpenRouter pin is gone, old issue 242)", got)
	}
	if got := modelformat.Preferred("x", "anthropic/claude-sonnet-4"); got != modelformat.Anthropic {
		t.Errorf("Preferred = %s, want anthropic", got)
	}
}

// OpenAI reasoning models from GPT-5.4 on call tools only on the Responses API (#1767), so on the openai
// type they prefer the responses format. The rows match the name only on that type: OpenRouter and
// other types keep their names on chat completions.
func TestPreferredResponsesOnOpenAI(t *testing.T) {
	responses := []string{
		"gpt-5.4", "gpt-5.4-mini", "gpt-5.5", "gpt-6-astra", "gpt-6-astra-2026-08-01", "gpt-6-luna", "gpt-6.1-sol", "GPT-6.1-Sol",
	}
	for _, m := range responses {
		if got := modelformat.Preferred("openai", m); got != modelformat.Responses {
			t.Errorf("Preferred(openai, %s) = %s, want responses", m, got)
		}
	}
	chat := [][2]string{
		{"openai", "gpt-5"},
		{"openai", "gpt-5.3"},
		{"openai", "gpt-4o"},
		{"openai", "o3"},
		{"openrouter", "openai/gpt-6-astra"},
		{"openrouter", "gpt-6-luna"},
		{"ollama", "gpt-6-luna"},
		{"custom-vendor", "gpt-5.5"},
	}
	for _, c := range chat {
		if got := modelformat.Preferred(c[0], c[1]); got != modelformat.OpenAI {
			t.Errorf("Preferred(%s, %s) = %s, want openai", c[0], c[1], got)
		}
	}
}

// The openai type does not offer responses until the gateway and the harness serve it (#1826), so the
// preference changes no default and no admin can choose the format yet.
func TestResponsesIsNotOfferedYet(t *testing.T) {
	if modelformat.Known(modelformat.Responses) {
		t.Fatal("responses is known; this spec and the pending list of the migration spec go with #1826")
	}
	for _, m := range []string{"gpt-6-luna", "gpt-5.4", "gpt-6-astra"} {
		if got := modelformat.Default("openai", m); got != modelformat.OpenAI {
			t.Errorf("Default(openai, %s) = %s, want openai", m, got)
		}
	}
	if err := modelformat.Validate("openai", modelformat.Responses); err == nil {
		t.Error("Validate(openai, responses) = nil, want a refusal")
	}
}

func TestValidate(t *testing.T) {
	ok := [][2]string{{"anthropic", "anthropic"}, {"openrouter", "openai"}, {"openrouter", "anthropic"}, {"openai", "openai"}}
	for _, c := range ok {
		if err := modelformat.Validate(c[0], modelformat.Format(c[1])); err != nil {
			t.Errorf("Validate(%s, %s): %v", c[0], c[1], err)
		}
	}
	bad := map[[2]string]string{
		{"openai", "anthropic"}:    "does not offer",
		{"anthropic", "openai"}:    "does not offer",
		{"openrouter", "gemini"}:   "unknown model format",
		{"openrouter", ""}:         "unknown model format",
		{"ollama", "anthropic"}:    "offers openai",
		{"anthropic", "Anthropic"}: "unknown model format",
	}
	for c, want := range bad {
		err := modelformat.Validate(c[0], modelformat.Format(c[1]))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate(%s, %q) = %v, want an error containing %q", c[0], c[1], err, want)
		}
	}
}

func TestResolve(t *testing.T) {
	f, over, err := modelformat.Resolve("openrouter", "anthropic/claude-sonnet-4", "")
	if err != nil || over || f != modelformat.Anthropic {
		t.Errorf("default: %s %v %v", f, over, err)
	}
	f, over, err = modelformat.Resolve("openrouter", "anthropic/claude-sonnet-4", "openai")
	if err != nil || !over || f != modelformat.OpenAI {
		t.Errorf("override: %s %v %v", f, over, err)
	}
	if _, _, err = modelformat.Resolve("openai", "gpt-5", "anthropic"); err == nil {
		t.Error("an override the provider does not offer was accepted")
	}
}

// OpenAI: "Chat Completions does not support function calling with GPT-6 Astra or GPT-6.1 Sol" (#309).
// Every Koinon agent has tools, so the openai type, which Koinon serves only as chat completions,
// refuses them. OpenRouter and other types reach the model through their own API and are not refused.
func TestValidateModelRefusesResponsesOnlyModelsOnOpenAI(t *testing.T) {
	refused := []string{
		"gpt-6-astra", "gpt-6.1-sol", "gpt-6-astra-2026-08-01", "gpt-6.1-sol-2026-11-20", "GPT-6-Astra",
	}
	for _, m := range refused {
		err := modelformat.ValidateModel("openai", m)
		if err == nil {
			t.Errorf("ValidateModel(openai, %s) = nil, want a refusal", m)
			continue
		}
		for _, want := range []string{"calls tools only on OpenAI's Responses API", "serves a provider of type openai only as chat completions"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("ValidateModel(openai, %s) = %q, want it to contain %q", m, err, want)
			}
		}
	}
	allowed := [][2]string{
		{"openai", "gpt-6-luna"},
		{"openai", "gpt-6-astra-mini"},     // not a dated variant: another model
		{"openai", "gpt-6-astra-20260801"}, // not the dated form OpenAI uses
		{"openai", "gpt-5"},
		{"openrouter", "openai/gpt-6-astra"},
		{"openrouter", "openai/gpt-6.1-sol"},
		{"openrouter", "gpt-6-astra"},
		{"ollama", "gpt-6-astra"},
		{"anthropic", "gpt-6-astra"},
		{"custom-vendor", "gpt-6.1-sol"},
	}
	for _, c := range allowed {
		if err := modelformat.ValidateModel(c[0], c[1]); err != nil {
			t.Errorf("ValidateModel(%s, %s) = %v, want nil", c[0], c[1], err)
		}
	}
}

// Every provider type's offered formats must be known, so a format cannot be offered half way. A
// preference may name a format that is not known yet (responses until #1826): Default falls back to
// what the provider offers.
func TestTableIsConsistent(t *testing.T) {
	for _, f := range modelformat.All() {
		if !modelformat.Known(f) || modelformat.Label(f) == string(f) {
			t.Errorf("format %s has no label", f)
		}
	}
	for _, p := range []string{"anthropic", "openrouter", "openai", "unlisted"} {
		offered := modelformat.Offered(p)
		if len(offered) == 0 {
			t.Fatalf("%s offers nothing", p)
		}
		for _, f := range offered {
			if !modelformat.Known(f) {
				t.Errorf("%s offers the unknown format %s", p, f)
			}
		}
		// The slice is a copy: changing it must not change the table.
		offered[0] = "mutated"
		if modelformat.Offered(p)[0] == "mutated" {
			t.Errorf("Offered(%s) leaks its table", p)
		}
	}
	// ValidateModel lowercases the name, not the row, so a row must be lowercase to match. A row stands
	// only while its provider type offers no Responses format: once one is offered, the row must go.
	for _, r := range modelformat.UnservableRows() {
		if r[1] != strings.ToLower(r[1]) {
			t.Errorf("unservables row %s %s is not lowercase", r[0], r[1])
		}
		if modelformat.ValidateModel(r[0], r[1]) == nil {
			t.Errorf("unservables row %s %s refuses nothing", r[0], r[1])
		}
		for _, f := range modelformat.Offered(r[0]) {
			if strings.Contains(strings.ToLower(string(f)+" "+modelformat.Label(f)), "responses") {
				t.Errorf("unservables row %s %s: the type offers the Responses format %s; remove the row", r[0], r[1], f)
			}
		}
	}
}

func TestWorkspaceIDMatchesMigration(t *testing.T) {
	sql, err := os.ReadFile("../db/migrations/00031_model_formats.sql")
	if err != nil {
		t.Fatal(err)
	}
	want := "CHECK (anthropic_workspace_id ~ '" + modelformat.WorkspaceIDPattern + "' AND length(anthropic_workspace_id) <= " + strconv.Itoa(modelformat.MaxWorkspaceIDLength) + ")"
	if !strings.Contains(string(sql), want) {
		t.Errorf("migration 00031 does not contain %q", want)
	}
	for id, ok := range map[string]bool{
		"wrkspc_01Abc": true, "wrkspc_": false, "ws_01": false, "wrkspc_01\r\nx: y": false, "wrkspc_01 ": false,
		"wrkspc_" + strings.Repeat("a", modelformat.MaxWorkspaceIDLength-7): true,
		"wrkspc_" + strings.Repeat("a", modelformat.MaxWorkspaceIDLength-6): false,
	} {
		if got := modelformat.ValidWorkspaceID(id); got != ok {
			t.Errorf("ValidWorkspaceID(%q) = %v, want %v", id, got, ok)
		}
	}
}

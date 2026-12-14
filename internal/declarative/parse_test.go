// SPDX-License-Identifier: Apache-2.0

package declarative_test

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/stateracloud/koinon/internal/declarative"
	"github.com/stateracloud/koinon/internal/faketls"
)

func providerSecret(provider, workspace, models string) *corev1.Secret {
	data := map[string][]byte{
		"name": []byte("p"), "provider": []byte(provider), "url": []byte("https://api.example.com/v1"),
		"models": []byte(models),
	}
	if workspace != "" {
		data["anthropicWorkspaceId"] = []byte(workspace)
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "p"}, Data: data}
}

// TestParseProviderFormats covers the per-model format and the workspace ID (ADR 0069), validated
// by the same rules as the API.
func TestParseProviderFormats(t *testing.T) {
	d, err := declarative.ParseProvider(providerSecret("openrouter", "", "- name: anthropic/claude-a\n  format: anthropic\n- name: plain\n"), "v")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Models) != 2 || d.Models[0].Format != "anthropic" || d.Models[1].Format != "" {
		t.Errorf("models = %+v", d.Models)
	}
	// The openai type offers Responses (#1826), the default of the models that prefer it.
	d, err = declarative.ParseProvider(providerSecret("openai", "", "- name: gpt-6-astra\n- name: gpt-4o\n  format: responses\n"), "v")
	if err != nil || len(d.Models) != 2 || d.Models[1].Format != "responses" {
		t.Errorf("responses on openai: %+v, %v", d.Models, err)
	}
	d, err = declarative.ParseProvider(providerSecret("anthropic", "wrkspc_01Ab", "- name: claude-haiku-4-5\n"), "v")
	if err != nil || d.AnthropicWorkspaceID != "wrkspc_01Ab" {
		t.Errorf("workspace: %q, %v", d.AnthropicWorkspaceID, err)
	}

	bad := []struct {
		name, want string
		sec        *corev1.Secret
	}{
		{"a format the provider does not offer", "does not offer", providerSecret("openai", "", "- name: gpt\n  format: anthropic\n")},
		{"an unknown format", "unknown model format", providerSecret("openrouter", "", "- name: m\n  format: gemini\n")},
		{"the Responses format on a type that does not offer it", "does not offer", providerSecret("openrouter", "", "- name: openai/gpt-6-astra\n  format: responses\n")},
		{"a workspace ID on another type", "anthropic providers only", providerSecret("openai", "wrkspc_01", "")},
		{"a malformed workspace ID", "wrkspc_", providerSecret("anthropic", "ws-1", "")},
	}
	for _, c := range bad {
		if _, err := declarative.ParseProvider(c.sec, "v"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to contain %q", c.name, err, c.want)
		}
	}
}

// TestParseProviderCostKey covers the optional cost API key and scope, validated by the rules of the
// API, with errors that never quote a value.
func TestParseProviderCostKey(t *testing.T) {
	const key = "koinon_test_not-a-real-admin-key"
	with := func(provider, url, costKey, scope string) *corev1.Secret {
		sec := providerSecret(provider, "", "")
		sec.Data["url"] = []byte(url)
		if costKey != "" {
			sec.Data["costApiKey"] = []byte(costKey + "\n")
		}
		if scope != "" {
			sec.Data["costScope"] = []byte(scope)
		}
		return sec
	}
	d, err := declarative.ParseProvider(with("anthropic", "https://api.anthropic.com", key, "wrkspc_01Ab"), "v")
	if err != nil || d.CostAPIKey != key || d.CostScope != "wrkspc_01Ab" {
		t.Errorf("anthropic: %+v, %v", d, err)
	}
	d, err = declarative.ParseProvider(with("openai", "https://api.openai.com/v1", key, "proj_abc"), "v")
	if err != nil || d.CostAPIKey != key || d.CostScope != "proj_abc" {
		t.Errorf("openai: %+v, %v", d, err)
	}
	d, err = declarative.ParseProvider(with("anthropic", "https://api.anthropic.com", "", ""), "v")
	if err != nil || d.CostAPIKey != "" || d.CostScope != "" {
		t.Errorf("none: %+v, %v", d, err)
	}
	for name, sec := range map[string]*corev1.Secret{
		"key without a scope":        with("anthropic", "https://api.anthropic.com", key, ""),
		"scope without a key":        with("anthropic", "https://api.anthropic.com", "", "wrkspc_01Ab"),
		"a scope of the wrong kind":  with("anthropic", "https://api.anthropic.com", key, "proj_abc"),
		"a type without a cost API":  with("openrouter", "https://openrouter.ai/api/v1", key, "proj_abc"),
		"not the provider's own API": with("anthropic", "https://proxy.example.com", key, "wrkspc_01Ab"),
	} {
		_, err := declarative.ParseProvider(sec, "v")
		if err == nil {
			t.Errorf("%s: parsed", name)
		} else if strings.Contains(err.Error(), key) {
			t.Errorf("%s: the error quotes the key: %v", name, err)
		}
	}
}

// TestParseDisabled covers the optional disabled key of all three Secret types (ADR 0110 decision 5).
func TestParseDisabled(t *testing.T) {
	for _, c := range []struct {
		value string
		want  bool
		bad   bool
	}{{"", false, false}, {"false", false, false}, {"true", true, false}, {" true\n", true, false}, {"yes", false, true}, {"True", false, true}} {
		sec := &corev1.Secret{Data: map[string][]byte{declarative.KeyDisabled: []byte(c.value)}}
		got, err := declarative.ParseDisabled(sec)
		if (err != nil) != c.bad || got != c.want {
			t.Errorf("%q: got %v, %v; want %v, bad=%v", c.value, got, err, c.want, c.bad)
		}
	}

	prov := providerSecret("openai", "", "- name: gpt\n")
	prov.Data[declarative.KeyDisabled] = []byte("maybe")
	if _, err := declarative.ParseProvider(prov, "v"); err == nil || !strings.Contains(err.Error(), "disabled must be true or false") {
		t.Errorf("provider: %v", err)
	}
	mcp := &corev1.Secret{Data: map[string][]byte{"name": []byte("wiki"), "url": []byte("https://mcp.example.com/mcp"), declarative.KeyDisabled: []byte("maybe")}}
	if _, err := declarative.ParseMCPServer(mcp, "v"); err == nil || !strings.Contains(err.Error(), "disabled must be true or false") {
		t.Errorf("mcp server: %v", err)
	}
	mcp.Data[declarative.KeyDisabled] = []byte("true")
	if _, err := declarative.ParseMCPServer(mcp, "v"); err != nil {
		t.Errorf("mcp server disabled: true: %v", err)
	}
	conn := &corev1.Secret{Data: map[string][]byte{"name": []byte("c"), "connector": []byte("gitea"), declarative.KeyDisabled: []byte("maybe")}}
	if _, err := declarative.ParseConnection(conn, "v"); err == nil || !strings.Contains(err.Error(), "disabled must be true or false") {
		t.Errorf("connection: %v", err)
	}
}

// TestParseMCPServerShortCredential covers the length check of the credential key: a held plan parses only,
// so the parse must refuse a value that apply refuses (#1221).
func TestParseMCPServerShortCredential(t *testing.T) {
	sec := func(cred string) *corev1.Secret {
		return &corev1.Secret{Data: map[string][]byte{"name": []byte("wiki"), "url": []byte("https://mcp.example.com/mcp"), declarative.KeyCredential: []byte(cred)}}
	}
	if _, err := declarative.ParseMCPServer(sec("fake-07"), "v"); err == nil || !strings.Contains(err.Error(), declarative.KeyCredential) {
		t.Errorf("7 bytes: want an error naming %s, got %v", declarative.KeyCredential, err)
	}
	if _, err := declarative.ParseMCPServer(sec("fake-008"), "v"); err != nil {
		t.Errorf("8 bytes: %v", err)
	}

	// OnlyShortCredential tells a Secret whose only fault is the short value apart: its disabled key still applies.
	_, err := declarative.ParseMCPServer(sec("fake-07"), "v")
	if !declarative.OnlyShortCredential(err) {
		t.Errorf("7 bytes alone: OnlyShortCredential = false for %v", err)
	}
	if declarative.OnlyShortCredential(nil) {
		t.Error("nil: OnlyShortCredential = true")
	}
	both := sec("fake-07")
	both.Data["url"] = []byte("http://mcp.example.com/mcp")
	both.Data[declarative.KeyCABundle] = []byte("not a PEM bundle")
	if _, err := declarative.ParseMCPServer(both, "v"); err == nil || declarative.OnlyShortCredential(err) {
		t.Errorf("7 bytes and a CA bundle on http: want another fault too, got %v", err)
	}
	both = sec("fake-07")
	both.Data[declarative.KeyInsecureSkipVerify] = []byte("maybe")
	if _, err := declarative.ParseMCPServer(both, "v"); err == nil || declarative.OnlyShortCredential(err) {
		t.Errorf("7 bytes and a bad insecureSkipVerify: want another fault too, got %v", err)
	}
}

// TestParseMCPServerCABundle covers the optional caBundle key of an mcp-server Secret (#278).
func TestParseMCPServerCABundle(t *testing.T) {
	set, err := faketls.Make("koinon test CA", []string{"mcp.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	sec := func(url, bundle string) *corev1.Secret {
		return &corev1.Secret{Data: map[string][]byte{"name": []byte("wiki"), "url": []byte(url), declarative.KeyCABundle: []byte(bundle)}}
	}
	d, err := declarative.ParseMCPServer(sec("https://mcp.example.com/mcp", string(set.CA)), "v")
	if err != nil || d.CABundle != strings.TrimSpace(string(set.CA)) {
		t.Fatalf("a valid bundle: %v %q", err, d.CABundle)
	}
	for name, s := range map[string]*corev1.Secret{
		"http url":    sec("http://mcp.example.com/mcp", string(set.CA)),
		"not PEM":     sec("https://mcp.example.com/mcp", "not a certificate"),
		"a key block": sec("https://mcp.example.com/mcp", "-----BEGIN EC PRIVATE KEY-----\nAAAA\n-----END EC PRIVATE KEY-----"),
	} {
		if _, err := declarative.ParseMCPServer(s, "v"); err == nil || !strings.Contains(err.Error(), declarative.KeyCABundle) {
			t.Errorf("%s: want an error naming %s, got %v", name, declarative.KeyCABundle, err)
		}
	}
}

// TestParseMCPServerInsecureSkipVerify covers the optional insecureSkipVerify key of an mcp-server Secret (#278).
func TestParseMCPServerInsecureSkipVerify(t *testing.T) {
	set, err := faketls.Make("koinon test CA", []string{"mcp.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	sec := func(url, insecure, bundle string) *corev1.Secret {
		data := map[string][]byte{"name": []byte("wiki"), "url": []byte(url)}
		if insecure != "" {
			data[declarative.KeyInsecureSkipVerify] = []byte(insecure)
		}
		if bundle != "" {
			data[declarative.KeyCABundle] = []byte(bundle)
		}
		return &corev1.Secret{Data: data}
	}
	d, err := declarative.ParseMCPServer(sec("https://mcp.example.com/mcp", "true", ""), "v")
	if err != nil || !d.InsecureSkipVerify {
		t.Fatalf("true on https: %v %v", err, d.InsecureSkipVerify)
	}
	for _, v := range []string{"", "false"} {
		d, err = declarative.ParseMCPServer(sec("https://mcp.example.com/mcp", v, ""), "v")
		if err != nil || d.InsecureSkipVerify {
			t.Fatalf("%q: want verification on, got %v %v", v, err, d.InsecureSkipVerify)
		}
	}
	for name, s := range map[string]*corev1.Secret{
		"http url":      sec("http://mcp.example.com/mcp", "true", ""),
		"not a boolean": sec("https://mcp.example.com/mcp", "yes", ""),
		"with a CA":     sec("https://mcp.example.com/mcp", "true", string(set.CA)),
	} {
		if _, err := declarative.ParseMCPServer(s, "v"); err == nil || !strings.Contains(err.Error(), declarative.KeyInsecureSkipVerify) {
			t.Errorf("%s: want an error naming %s, got %v", name, declarative.KeyInsecureSkipVerify, err)
		}
	}
}

// TestParseMCPServerShowUnreviewedTools covers the optional showUnreviewedTools key of an mcp-server
// Secret (#1333, ADR 0125 decision 4): "true" turns it on; absent or "false" leaves new tools hidden.
func TestParseMCPServerShowUnreviewedTools(t *testing.T) {
	sec := func(v string, set bool) *corev1.Secret {
		data := map[string][]byte{"name": []byte("wiki"), "url": []byte("https://mcp.example.com/mcp")}
		if set {
			data["showUnreviewedTools"] = []byte(v)
		}
		return &corev1.Secret{Data: data}
	}
	d, err := declarative.ParseMCPServer(sec("true", true), "v")
	if err != nil || !d.ShowUnreviewedTools {
		t.Fatalf("true: want on, got %v %v", err, d.ShowUnreviewedTools)
	}
	for _, s := range []*corev1.Secret{sec("", false), sec("false", true), sec(" false\n", true)} {
		if d, err := declarative.ParseMCPServer(s, "v"); err != nil || d.ShowUnreviewedTools {
			t.Fatalf("%q: want off, got %v %v", s.Data["showUnreviewedTools"], err, d.ShowUnreviewedTools)
		}
	}
	if _, err := declarative.ParseMCPServer(sec("yes", true), "v"); err == nil || !strings.Contains(err.Error(), "showUnreviewedTools must be true or false") {
		t.Errorf("yes: want an error naming showUnreviewedTools, got %v", err)
	}
}

// TestParseConnectionMCPHosts covers the optional mcpHosts key of a connection Secret (#644): the extra
// MCP hosts of the declared connection, one per line or comma-separated, checked by the rules of the
// API (connectors.ParseMCPHost, at most 20).
func TestParseConnectionMCPHosts(t *testing.T) {
	sec := func(hosts string, set bool) *corev1.Secret {
		data := map[string][]byte{
			"name": []byte("forge"), "connector": []byte("gitea"), "baseUrl": []byte("https://git.example.com"),
			"readToken": []byte("koinon_test_not-a-real-read-token"), "writeToken": []byte("koinon_test_not-a-real-write-token"),
		}
		if set {
			data["mcpHosts"] = []byte(hosts)
		}
		return &corev1.Secret{Data: data}
	}
	d, err := declarative.ParseConnection(sec(" Zeta-MCP.Example.com. \nalpha-mcp, zeta-mcp.example.com,\n", true), "v")
	if err != nil {
		t.Fatalf("valid list: %v", err)
	}
	if got := strings.Join(d.MCPHosts, " "); got != "alpha-mcp zeta-mcp.example.com" {
		t.Errorf("want the hosts lower-case, sorted and once each, got %q", got)
	}
	for _, v := range []string{"a.example.com, ,b.example.com", "a.example.com\n  \nb.example.com\n\t,"} {
		d, err := declarative.ParseConnection(sec(v, true), "v")
		if got := strings.Join(d.MCPHosts, " "); err != nil || got != "a.example.com b.example.com" {
			t.Errorf("%q: want blank entries skipped, got %q %v", v, got, err)
		}
	}
	for _, s := range []*corev1.Secret{sec("", false), sec(" \n", true), sec(" , \n\t", true)} {
		d, err := declarative.ParseConnection(s, "v")
		if err != nil || d.MCPHosts == nil || len(d.MCPHosts) != 0 {
			t.Errorf("%q: want an empty list, got %v %v", s.Data["mcpHosts"], d.MCPHosts, err)
		}
	}
	many := make([]string, 21)
	for i := range many {
		many[i] = "mcp-" + string(rune('a'+i)) + ".example.com"
	}
	for name, v := range map[string]string{
		"a port": "mcp.example.com:8443", "a URL": "https://mcp.example.com/mcp", "a wildcard": "*.example.com",
		"an IP address": "10.0.0.5", "a number name": "127.1", "an xn-- label": "xn--80ak6aa92e.com", "a non-ASCII name": "mcp.exämple.com",
		"21 hosts": strings.Join(many, ","),
	} {
		if _, err := declarative.ParseConnection(sec(v, true), "v"); err == nil || !strings.Contains(err.Error(), "mcpHosts") {
			t.Errorf("%s: want an error naming mcpHosts, got %v", name, err)
		}
	}
}

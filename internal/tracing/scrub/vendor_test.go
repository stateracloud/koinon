// SPDX-License-Identifier: Apache-2.0

package scrub_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/stateracloud/koinon/internal/tracing/scrub"
	"github.com/stateracloud/koinon/internal/tracing/scrub/gitleaksrules"
)

// vendorShapeRules is the rule set of the MCP path's vendor shape check at the pinned gitleaks version (ADR 0091,
// amendment 2026-12-13). A bump that changes it fails TestVendorShapeRules: review the change, then update the
// list.
var vendorShapeRules = []string{
	"1password-secret-key", "adobe-client-secret", "age-secret-key", "airtable-personnal-access-token",
	"alibaba-access-key-id", "anthropic-admin-api-key", "anthropic-api-key", "artifactory-api-key",
	"aws-access-token", "aws-amazon-bedrock-api-key-long-lived", "clojars-api-token", "cloudflare-origin-ca-key",
	"databricks-api-token", "digitalocean-access-token", "digitalocean-pat", "digitalocean-refresh-token",
	"doppler-api-token", "duffel-api-token", "dynatrace-api-token", "easypost-api-token", "easypost-test-api-token",
	"flutterwave-encryption-key", "flutterwave-public-key", "flutterwave-secret-key", "frameio-api-token",
	"gcp-api-key", "github-app-token", "github-fine-grained-pat", "github-oauth", "github-pat",
	"github-refresh-token", "gitlab-cicd-job-token", "gitlab-deploy-token", "gitlab-feature-flag-client-token",
	"gitlab-feed-token", "gitlab-incoming-mail-token", "gitlab-kubernetes-agent-token", "gitlab-oauth-app-secret",
	"gitlab-pat", "gitlab-pat-routable", "gitlab-ptt", "gitlab-rrt", "gitlab-runner-authentication-token",
	"gitlab-runner-authentication-token-routable", "gitlab-scim-token", "gitlab-session-cookie",
	"grafana-cloud-api-token", "grafana-service-account-token", "harness-api-key", "heroku-api-key-v2",
	"huggingface-access-token", "infracost-api-token", "intra42-client-secret",
	"linear-api-key", "notion-api-token", "npm-access-token", "openai-api-key", "openshift-user-token",
	"perplexity-api-key", "planetscale-api-token", "planetscale-oauth-token", "planetscale-password",
	"postman-api-token", "prefect-api-token", "pulumi-api-token", "pypi-upload-token", "readme-api-token",
	"rubygems-api-token", "scalingo-api-token", "sendgrid-api-token", "sendinblue-api-token", "sentry-org-token",
	"sentry-user-token", "settlemint-application-access-token", "settlemint-personal-access-token",
	"settlemint-service-access-token", "shippo-api-token", "shopify-access-token", "shopify-custom-access-token",
	"shopify-private-app-access-token", "shopify-shared-secret", "slack-config-access-token",
	"slack-config-refresh-token", "slack-legacy-bot-token", "slack-user-token", "square-access-token",
	"vault-batch-token",
}

// TestVendorShapeRules: the check holds exactly the rules whose whole expression is a literal vendor prefix and a
// body of a fixed or bounded length, without the generic rule, the rules that keep their entropy floor and the
// rules with a weak prefix.
func TestVendorShapeRules(t *testing.T) {
	set, err := gitleaksrules.Load()
	if err != nil {
		t.Fatal(err)
	}
	got := scrub.VendorShapeRules()
	if !slices.Equal(got, vendorShapeRules) {
		t.Errorf("the vendor shape rules of gitleaks %s changed:\n got %q\nwant %q", set.Version, got, vendorShapeRules)
	}
	// One rule of each kind the criterion leaves out: the generic rule, a key name before the key, a keyword
	// before the key, a body of open length, a prefix that needs the entropy floor, and the weak prefixes.
	for _, id := range []string{
		"generic-api-key", "freemius-secret-key", "lob-api-key", "slack-bot-token", "artifactory-reference-token",
		"octopus-deploy-api-key", "clickhouse-cloud-api-secret-key", "grafana-api-key", "huggingface-organization-api-token",
	} {
		if slices.Contains(got, id) {
			t.Errorf("%s: in the vendor shape check", id)
		}
	}
	in, maxLen := 0, 0
	for _, r := range set.Rules {
		sh, shaped := r.VendorShape()
		_, generic := scrub.GitleaksExcluded()[r.ID]
		_, floor := scrub.GitleaksKeepFloor()[r.ID]
		_, weak := scrub.VendorWeakPrefix()[r.ID]
		want := shaped && !generic && !floor && !weak
		if want != slices.Contains(got, r.ID) {
			t.Errorf("%s: in the check %v, want %v", r.ID, !want, want)
		}
		if want {
			in++
			maxLen = max(maxLen, sh.SecretMax)
			// The gateway looks for keywords in the JSON form of a result (HasVendorKeyword) before it reads
			// the result apart: a keyword must read the same in JSON as in the decoded text.
			for _, k := range r.Keywords {
				if strings.ContainsAny(k, "\"\\<>&") || strings.ContainsFunc(k, func(c rune) bool { return c < ' ' || c > '~' }) {
					t.Errorf("%s: keyword %q has a character that JSON escapes", r.ID, k)
				}
			}
		}
	}
	for id := range scrub.VendorWeakPrefix() {
		if !slices.ContainsFunc(set.Rules, func(r gitleaksrules.Rule) bool { _, ok := r.VendorShape(); return r.ID == id && ok }) {
			t.Errorf("%s: listed as a weak prefix, but no vendor shape rule of gitleaks %s", id, set.Version)
		}
	}
	if in != len(got) || scrub.VendorShapeMaxLen() != maxLen {
		t.Errorf("%d rules of %d, longest key %d; the check has %d, longest %d", in, len(set.Rules), maxLen, len(got), scrub.VendorShapeMaxLen())
	}
	if full := scrub.VendorFullScanRules(); len(full) > 0 {
		t.Errorf("rules that scan the whole text: %q", full)
	}
	t.Logf("gitleaks %s: %d rules in the vendor shape check, %d out; longest key %d bytes", set.Version, in, len(set.Rules)-in, maxLen)
}

func findShape(t *testing.T, in string) string {
	t.Helper()
	id, ok := scrub.FindVendorShape(in)
	if !ok {
		t.Fatalf("%.40q: over the budget", in)
	}
	return id
}

func maskShapes(t *testing.T, in string) string {
	t.Helper()
	out, ok := scrub.MaskVendorShapes(in)
	if !ok {
		t.Fatalf("%.40q: over the budget", in)
	}
	return out
}

// Every rule of the check finds and masks its own generated sample, also below the rule's entropy floor.
func TestVendorShapeSamples(t *testing.T) {
	samples := generatedSamples(t)
	for _, id := range scrub.VendorShapeRules() {
		sm := samples[id]
		if sm.text == "" {
			t.Errorf("%s: no generated sample", id)
			continue
		}
		if findShape(t, sm.text) == "" {
			t.Errorf("%s: the check does not find its own sample", id)
		}
		if out := maskShapes(t, sm.text); !strings.Contains(out, "[redacted:api-key]") {
			t.Errorf("%s: sample not masked: %q", id, out)
		}
	}
	// Low-entropy keys of a vendor shape: under the gitleaks floor, still a key.
	for _, key := range []string{"ghp_" + strings.Repeat("ab", 18), "glpat-" + strings.Repeat("x", 20), "npm_" + strings.Repeat("a", 36)} {
		if findShape(t, "k="+key+"\n") == "" {
			t.Errorf("%.6s...: not found", key)
		}
		if got := maskShapes(t, `{"k":"`+key+`"}`); got != `{"k":"[redacted:api-key]"}` {
			t.Errorf("%.6s...: masked as %q", key, got)
		}
	}
}

// The prefix tries find what a scan of the whole text with each rule finds: every sample at the start and the
// end of a text, after a word character, twice in a row, inside another rule's prefix and near the ends of the
// longest match.
func TestVendorShapeTriesMatchAFullScan(t *testing.T) {
	samples := generatedSamples(t)
	for _, id := range scrub.VendorShapeRules() {
		key := samples[id].text
		for _, in := range []string{
			key,
			"x " + key,
			key + " x",
			"x" + key + " ",
			key + key,
			key + " " + key + "\n",
			key + "\\" + key,
			"ghp_" + key + "'",
			"say \"" + key + "\" and " + strings.Repeat("y", 1300),
			strings.Repeat("y", 1300) + " " + key[:len(key)/2],
		} {
			if got, want := maskShapes(t, in), scrub.VendorFullScan(in); got != want {
				t.Errorf("%s: %.60q masked as %.80q, a full scan gives %.80q", id, in, got, want)
			}
		}
	}
}

// A text that needs more tries than the budget is not checked: the caller fails closed.
func TestVendorShapeBudget(t *testing.T) {
	// A text of vendor prefixes and nothing else: each try reads up to the longest match of its rule.
	dense := strings.Repeat("glpat- ", 1<<16)
	if _, ok := scrub.FindVendorShape(dense); ok {
		t.Errorf("%d bytes of prefixes: checked, want over the budget", len(dense))
	}
	if _, ok := scrub.MaskVendorShapes(dense); ok {
		t.Errorf("%d bytes of prefixes: masked, want over the budget", len(dense))
	}
	// A short source file that names the pypi and grafana prefixes many times, as gitleaks' own rules/pypi.go and
	// rules/grafana.go do, is well within the budget: a try is charged for the bytes it reads.
	var src strings.Builder
	for range 30 {
		src.WriteString("\t\tRegex: regexp.MustCompile(`pypi-AgEIcHlwaS5vcmc[\\w\\-]{50,1000}`),\n")
		src.WriteString("\t\tKeywords: []string{\"pypi-AgEIcHlwaS5vcmc\"},\n")
		src.WriteString("\t\tRegex: utils.GenerateUniqueTokenRegex(`glc_[A-Za-z0-9+/]{32,400}={0,3}`, true),\n")
		src.WriteString("\t\tKeywords: []string{\"glc_\", \"glsa_\"},\n")
	}
	if id, ok := scrub.FindVendorShape(src.String()); !ok || id != "" {
		t.Errorf("%d bytes naming the prefixes: found %q, within the budget %v", src.Len(), id, ok)
	}
	if out, ok := scrub.MaskVendorShapes(src.String()); !ok || out != src.String() {
		t.Errorf("%d bytes naming the prefixes: within the budget %v, changed %v", src.Len(), ok, out != src.String())
	}
	// Prose with a key in it is well within the budget.
	prose := strings.Repeat("the quick brown fox jumps over the lazy dog; ghp_ is a prefix. ", 1<<12) + "ghp_" + strings.Repeat("ab", 18)
	if id, ok := scrub.FindVendorShape(prose); !ok || id != "github-pat" {
		t.Errorf("prose: found %q, within the budget %v", id, ok)
	}
}

// The check touches no generic credential, no high-entropy string and no hash: those are not vendor shapes.
func TestVendorShapeLeavesOtherText(t *testing.T) {
	for _, in := range []string{
		"api_key = '" + fk(32) + "'",
		"token: " + fk(40),
		"sha256 " + strings.Repeat(fakeHex, 4),
		"commit 3fa9c07e5d1b82463fa9c07e5d1b82463fa9c07e",
		"password=" + fk(16),
		"the mailgun key is key-" + strings.Repeat(fakeHex, 2),
		"Asia/Tokyo AKIA is a prefix",
		"",
	} {
		if id := findShape(t, in); id != "" {
			t.Errorf("%q: matched %s", in, id)
		}
		if out := maskShapes(t, in); out != in {
			t.Errorf("%q: changed to %q", in, out)
		}
	}
}

// sentryOrgToken is a key of the sentry-org-token rule, whose expression ends with the byte after the key.
var sentryOrgToken = "sntrys_eyJpYXQiO" + fk(20) + "LCJyZWdpb25fdXJs" + fk(20) + "_" + fk(43)

// keysInJSONText are keys in JSON text with escape sequences: an escaped line end or tab, escaped quotes, and
// \u escapes.
func keysInJSONText() map[string]string {
	keys := map[string]string{
		"npm":          "npm_" + strings.Repeat("a", 36),
		"digitalocean": "dop_v1_" + strings.Repeat("ab", 32),
		"gcp":          "AIza" + strings.Repeat("ab", 17) + "a",
	}
	out := map[string]string{}
	for name, key := range keys {
		out[name+"/line-end"] = `{"log":"line1\n` + key + `"}`
		out[name+"/tab"] = `{"log":"a\t` + key + `\nb"}`
		out[name+"/quotes"] = `{"out":"{\"token\":\"` + key + `\"}"}`
		out[name+"/unicode"] = `{"out":"\u003c` + key + `\u003e"}`
		out[name+"/key"] = key
	}
	return out
}

// A key in JSON text is found and masked.
func TestVendorShapeInJSONText(t *testing.T) {
	for name, in := range keysInJSONText() {
		if findShape(t, in) == "" {
			t.Errorf("%s: %q: not found", name, in)
		}
		out := maskShapes(t, in)
		for _, p := range []string{"npm_", "dop_v1_", "AIza"} {
			if strings.Contains(out, p) {
				t.Errorf("%s: masked as %q", name, out)
			}
		}
	}
	// Two keys in a row with one backslash between them are both masked, as a scan of the whole text masks them.
	for _, key := range []string{
		"npm_" + strings.Repeat("a", 36), "rubygems_" + strings.Repeat("ab", 24), "rdme_" + strings.Repeat("ab", 35),
	} {
		in := `{"log":"` + key + `\` + key + `"}`
		want := `{"log":"[redacted:api-key]\[redacted:api-key]"}`
		if got := maskShapes(t, in); got != want {
			t.Errorf("%.9s...: two keys in a row masked as %q, want %q", key, got, want)
		}
		if got := scrub.VendorFullScan(in); got != want {
			t.Errorf("%.9s...: two keys in a row: a full scan gives %q, want %q", key, got, want)
		}
	}
	// A masked key keeps the delimiter after it: the JSON text stays valid.
	in := `{"t":"` + sentryOrgToken + `"}`
	if got, want := maskShapes(t, in), `{"t":"[redacted:api-key]"}`; got != want || !json.Valid([]byte(got)) {
		t.Errorf("sentry org token: masked as %q (valid JSON %v), want %q", got, json.Valid([]byte(got)), want)
	}
	// Escapes next to ordinary text change nothing.
	if in := `{"log":"npm\nb\tAIza\"d\u003cdop_v1_e\\"}`; maskShapes(t, in) != in || findShape(t, in) != "" {
		t.Errorf("%q: matched", in)
	}
}

// FuzzVendorShapes: on ASCII text, the prefix tries mask what a scan of the whole text with each rule masks.
func FuzzVendorShapes(f *testing.F) {
	for _, in := range keysInJSONText() {
		f.Add(in)
	}
	for _, p := range scrub.VendorAnchors() {
		f.Add(p + strings.Repeat("aB3", 30) + " " + p + "_x-" + strings.Repeat("9", 70) + "\"")
	}
	f.Add("ghp_" + strings.Repeat("ab", 18) + "ghp_" + strings.Repeat("ab", 18))
	f.Add("npm_" + strings.Repeat("a", 36) + `\` + "npm_" + strings.Repeat("a", 36))
	f.Add(`{"t":"` + sentryOrgToken + `"}`)
	f.Fuzz(func(t *testing.T, in string) {
		for i := range len(in) {
			if in[i] > '~' || in[i] < ' ' && in[i] != '\n' && in[i] != '\t' {
				t.Skip()
			}
		}
		got, ok := scrub.MaskVendorShapes(in)
		if !ok {
			t.Skip()
		}
		if want := scrub.VendorFullScan(in); got != want {
			t.Errorf("%q: masked as %q, a full scan gives %q", in, got, want)
		}
	})
}

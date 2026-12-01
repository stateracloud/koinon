// SPDX-License-Identifier: Apache-2.0

package koinonagentd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/cli"
)

func TestAgentd(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "koinon-agentd")
}

const (
	db       = "postgres://koinon_test:not-a-real-password@localhost/koinon"
	endpoint = "http://koinon-api.koinon.svc"
)

// substrateEnv is what Agent Substrate, the only execution driver (ADR 0119), needs.
var substrateEnv = map[string]string{
	"KOINON_SUBSTRATE_CONTROL_ADDRESS":  "api.ate-system.svc:443",
	"KOINON_SUBSTRATE_ROUTER_ADDRESS":   "atenet-router.ate-system.svc:443",
	"KOINON_SUBSTRATE_ALLOW_UNHARDENED": "true",
	"KOINON_SUBSTRATE_DEFAULT_TIER":     "dev",
	"KOINON_SUBSTRATE_GUEST_KEY_FILE":   "/secrets/guest-key/seed",
	"KOINON_INSTALL_MARK":               "koinon_test_not-a-real-mark",
}

var baseEnv = func() map[string]string {
	m := map[string]string{"KOINON_DATABASE_URL": db, "KOINON_GATEWAY_URL": "http://g:8080"}
	for k, v := range substrateEnv {
		m[k] = v
	}
	return m
}()

// start runs koinon-agentd's startup, without its work, with the base environment plus env.
func start(env map[string]string, args ...string) error {
	all := map[string]string{}
	for k, v := range baseEnv {
		all[k] = v
	}
	for k, v := range env {
		all[k] = v
	}
	if args == nil {
		// nil would make cobra read os.Args, which carry the test runner's own flags.
		args = []string{}
	}
	return cli.Check(NewRootCommand(), args, all)
}

var _ = Describe("koinon-agentd's startup", func() {
	It("starts with its required settings, from the environment or flags", func() {
		Expect(start(nil)).To(Succeed())
		Expect(cli.Check(NewRootCommand(), []string{
			"--database-url", db, "--gateway-url", "http://g:8080",
			"--substrate-control-address", "api.ate-system.svc:443", "--substrate-router-address", "atenet-router.ate-system.svc:443",
			"--substrate-allow-unhardened", "--substrate-default-tier", "dev", "--substrate-guest-key-file", "/secrets/guest-key/seed",
			"--install-mark", "koinon_test_not-a-real-mark",
		}, nil)).To(Succeed())
	})

	It("takes the database URL from DATABASE_URL and the owner from POD_NAME", func() {
		Expect(cli.Check(NewRootCommand(), []string{}, map[string]string{
			"DATABASE_URL": db, "POD_NAME": "koinon-agentd-0",
			"KOINON_GATEWAY_URL":                "http://g:8080",
			"KOINON_SUBSTRATE_CONTROL_ADDRESS":  "api.ate-system.svc:443",
			"KOINON_SUBSTRATE_ROUTER_ADDRESS":   "atenet-router.ate-system.svc:443",
			"KOINON_SUBSTRATE_ALLOW_UNHARDENED": "true",
			"KOINON_SUBSTRATE_DEFAULT_TIER":     "dev",
			"KOINON_SUBSTRATE_GUEST_KEY_FILE":   "/secrets/guest-key/seed",
			"KOINON_INSTALL_MARK":               "koinon_test_not-a-real-mark",
		})).To(Succeed())
	})

	It("names each missing required setting", func() {
		for _, missing := range []string{"database-url", "gateway-url"} {
			env := map[string]string{}
			for k, v := range baseEnv {
				env[k] = v
			}
			delete(env, "KOINON_"+strings.ToUpper(strings.ReplaceAll(missing, "-", "_")))
			Expect(cli.Check(NewRootCommand(), []string{}, env)).To(MatchError(ContainSubstring("--"+missing)), missing)
		}
	})

	It("refuses an empty required setting from any source", func() {
		for env, flag := range map[string]string{"KOINON_DATABASE_URL": "database-url", "KOINON_GATEWAY_URL": "gateway-url"} {
			Expect(start(map[string]string{env: ""})).To(MatchError(ContainSubstring("--"+flag+" is required")), env)
			Expect(start(nil, "--"+flag+"=")).To(MatchError(ContainSubstring("--"+flag+" is required")), flag)
		}
	})

	It("refuses an unknown flag, an argument and a variable nothing reads", func() {
		Expect(start(nil, "--no-such-flag")).To(MatchError(ContainSubstring("unknown flag")))
		Expect(start(nil, "serve")).To(HaveOccurred())
		Expect(start(map[string]string{"KOINON_NO_SUCH": "1"})).To(MatchError(ContainSubstring("KOINON_NO_SUCH")))
	})

	It("requires the saved-work settings with checkpoints", func() {
		Expect(start(map[string]string{"KOINON_CHECKPOINTS": "true"})).To(MatchError(ContainSubstring("required with --checkpoints")))
		Expect(start(map[string]string{
			"KOINON_CHECKPOINTS": "true", "KOINON_SAVED_WORK_URL": "http://api:8083",
			"KOINON_SAVED_WORK_KEY_FILE": "/keys/saved-work",
		})).To(Succeed())
	})

	It("takes the agents' MCP URL from a flag or the environment, and refuses one that carries credentials (#1239)", func() {
		Expect(start(map[string]string{"KOINON_AGENT_MCP_URL": "http://koinon-mcp-gateway.koinon.svc:8080/mcp"})).To(Succeed())
		Expect(start(nil, "--agent-mcp-url", "http://koinon-mcp-gateway.koinon.svc:8080/mcp")).To(Succeed())
		Expect(start(map[string]string{"KOINON_AGENT_MCP_URL": "http://user:pw@mcp:8080/mcp"})).To(MatchError(ContainSubstring("--agent-mcp-url must not carry user info")))
		Expect(start(map[string]string{"KOINON_AGENT_MCP_URL": "http://mcp:8080/mcp?key=x"})).To(MatchError(ContainSubstring("--agent-mcp-url")))
		Expect(start(nil, "--agent-mcp-url", "mcp:8080")).To(MatchError(ContainSubstring("--agent-mcp-url must be an http or https URL")))
	})

	It("takes the drain deadline from a flag or the environment, and refuses one that does not parse (ADR 0085)", func() {
		Expect(start(map[string]string{"KOINON_DRAIN_DEADLINE": "2m"})).To(Succeed())
		Expect(start(nil, "--drain-deadline", "90s")).To(Succeed())
		Expect(start(map[string]string{"KOINON_DRAIN_DEADLINE": "soon"})).To(MatchError(ContainSubstring("KOINON_DRAIN_DEADLINE")))
	})
})

var _ = Describe("OTLP exporter settings", func() {
	tokenFile := func(content string) string {
		p := filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(p, []byte(content), 0o600)).To(Succeed())
		return p
	}
	otlp := func(endpoint, file string) map[string]string {
		env := map[string]string{}
		if endpoint != "" {
			env["KOINON_OTLP_ENDPOINT"] = endpoint
		}
		if file != "" {
			env["KOINON_OTLP_TOKEN_FILE"] = file
		}
		return env
	}

	It("is off by default and starts with the endpoint and a token file", func() {
		Expect(start(nil)).To(Succeed())
		// The startup check does not open the file: in the pod it is a mounted Secret.
		Expect(start(otlp(endpoint+":4318", "/secrets/otlp/token"))).To(Succeed())
		Expect(start(nil, "--otlp-endpoint", endpoint+":4318", "--otlp-token-file", "/secrets/otlp/token")).To(Succeed())
	})

	It("refuses one without the other and a bad endpoint", func() {
		tok := "/secrets/otlp/token"
		Expect(start(otlp(endpoint, ""))).To(MatchError(ContainSubstring("required together")))
		Expect(start(otlp("", tok))).To(MatchError(ContainSubstring("required together")))
		Expect(start(otlp("koinon-api", tok))).To(MatchError(ContainSubstring("http(s) URL")))
		Expect(start(otlp(endpoint+"/v1/traces", tok))).To(MatchError(ContainSubstring("no path")))
	})

	It("refuses a missing or invalid token file before serving, without printing the token", func() {
		Expect(readOTLPToken(tokenFile("koinon_test_not-a-real-token-agentd-0001\n"))).To(Succeed())
		Expect(readOTLPToken(filepath.Join(GinkgoT().TempDir(), "missing"))).To(MatchError(ContainSubstring("--otlp-token-file")))
		err := readOTLPToken(tokenFile("hunter2"))
		Expect(err).To(MatchError(ContainSubstring("at least")))
		Expect(err.Error()).NotTo(ContainSubstring("hunter2"))
	})
})

var _ = Describe("koinon-agentd's egress settings (#1086 part C2)", func() {
	const egress = "http://koinon-mcp-gateway.koinon.svc:8081"
	const keyFile = "/secrets/actor-token/seed"

	// The egress layer adds the actor identity outside the guest (issue #1386).
	substrate := start

	It("starts with the egress URL and no actor token key", func() {
		Expect(substrate(nil)).To(Succeed())
		Expect(substrate(map[string]string{"KOINON_EGRESS_URL": egress})).To(Succeed())
	})

	It("has no actor token key flag: koinon-agentd holds no signing key", func() {
		Expect(start(map[string]string{"KOINON_ACTOR_TOKEN_KEY_FILE": keyFile})).To(MatchError(ContainSubstring("KOINON_ACTOR_TOKEN_KEY_FILE")))
		Expect(start(nil, "--actor-token-key-file", keyFile)).To(MatchError(ContainSubstring("unknown flag")))
	})

	It("refuses an https egress URL: the egress layer replaces the header only on clear text", func() {
		Expect(substrate(map[string]string{"KOINON_EGRESS_URL": "https://koinon-mcp-gateway.koinon.svc:8081"})).
			To(MatchError(And(ContainSubstring("--egress-url"), ContainSubstring("http"))))
		Expect(substrate(map[string]string{"KOINON_EGRESS_URL": "http://u:p@gw:8081"})).To(MatchError(ContainSubstring("--egress-url")))
	})
})

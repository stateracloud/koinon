// SPDX-License-Identifier: Apache-2.0

package koinonapi

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/cli"
)

var _ = Describe("koinon-api's startup", func() {
	const db = "postgres://koinon_test:not-a-real-password@localhost/koinon"
	start := func(env map[string]string, args ...string) error {
		return cli.Check(NewRootCommand(), args, env)
	}

	It("runs the migrate subcommand without the OTLP token, as the chart's migrate Job does", func() {
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db}, "migrate", "--wait", "2m", "--durable")).To(Succeed())
	})

	It("runs the grant-only migrate of the chart's post-upgrade hook, without --durable", func() {
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db}, "migrate", "--grants-only", "--wait", "5m")).To(Succeed())
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db}, "migrate", "--grants-only", "--durable")).
			To(MatchError(ContainSubstring("--grants-only and --durable are exclusive")))
	})

	It("runs the external-database migrate that requires the install audit writer role", func() {
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db}, "migrate", "--require-install-writer", "--wait", "4m")).To(Succeed())
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db}, "migrate", "--grants-only", "--require-install-writer")).
			To(MatchError(ContainSubstring("--grants-only and --require-install-writer are exclusive")))
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db}, "migrate", "--require-install-writer", "--install-writer-member", "koinon_api")).
			To(MatchError(ContainSubstring("unknown flag: --install-writer-member")), "koinon-api checks its own membership")
	})

	It("refuses an --audit-anchor-interval below 5m: every anchor stores one row per org", func() {
		Expect(validateAnchorInterval(5 * time.Minute)).To(Succeed())
		Expect(validateAnchorInterval(time.Hour)).To(Succeed())
		Expect(validateAnchorInterval(4*time.Minute + 59*time.Second)).To(MatchError(ContainSubstring("below the minimum 5m0s")))
		Expect(validateAnchorInterval(time.Minute)).To(MatchError(ContainSubstring("--audit-anchor-interval 1m0s")))
	})

	// ADR 0097 and ADR 0056, amendment of 2026-12-10: the fallback price for unpriced models is never
	// zero and has a max_output.
	It("refuses to start with an --unpriced-fallback-price of zero or without a max_output", func() {
		env := map[string]string{"KOINON_DATABASE_URL": db, "KOINON_OTLP_ADDR": ""}
		Expect(start(env, "serve", "--unpriced-fallback-price", "input=3,output=15,max_output=64000")).To(Succeed())
		Expect(start(env, "serve")).To(Succeed(), "empty takes the highest rates of the default list")
		Expect(start(env, "serve", "--unpriced-fallback-price", "input=0,output=15,max_output=64000")).
			To(MatchError(ContainSubstring("input must be above zero")))
		Expect(start(env, "serve", "--unpriced-fallback-price", "input=3,output=15")).
			To(MatchError(ContainSubstring("max_output is required")))
	})

	It("takes the chart version the chart passes, as the first flag of serve", func() {
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_OTLP_ADDR": ""}, "serve", "--chart-version", "0.3.1", "--addr", ":8080")).To(Succeed())
		Expect(start(nil, "migrate", "--database-url="+db, "--chart-version=0.3.1")).To(MatchError(ContainSubstring("unknown flag")))
	})

	It("takes the database URL from the flag, KOINON_DATABASE_URL or DATABASE_URL", func() {
		Expect(start(nil, "migrate", "--database-url="+db)).To(Succeed())
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db}, "migrate")).To(Succeed())
		Expect(start(map[string]string{"DATABASE_URL": db}, "migrate")).To(Succeed())
		Expect(start(nil, "migrate")).To(MatchError(ContainSubstring(`"database-url" not set`)))
	})

	It("refuses to serve the OTLP receiver without the gateway token settings or agentd's trace token", func() {
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db})).To(MatchError(ContainSubstring("--gateway-token-audience is required")))
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db}, "serve")).To(MatchError(ContainSubstring("--gateway-token-audience is required")))
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_GATEWAY_TOKEN_AUDIENCE": "koinon-api"}, "serve")).To(MatchError(ContainSubstring("--gateway-service-accounts is required")))
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_GATEWAY_TOKEN_AUDIENCE": "koinon-api", "KOINON_GATEWAY_SERVICE_ACCOUNTS": "system:serviceaccount:koinon:gw"}, "serve")).To(MatchError(ContainSubstring("--otlp-traces-token-dir is required")))
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_GATEWAY_TOKEN_AUDIENCE": "koinon-api", "KOINON_GATEWAY_SERVICE_ACCOUNTS": " "}, "serve")).To(MatchError(ContainSubstring("--gateway-service-accounts is required")))
	})

	It("serves without the receiver when it is turned off, by flag or by an empty variable", func() {
		Expect(start(nil, "--database-url="+db, "--otlp-addr=")).To(Succeed())
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_OTLP_ADDR": ""})).To(Succeed())
	})

	It("serves when a bare flag list is given, as the pods did before serve was a subcommand", func() {
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_GATEWAY_TOKEN_AUDIENCE": "koinon-api", "KOINON_GATEWAY_SERVICE_ACCOUNTS": "system:serviceaccount:koinon:gw", "KOINON_OTLP_TRACES_TOKEN_DIR": "/otlp-traces"}, "--addr", ":8080")).To(Succeed())
	})

	It("checks the rules between flags on serve only", func() {
		env := map[string]string{"KOINON_DATABASE_URL": db, "KOINON_OTLP_ADDR": "", "KOINON_DEFAULT_ORG_GROUP_MAPPINGS": "ops=admin"}
		Expect(start(env, "serve")).To(MatchError(ContainSubstring("--default-org-group-mappings needs --oidc-issuer-url")))
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db}, "migrate")).To(Succeed())
		Expect(start(env, "migrate")).To(MatchError(ContainSubstring("koinon-api migrate reads no environment variable KOINON_DEFAULT_ORG_GROUP_MAPPINGS")))
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_OTLP_ADDR": "", "KOINON_OIDC_PLATFORM_ADMIN_GROUPS": "ops"})).
			To(MatchError(ContainSubstring("--oidc-platform-admin-groups needs --oidc-issuer-url")))
		By("the egress probe URL of koinon-gateway and its key file go together (issue #1787)")
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_OTLP_ADDR": "", "KOINON_GATEWAY_EGRESS_PROBE_URL": "http://gw:8080/internal/egress-probe"})).
			To(MatchError(ContainSubstring("--gateway-egress-probe-url and --gateway-egress-probe-key-file go together")))
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_OTLP_ADDR": "", "KOINON_GATEWAY_EGRESS_PROBE_KEY_FILE": "/probe/token"})).
			To(MatchError(ContainSubstring("--gateway-egress-probe-url and --gateway-egress-probe-key-file go together")))
		By("the sign-in URL of koinon-gateway and its key file go together (issue #1798)")
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_OTLP_ADDR": "", "KOINON_GATEWAY_SIGNIN_URL": "http://gw:8082"})).
			To(MatchError(ContainSubstring("--gateway-signin-url and --gateway-signin-key-file go together")))
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_OTLP_ADDR": "", "KOINON_GATEWAY_SIGNIN_KEY_FILE": "/signin/token"})).
			To(MatchError(ContainSubstring("--gateway-signin-url and --gateway-signin-key-file go together")))
		By("MCP sign-in needs the sign-in listener of koinon-gateway, and its CA bundle needs MCP sign-in (issue #1805)")
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_OTLP_ADDR": "", "KOINON_MCP_SIGNIN": "true"})).
			To(MatchError(ContainSubstring("--mcp-signin needs --gateway-signin-url")))
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_OTLP_ADDR": "", "KOINON_MCP_SIGNIN_CA_FILE": "/signin-ca/ca.crt"})).
			To(MatchError(ContainSubstring("--mcp-signin-ca-file needs --mcp-signin")))
		By("the limit of outward checks per org is 1 to its maximum (issue #1857)")
		for _, v := range []string{"0", "-1", "1001"} {
			Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_OTLP_ADDR": "", "KOINON_OUTWARD_PROBE_LIMIT": v})).
				To(MatchError(ContainSubstring("--outward-probe-limit")))
		}
	})

	It("names the variable whose value does not parse", func() {
		err := start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_WAIT": "soon"}, "migrate")
		Expect(err).To(MatchError(ContainSubstring("KOINON_WAIT")))
	})

	It("refuses an unknown flag, an unknown command and an environment variable nothing reads", func() {
		Expect(start(nil, "migrate", "--database-url="+db, "--otlp-addr=")).To(MatchError(ContainSubstring("unknown flag")))
		Expect(start(nil, "frobnicate")).To(MatchError(ContainSubstring("unknown command")))
		Expect(start(map[string]string{"KOINON_DATABASE_URL": db, "KOINON_GATEWAY_TOKEN_AUDIENCE": "koinon-api", "KOINON_GATEWAY_SERVICE_ACCOUNTS": "system:serviceaccount:koinon:gw", "KOINON_OTLP_TRACES_TOKEN_DIR": "/y", "KOINON_NO_SUCH": "1"})).
			To(MatchError(ContainSubstring("KOINON_NO_SUCH")))
	})

	It("keeps the preflight Job's flags and POD_NAMESPACE", func() {
		Expect(start(map[string]string{"POD_NAMESPACE": "koinon"}, "preflight", "--postgres-mode=external",
			"--probe-image=example.test/koinon-api:test")).To(Succeed())
		Expect(start(nil, "preflight", "--postgres-mode=mysql")).To(MatchError(ContainSubstring("postgres mode")))
	})

	It("needs the ensure-secrets Job's two inputs", func() {
		Expect(start(map[string]string{"POD_NAMESPACE": "koinon"}, "ensure-secrets", "--secrets=[]")).To(Succeed())
		Expect(start(nil, "ensure-secrets", "--secrets=[]")).To(MatchError(ContainSubstring(`"namespace" not set`)))
	})

	It("needs the imagecache-ca Job's three inputs", func() {
		args := []string{"imagecache-ca", "--tls-secret=koinon-imagecache-tls", "--substrate-namespace=ate-system", "--cache-deployment=koinon-imagecache"}
		Expect(start(map[string]string{"POD_NAMESPACE": "koinon"}, args...)).To(Succeed())
		Expect(start(nil, args...)).To(MatchError(ContainSubstring(`"namespace" not set`)))
		Expect(start(map[string]string{"POD_NAMESPACE": "koinon"}, "imagecache-ca", "--tls-secret=x")).To(MatchError(ContainSubstring(`"substrate-namespace" not set`)))
	})

	It("needs the database only for the keys commands that read it", func() {
		kek := map[string]string{"KOINON_KEK_DIR": "/keys"}
		Expect(start(kek, "keys", "add")).To(MatchError(ContainSubstring("--database-url is required")))
		Expect(start(map[string]string{"KOINON_KEK_DIR": "/keys", "DATABASE_URL": db}, "keys", "add")).To(Succeed())
		Expect(start(kek, "keys", "status")).To(MatchError(ContainSubstring("--database-url is required")))
		Expect(start(map[string]string{"KOINON_KEK_DIR": "/keys", "DATABASE_URL": db}, "keys", "status")).To(Succeed())
		Expect(start(kek, "keys", "activate")).To(MatchError(ContainSubstring("accepts 1 arg")))
	})
})

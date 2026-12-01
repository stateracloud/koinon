// SPDX-License-Identifier: Apache-2.0

package koinonreconciler

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/cli"
	"github.com/stateracloud/koinon/internal/execution/substrate"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/reconciler"
	"github.com/stateracloud/koinon/internal/sandboxres"
	"github.com/stateracloud/koinon/templates"
)

// chartConfig is config.yaml as charts/koinon renders it (standalone gateway, Agent Substrate: the only execution driver, ADR 0119).
const chartConfig = `
execution:
  runtimeClassName: kata
  substrate:
    controlAddress: api.ate-system.svc:443
    routerAddress: atenet-router.ate-system.svc:443
    allowUnhardened: true
    defaultTier: dev
    guestKeyFile: /secrets/guest-key/seed
gateway:
  mode: standalone
  configMap: koinon-gateway-config
  url: http://koinon-gateway.koinon.svc:8080
  modelUrl: http://koinon-model-gateway.koinon.svc:8080
  mcpUrl: http://koinon-mcp-gateway.koinon.svc:8080
  statsUrl: http://koinon-gateway.koinon.svc:15020
  port: 8080
  databaseUrl: sqlite:///data/agentgateway.db?mode=rwc
  providerKeysSecret: koinon-gateway-providers
  providerKeysDir: /secrets/providers
  accessLogOtlp: koinon-api.koinon.svc:4318
  accessLogOtlpTokenFile: /secrets/otlp/token
reconciler:
  idleTimeout: 10m
  resyncInterval: 30s
  homeRetention: delete
koinonTools:
  url: http://koinon-api-tools.koinon.svc:8081/mcp-koinon
githubTools:
  url: http://koinon-api-tools.koinon.svc:8081/mcp
harnesses:
  opencode:
    image: ` + pinnedImage + `
bootstrapAdmin:
  enabled: true
`

// pinnedImage is a harness image pinned by digest, as Substrate needs (issue #1192). The fake references use a
// reserved test domain: the dependency age check skips it (ADR 0079).
const pinnedImage = "registry.example.com/koinon/sandbox:0.1.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// executionSection is the execution block of a config file, for the specs that write their own gateway block.
const executionSection = `execution:
  substrate:
    controlAddress: api.ate-system.svc:443
    routerAddress: atenet-router.ate-system.svc:443
    allowUnhardened: true
    defaultTier: dev
    guestKeyFile: /secrets/guest-key/seed
`

// installMark is an obviously fake install mark.
const installMark = "koinon_test_not-a-real-mark"

// parseConfig runs koinon-reconciler's real startup (flags, KOINON_* environment, config file, defaults
// and rules) and returns the settings serve would get. The process environment is cleared of every
// variable the command reads, then set to env.
func parseConfig(args []string, env map[string]string) (config, error) {
	var got config
	root := newRootCommand(func(_ context.Context, c config) error { got = c; return nil })
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, cli.EnvPrefix) || name == "DATABASE_URL" || name == "POD_NAMESPACE" {
			old := os.Getenv(name)
			Expect(os.Unsetenv(name)).To(Succeed())
			DeferCleanup(func() { _ = os.Setenv(name, old) })
		}
	}
	// Every install has the mark that the chart's Secret gives it.
	GinkgoT().Setenv("KOINON_INSTALL_MARK", installMark)
	for k, v := range env {
		GinkgoT().Setenv(k, v)
	}
	root.SetArgs(cli.DefaultSubcommand(root, args))
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	return got, root.Execute()
}

func TestReconcilerCommand(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "koinon-reconciler Suite")
}

var _ = Describe("parseConfig for the cluster domain", func() {
	parse := func(file string, args ...string) (config, error) {
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		Expect(os.WriteFile(path, []byte(file), 0o600)).To(Succeed())
		env := map[string]string{
			"KOINON_CONFIG": path, "DATABASE_URL": "postgres://x@db/koinon", "POD_NAMESPACE": "koinon", "KOINON_KEK_DIR": "/k",
		}
		return parseConfig(args, env)
	}

	It("reads the OTLP token file from the chart config", func() {
		c, err := parse(chartConfig)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.otlpTokenFile).To(Equal("/secrets/otlp/token"))
	})

	It("reads the cluster domain from the flag, and refuses a value that is not a DNS name (#1054)", func() {
		c, err := parse(chartConfig)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.clusterDomain).To(BeEmpty(), "empty means the default, applied where the policy is built")
		c, err = parse(chartConfig, "--cluster-domain=corp.example")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.clusterDomain).To(Equal("corp.example"))
		_, err = parse(chartConfig, "--cluster-domain=Corp.Example.")
		Expect(err).To(MatchError(ContainSubstring("--cluster-domain")))
	})
})

var _ = Describe("parseConfig", func() {
	It("reads the config file as the chart renders it, with env overriding the file", func() {
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		Expect(os.WriteFile(path, []byte(chartConfig), 0o600)).To(Succeed())
		env := map[string]string{
			"KOINON_CONFIG":       path,
			"DATABASE_URL":        "postgres://koinon_reconciler@db/koinon",
			"POD_NAMESPACE":       "koinon",
			"KOINON_IDLE_TIMEOUT": "15m", // flags and env override the file
			"KOINON_KEK_DIR":      "/secrets/kek",
		}
		c, err := parseConfig(nil, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.idleTimeout).To(Equal(15 * time.Minute))
		Expect(c.resyncInterval).To(Equal(30 * time.Second))
		Expect(c.homeRetention).To(Equal("delete"))
		Expect(c.runtimeClass).To(Equal("kata"))
		Expect(c.accessLogOTLP).To(Equal("koinon-api.koinon.svc:4318"))
		Expect(c.gatewayURL).To(Equal("http://koinon-gateway.koinon.svc:8080"))
		Expect(c.gatewayStatsURL).To(Equal("http://koinon-gateway.koinon.svc:15020"))

		ep, err := c.gatewayEndpoint()
		Expect(err).NotTo(HaveOccurred())
		Expect(ep).To(Equal(reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080}))

		Expect(c.providerKeysSecret).To(Equal("koinon-gateway-providers"))
		Expect(c.providerKeysDir).To(Equal("/secrets/providers"))
		Expect(c.kekDir).To(Equal("/secrets/kek"))

		Expect(c.toolServers()).To(Equal(map[string]string{
			"github": "http://koinon-api-tools.koinon.svc:8081/mcp",
			"gitea":  "http://koinon-api-tools.koinon.svc:8081/mcp",
			"koinon": "http://koinon-api-tools.koinon.svc:8081/mcp-koinon", // ask_user (TK3)
		}))

		f := c.harnesses()[harness.OpenCode]
		Expect(f.Image).To(Equal(pinnedImage))
	})

	It("refuses the Kubernetes gateway mode without a name, and with koinon-gateway's MCP listener, which runs in standalone mode only", func() {
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		cfg := `
gateway:
  mode: kubernetes
  gatewayClassName: agentgateway
  url: http://koinon-gateway.koinon.svc.cluster.local:4000
  modelUrl: http://koinon-model-gateway.koinon.svc:8080
  mcpUrl: http://koinon-mcp-gateway.koinon.svc:8080
  port: 4000
  providerKeysSecret: koinon-gateway-providers
  providerKeysDir: /secrets/providers
` + executionSection
		Expect(os.WriteFile(path, []byte(cfg), 0o600)).To(Succeed())
		env := map[string]string{
			"KOINON_CONFIG": path, "DATABASE_URL": "postgres://x@db/koinon", "POD_NAMESPACE": "koinon", "KOINON_KEK_DIR": "/k",
		}
		_, err := parseConfig(nil, env)
		Expect(err).To(MatchError(ContainSubstring("--gateway-name is required in kubernetes mode")))

		env["KOINON_GATEWAY_NAME"] = "koinon-gateway"
		_, err = parseConfig(nil, env)
		Expect(err).To(MatchError(ContainSubstring("--gateway-mcp-url needs standalone mode")))
	})

	// gateway.mcp.driver=koinon (#1239): the sandbox profile allows /mcp on koinon-gateway's MCP listener.
	It("reads koinon-gateway's MCP URL and refuses one that is not a host and port", func() {
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		Expect(os.WriteFile(path, []byte(chartConfig), 0o600)).To(Succeed())
		env := map[string]string{
			"KOINON_CONFIG": path, "DATABASE_URL": "postgres://x@db/koinon", "POD_NAMESPACE": "koinon", "KOINON_KEK_DIR": "/k",
		}
		c, err := parseConfig(nil, env)
		Expect(err).NotTo(HaveOccurred())
		ep, err := c.mcpGatewayEndpoint()
		Expect(err).NotTo(HaveOccurred())
		Expect(ep).To(Equal(reconciler.Endpoint{Host: "koinon-mcp-gateway.koinon.svc", Port: 8080}))

		env["KOINON_GATEWAY_MCP_URL"] = "koinon-mcp-gateway:8080"
		_, err = parseConfig(nil, env)
		Expect(err).To(MatchError(ContainSubstring("--gateway-mcp-url")))
	})

	It("reads archiveAfter: a negative file value turns the tier off, a flag overrides it, empty leaves the default to the reconciler", func() {
		base := map[string]string{"DATABASE_URL": "postgres://x@db/koinon", "POD_NAMESPACE": "koinon", "KOINON_KEK_DIR": "/k"}
		write := func(archiveAfter string) map[string]string {
			path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			cfg := "gateway:\n  mode: standalone\n  configMap: g\n  url: http://g:8080\n  modelUrl: http://m:8080\n  mcpUrl: http://c:8080\n  port: 8080\n  providerKeysSecret: s\n  providerKeysDir: /d\n" + executionSection
			if archiveAfter != "" {
				cfg += "reconciler:\n  archiveAfter: " + archiveAfter + "\n"
			}
			Expect(os.WriteFile(path, []byte(cfg), 0o600)).To(Succeed())
			env := map[string]string{"KOINON_CONFIG": path}
			for k, v := range base {
				env[k] = v
			}
			return env
		}
		parse := func(env map[string]string, args ...string) config {
			c, err := parseConfig(args, env)
			Expect(err).NotTo(HaveOccurred())
			return c
		}
		Expect(parse(write("-1h")).archiveAfter).To(BeNumerically("<", 0))
		Expect(parse(write("-1h"), "--archive-after=48h").archiveAfter).To(Equal(48 * time.Hour))
		Expect(parse(write("")).archiveAfter).To(BeZero())
	})

	It("reads the legacy atespace hold: 7 days unless set, 0 only when set so, never negative (issue #1563)", func() {
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		write := func(legacy string) map[string]string {
			cfg := "gateway:\n  mode: standalone\n  configMap: g\n  url: http://g:8080\n  modelUrl: http://m:8080\n  mcpUrl: http://c:8080\n  port: 8080\n  providerKeysSecret: s\n  providerKeysDir: /d\n" + executionSection
			if legacy != "" {
				cfg += "    legacyCleanup:\n" + legacy
			}
			Expect(os.WriteFile(path, []byte(cfg), 0o600)).To(Succeed())
			return map[string]string{"KOINON_CONFIG": path, "DATABASE_URL": "postgres://x@db/koinon", "POD_NAMESPACE": "koinon", "KOINON_KEK_DIR": "/k"}
		}
		c, err := parseConfig(nil, write(""))
		Expect(err).NotTo(HaveOccurred())
		Expect(c.legacyHold).To(Equal(reconciler.DefaultLegacyHold))
		Expect(c.legacyGrace).To(BeZero(), "the reconciler's default")

		c, err = parseConfig(nil, write("      holdAfter: 0s\n      grace: 330s\n"))
		Expect(err).NotTo(HaveOccurred())
		Expect(c.legacyHold).To(BeZero(), "an explicit 0")
		Expect(c.legacyGrace).To(Equal(330 * time.Second))

		_, err = parseConfig(nil, write("      holdAfter: -1h\n"))
		Expect(err).To(MatchError(ContainSubstring("--legacy-cleanup-hold")))
	})

	It("requires the database, namespace, Substrate and gateway settings", func() {
		_, err := parseConfig(nil, nil)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("parseConfig for the sandbox resources", func() {
	parse := func(file string) (config, error) {
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		Expect(os.WriteFile(path, []byte(file), 0o600)).To(Succeed())
		env := map[string]string{
			"KOINON_CONFIG": path, "DATABASE_URL": "postgres://x@db/koinon", "POD_NAMESPACE": "koinon", "KOINON_KEK_DIR": "/k",
		}
		return parseConfig(nil, env)
	}

	It("uses the built-in policy when the file has no sandboxResources", func() {
		c, err := parse(chartConfig)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.sandboxResources).To(Equal(sandboxres.DefaultPolicy()))
	})

	It("lays the file's values over the defaults", func() {
		c, err := parse(chartConfig + `
sandboxResources:
  default:
    cpu: {request: 500m}
    memory: {limit: 4Gi}
  bounds:
    cpu:
      limit: {max: "8"}
    memory:
      request: {min: 256Mi}
      limit: {min: 256Mi}
  memoryRequestEqualsLimit: false
`)
		Expect(err).NotTo(HaveOccurred())
		p := c.sandboxResources
		Expect(p.Default.CPU).To(Equal(templates.Quantities{Request: "500m", Limit: "2"}))
		Expect(p.Default.Memory).To(Equal(templates.Quantities{Request: "1Gi", Limit: "4Gi"}))
		Expect(p.Bounds.CPULimit).To(Equal(sandboxres.Range{Min: "100m", Max: "8"}))
		Expect(p.Bounds.MemoryRequest).To(Equal(sandboxres.Range{Min: "256Mi", Max: "8Gi"}))
		Expect(p.MemoryRequestEqualsLimit).To(BeFalse())
	})

	DescribeTable("refuses to start on",
		func(section, want string) {
			_, err := parse(chartConfig + section)
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("a bad quantity", "sandboxResources:\n  default:\n    memory: {limit: 2 gigs}\n", "memory.limit"),
		Entry("a bad bound", "sandboxResources:\n  bounds:\n    cpu:\n      limit: {max: lots}\n", `bounds.cpuLimit.max "lots"`),
		Entry("a minimum above the maximum", "sandboxResources:\n  bounds:\n    memory:\n      limit: {min: 16Gi}\n", "bounds.memoryLimit: min 16Gi is greater than max 8Gi"),
		Entry("a cpu limit range below the request minimum", "sandboxResources:\n  bounds:\n    cpu:\n      limit: {min: 50m}\n", "bounds.cpu: the limit range"),
		Entry("a default request above its limit", "sandboxResources:\n  default:\n    cpu: {request: 4}\n", "cpu.request 4 is greater than cpu.limit 2"),
	)
})

var _ = Describe("koinon-reconciler's settings", func() {
	write := func(file string) string {
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		Expect(os.WriteFile(path, []byte(file), 0o600)).To(Succeed())
		return path
	}
	base := func(path string) map[string]string {
		return map[string]string{"KOINON_CONFIG": path, "DATABASE_URL": "postgres://x@db/koinon", "POD_NAMESPACE": "koinon", "KOINON_KEK_DIR": "/k"}
	}

	It("takes a setting from the flag, then the environment, then the file, then the default", func() {
		env := base(write(chartConfig))
		c, err := parseConfig(nil, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.idleTimeout).To(Equal(10*time.Minute), "the file")
		Expect(c.healthAddr).To(Equal(":8082"), "the default")

		env["KOINON_IDLE_TIMEOUT"] = "15m"
		c, err = parseConfig(nil, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.idleTimeout).To(Equal(15*time.Minute), "the environment beats the file")

		c, err = parseConfig([]string{"--idle-timeout=20m"}, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.idleTimeout).To(Equal(20*time.Minute), "the flag beats the environment")
	})

	It("takes the config file from --config as well as KOINON_CONFIG", func() {
		env := base("")
		delete(env, "KOINON_CONFIG")
		c, err := parseConfig([]string{"--config", write(chartConfig)}, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.execution.Substrate.ControlAddress).To(Equal("api.ate-system.svc:443"))
	})

	It("names the unreadable config file and the key whose value does not parse", func() {
		env := base(filepath.Join(GinkgoT().TempDir(), "missing.yaml"))
		_, err := parseConfig(nil, env)
		Expect(err).To(MatchError(ContainSubstring("read config")))

		_, err = parseConfig(nil, base(write(strings.Replace(chartConfig, "idleTimeout: 10m", "idleTimeout: soon", 1))))
		Expect(err).To(MatchError(ContainSubstring("config key reconciler.idleTimeout")))
	})

	DescribeTable("refuses to start without",
		func(drop string) {
			env := base(write(chartConfig))
			delete(env, drop)
			if drop == "KOINON_CONFIG" {
				env["KOINON_KEK_DIR"] = "/k"
			}
			_, err := parseConfig(nil, env)
			Expect(err).To(HaveOccurred())
		},
		Entry("the database URL", "DATABASE_URL"),
		Entry("the namespace", "POD_NAMESPACE"),
		Entry("the KEK directory (3151301a)", "KOINON_KEK_DIR"),
		Entry("the config file, which holds the Substrate and gateway settings", "KOINON_CONFIG"),
	)

	It("names every missing required setting", func() {
		_, err := parseConfig(nil, nil)
		Expect(err).To(MatchError(And(ContainSubstring("database-url"), ContainSubstring("kek-dir"), ContainSubstring("gateway-url"))))
	})

	It("takes the gateway's egress URL with sealed MCP credentials, and refuses it alone or malformed (#1086 part C2)", func() {
		env := base(write(chartConfig))
		c, err := parseConfig(nil, env)
		Expect(err).NotTo(HaveOccurred())
		ep, err := c.egressEndpoint()
		Expect(err).NotTo(HaveOccurred())
		Expect(ep).To(BeNil(), "off by default")

		c, err = parseConfig([]string{"--gateway-mcp-sealed", "--gateway-egress-url=http://koinon-mcp-gateway.koinon.svc:8081"}, env)
		Expect(err).NotTo(HaveOccurred())
		ep, err = c.egressEndpoint()
		Expect(err).NotTo(HaveOccurred())
		Expect(ep.Host).To(Equal("koinon-mcp-gateway.koinon.svc"))
		Expect(ep.Port).To(BeEquivalentTo(8081))

		_, err = parseConfig([]string{"--gateway-egress-url=http://koinon-mcp-gateway.koinon.svc:8081"}, env)
		Expect(err).To(MatchError(ContainSubstring("--gateway-mcp-sealed")))
		_, err = parseConfig([]string{"--gateway-mcp-sealed", "--gateway-egress-url=::not a url"}, env)
		Expect(err).To(MatchError(ContainSubstring("--gateway-egress-url")))
	})

	It("refuses an unknown flag and an environment variable nothing reads", func() {
		_, err := parseConfig([]string{"--no-such-flag"}, base(write(chartConfig)))
		Expect(err).To(MatchError(ContainSubstring("unknown flag")))
		err = cli.Check(NewRootCommand(), nil, map[string]string{"KOINON_NO_SUCH": "1"})
		Expect(err).To(MatchError(ContainSubstring("KOINON_NO_SUCH")))
	})
})

var _ = Describe("parseConfig with Agent Substrate (#1192)", func() {
	const pinned = pinnedImage
	// substrateConfig is chartConfig with the harness image given.
	substrateConfig := func(image string) string {
		return strings.Replace(chartConfig, "image: "+pinnedImage+"\n", "image: "+image+"\n", 1)
	}
	parse := func(file string) (config, error) {
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		Expect(os.WriteFile(path, []byte(file), 0o600)).To(Succeed())
		env := map[string]string{
			"KOINON_CONFIG": path, "DATABASE_URL": "postgres://x@db/koinon", "POD_NAMESPACE": "koinon", "KOINON_KEK_DIR": "/k",
		}
		return parseConfig(nil, env)
	}

	DescribeTable("needs every harness image pinned by digest",
		func(image string, ok bool) {
			c, err := parse(substrateConfig(image))
			if ok {
				Expect(err).NotTo(HaveOccurred())
				Expect(c.harnesses()[harness.OpenCode].Image).To(Equal(image))
				return
			}
			Expect(err).To(MatchError(And(
				ContainSubstring("harnesses.opencode.image"),
				ContainSubstring("not pinned by digest"),
			)))
		},
		Entry("tag only is refused", "registry.example.com/koinon/sandbox:0.1.0", false),
		Entry("digest only is accepted", "registry.example.com/koinon/sandbox@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", true),
		Entry("tag and digest is accepted", pinned, true),
	)

	It("allows koinon-gateway's listeners in the actor egress policy, each with its audience, keeps the egress listener apart, and refuses a URL it cannot carry (#1444, #1489)", func() {
		c, err := parse(substrateConfig(pinned))
		Expect(err).NotTo(HaveOccurred())
		routes, egress, err := c.substrateGatewayRoutes()
		Expect(err).NotTo(HaveOccurred())
		// agentgateway (--gateway-url) is not a route: the guest calls only koinon-gateway, which checks the actor JWT.
		Expect(routes).To(Equal([]substrate.GatewayRoute{
			substrate.ModelRoute("koinon-model-gateway.koinon.svc", 8080),
			substrate.MCPRoute("koinon-mcp-gateway.koinon.svc", 8080),
		}))
		Expect(egress).To(BeNil())

		c.egressURL = "http://koinon-mcp-gateway.koinon.svc:8081"
		_, egress, err = c.substrateGatewayRoutes()
		Expect(err).NotTo(HaveOccurred())
		// The egress listener is not a route of every actor: only an agent with a code-host grant gets it.
		Expect(egress).To(Equal(ptrTo(substrate.EgressRoute("koinon-mcp-gateway.koinon.svc", 8081))))

		// An egress listener on the port of a route of every actor cannot be gated, so it is refused.
		c.egressURL = "http://koinon-mcp-gateway.koinon.svc:8080"
		_, _, err = c.substrateGatewayRoutes()
		Expect(err).To(MatchError(ContainSubstring("cannot gate it")))

		for _, bad := range []string{"https://koinon-model-gateway.koinon.svc:8443", "http://10.96.0.10:8080", "http://Gateway.koinon.svc:8080", ""} {
			c.gatewayModelURL, c.egressURL = bad, ""
			_, _, err = c.substrateGatewayRoutes()
			Expect(err).To(MatchError(ContainSubstring("--gateway-model-url")), bad)
		}
		c.gatewayModelURL, c.gatewayMCPURL = "http://koinon-model-gateway.koinon.svc:8080", ""
		_, _, err = c.substrateGatewayRoutes()
		Expect(err).To(MatchError(ContainSubstring("--gateway-mcp-url is required")))
		c.gatewayMCPURL, c.egressURL = "http://koinon-mcp-gateway.koinon.svc:8080", "https://koinon-mcp-gateway.koinon.svc:8443"
		_, _, err = c.substrateGatewayRoutes()
		Expect(err).To(MatchError(ContainSubstring("--gateway-egress-url")))
	})

	It("refuses to start without koinon-gateway's model listener (#1489)", func() {
		_, err := parse(strings.Replace(chartConfig, "  modelUrl: http://koinon-model-gateway.koinon.svc:8080\n", "", 1))
		Expect(err).To(MatchError(ContainSubstring("--gateway-model-url is required")))
	})
})

func ptrTo[T any](v T) *T { return &v }

// SPDX-License-Identifier: Apache-2.0

package koinonreconciler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/cli"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/execution/substrate"
	"github.com/stateracloud/koinon/internal/metrics"
	"github.com/stateracloud/koinon/internal/project"
	"github.com/stateracloud/koinon/internal/reconciler"
	"github.com/stateracloud/koinon/internal/restorehold"
	"github.com/stateracloud/koinon/internal/sandboxres"
)

// NewRootCommand is koinon-reconciler's command tree (ADR 0088). A setting comes from the flag,
// then KOINON_<FLAG>, then the chart's config file (--config, KOINON_CONFIG), then the default
// (internal/cli); the chart's contract test (test/chartsmoke) builds this tree to check what the
// rendered Deployment passes, including the settings that come from the file.
func NewRootCommand() *cobra.Command { return newRootCommand(serve) }

// newRootCommand builds the tree with run as the work of serve, so a test can read the settings
// the command resolved.
func newRootCommand(run func(context.Context, config) error) *cobra.Command {
	root := &cobra.Command{
		Use:   "koinon-reconciler",
		Short: "Koinon's reconciler",
		Long: "koinon-reconciler renders agents into OpenShell sandboxes, provider records and agentgateway keys (serve, " +
			"also what runs without a subcommand).\n\n" +
			"Settings come from the chart's config file (--config, KOINON_CONFIG) and can be overridden by flags; every flag " +
			"can also be set by an environment variable: KOINON_ plus the flag name in upper case with dashes as underscores " +
			"(--idle-timeout is KOINON_IDLE_TIMEOUT). Secrets are never flags: the database password comes from PGPASSWORD, " +
			"the OpenShell client certificate from files.",
	}
	v := cli.NewViper()
	cli.ConfigFile(root, v)
	cli.AllowEnv(root, "KOINON_MEMORY_LIMIT_BYTES")
	cli.DefaultTo(root, "serve")
	root.AddCommand(newServeCommand(v, run))
	root.AddCommand(newProvisionCommand())
	return root
}

// configKeys maps a flag to its key in the chart's config.yaml (charts/koinon/templates/config.yaml).
// A flag that is not here is not in the file.
var configKeys = map[string]string{ //nolint:gosec // flag and config key names, not credentials
	"execution-driver":                     "execution.driver",
	"substrate-control-address":            "execution.substrate.controlAddress",
	"substrate-router-address":             "execution.substrate.routerAddress",
	"substrate-ca-file":                    "execution.substrate.caFile",
	"substrate-server-name":                "execution.substrate.serverName",
	"substrate-allow-unhardened":           "execution.substrate.allowUnhardened",
	"substrate-token-file":                 "execution.substrate.tokenFile",
	"substrate-provisioner-url":            "execution.substrate.provisioner.url",
	"substrate-provisioner-token-file":     "execution.substrate.provisioner.tokenFile",
	"legacy-cleanup-hold":                  "execution.substrate.legacyCleanup.holdAfter",
	"legacy-cleanup-grace":                 "execution.substrate.legacyCleanup.grace",
	"substrate-guest-key-file":             "execution.substrate.guestKeyFile",
	"substrate-runtime-class-tiers":        "execution.substrate.runtimeClassTiers",
	"substrate-default-tier":               "execution.substrate.defaultTier",
	"substrate-golden-snapshots":           "execution.substrate.goldenSnapshots",
	"substrate-image-mirrors":              "execution.substrate.imageMirrors",
	"substrate-image-registry":             "execution.substrate.imageRegistry",
	"substrate-snapshot-endpoint":          "execution.substrate.snapshotStore.endpoint",
	"substrate-snapshot-region":            "execution.substrate.snapshotStore.region",
	"substrate-snapshot-bucket":            "execution.substrate.snapshotStore.bucket",
	"substrate-snapshot-access-key-file":   "execution.substrate.snapshotStore.accessKeyFile",
	"substrate-snapshot-secret-key-file":   "execution.substrate.snapshotStore.secretKeyFile",
	"openshell-address":                    "openshell.address",
	"openshell-tls-dir":                    "openshell.tls",
	"runtime-class":                        "openshell.runtimeClassName",
	"openshell-gateway-id":                 "openshell.gatewayId",
	"openshell-config-namespace":           "openshell.gatewayConfig.namespace",
	"openshell-config-map":                 "openshell.gatewayConfig.configMap",
	"sandbox-observer":                     "sandboxObserver.enabled",
	"sandbox-observer-cluster-role":        "sandboxObserver.clusterRole",
	"sandbox-observer-service-account":     "sandboxObserver.serviceAccount",
	"sandbox-network-policy":               "sandboxNetworkPolicy.enabled",
	"sandbox-network-policy-name":          "sandboxNetworkPolicy.name",
	"sandbox-limit-range":                  "sandboxLimitRange.enabled",
	"sandbox-limit-range-name":             "sandboxLimitRange.name",
	"gateway-mode":                         "gateway.mode",
	"gateway-url":                          "gateway.url",
	"gateway-mcp-url":                      "gateway.mcpUrl",
	"gateway-model-url":                    "gateway.modelUrl",
	"gateway-config-map":                   "gateway.configMap",
	"gateway-deployment":                   "gateway.deployment",
	"gateway-stats-url":                    "gateway.statsUrl",
	"gateway-name":                         "gateway.name",
	"gateway-class":                        "gateway.gatewayClassName",
	"gateway-port":                         "gateway.port",
	"gateway-database-url":                 "gateway.databaseUrl",
	"provider-keys-secret":                 "gateway.providerKeysSecret",
	"provider-keys-dir":                    "gateway.providerKeysDir",
	"mcp-keys-secret":                      "gateway.mcpKeysSecret",
	"mcp-keys-dir":                         "gateway.mcpKeysDir",
	"gateway-mcp-sealed":                   "gateway.mcpSealed",
	"gateway-egress-url":                   "gateway.egressUrl",
	"gateway-access-log-otlp":              "gateway.accessLogOtlp",
	"gateway-access-log-otlp-token-file":   "gateway.accessLogOtlpTokenFile",
	"gateway-access-log-otlp-token-secret": "gateway.accessLogOtlpTokenSecret",
	"idle-timeout":                         "reconciler.idleTimeout",
	"park-warm":                            "reconciler.parkWarm",
	"archive-after":                        "reconciler.archiveAfter",
	"sandbox-jobs":                         "reconciler.sandboxJobs",
	"keep-warm-per-org":                    "reconciler.keepWarmPerOrg",
	"max-recreates-per-pass":               "reconciler.maxRecreatesPerPass",
	"resync-interval":                      "reconciler.resyncInterval",
	"home-retention":                       "reconciler.homeRetention",
	"checkpoints":                          "reconciler.checkpoints",
	"checkpoints-read-only":                "reconciler.checkpointsReadOnly",
	"github-tools-url":                     "githubTools.url",
	"mcp-ask-url":                          "mcpAsk.url",
	"agent-environment-allowed-hosts":      "agentEnvironment.allowedHosts",
	"agent-environment-blocked-hosts":      "agentEnvironment.blockedHosts",
	"agent-environment-unrestricted":       "agentEnvironment.unrestrictedEnabled",
	"mcp-guard-url":                        "mcpGuard.url",
	"koinon-tools-url":                     "koinonTools.url",
	"recovery-policy":                      "recovery.policy",
	"recovery-binding":                     "recovery.binding",
}

// requiredFlags are the settings the reconciler cannot start without, from any source.
var requiredFlags = []string{
	"database-url", "namespace", "gateway-url", "kek-dir", "provider-keys-secret", "provider-keys-dir",
}

func newServeCommand(v *viper.Viper, run func(context.Context, config) error) *cobra.Command {
	var c config
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Reconcile agents into sandboxes, provider records and gateway keys",
		Args:  cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			// Missing required settings come first; the rules between settings assume them.
			if err := cmd.ValidateRequiredFlags(); err != nil {
				return err
			}
			return c.finish(v)
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return run(cmd.Context(), c) },
	}
	c.flags(cmd.Flags())
	cli.EnvAlias(cmd, "database-url", "DATABASE_URL")
	cli.EnvAlias(cmd, "namespace", "POD_NAMESPACE")
	for flag, key := range configKeys {
		cli.ConfigKey(cmd, flag, key)
	}
	for _, n := range requiredFlags {
		if err := cmd.MarkFlagRequired(n); err != nil {
			panic(fmt.Sprintf("%s: %v", cmd.Name(), err))
		}
	}
	return cmd
}

// finish applies the defaults that depend on other settings, reads the config file's sections that
// are not flags, and checks the rules between settings. The flags are resolved already.
func (c *config) finish(v *viper.Viper) error {
	// An empty value (the chart renders an unset one that way) takes the default.
	orDefault(&c.openshellGateway, execution.DefaultGatewayID)
	// An empty value (the chart renders an unset one that way) takes the default driver.
	orDefault(&c.execution.Driver, cli.DriverSubstrate)
	c.execution.OpenShell = cli.OpenShell{Address: c.openshellAddress, TLSDir: c.openshellTLSDir}
	c.execution.Owner = c.installMark
	if err := c.execution.Validate(c.openshellAddress); err != nil {
		return err
	}
	if c.egressURL != "" {
		if !c.mcpSealed {
			return errors.New("--gateway-egress-url needs --gateway-mcp-sealed: only koinon-gateway holds the key the forge credential is sealed to")
		}
		if _, err := c.egressEndpoint(); err != nil {
			return err
		}
	}
	if c.execution.IsSubstrate() {
		// These three act on OpenShell's workspace namespaces and pods, which Substrate does not make
		// (the actor state replaces the observer, ADR 0119).
		for flag, on := range map[string]bool{"--sandbox-observer": c.sandboxObserver, "--sandbox-network-policy": c.sandboxNetworkPolicy, "--sandbox-limit-range": c.sandboxLimitRange} {
			if on {
				return fmt.Errorf("%s acts on OpenShell's namespaces and needs --execution-driver=openshell", flag)
			}
		}
		// Every actor's egress policy allows the gateway URLs and nothing else (issue #1444): refuse at
		// start a URL that the policy cannot carry, not at the first sandbox.
		if _, _, err := c.substrateGatewayRoutes(); err != nil {
			return err
		}
	}
	if c.legacyHold < 0 || c.legacyGrace < 0 {
		return errors.New("--legacy-cleanup-hold and --legacy-cleanup-grace must not be negative (a hold of 0 deletes an old atespace as soon as no row and no unfinished run from before needs it)")
	}
	if err := catalog.ValidateClusterDomain(c.clusterDomain); err != nil {
		return fmt.Errorf("--cluster-domain: %w", err)
	}
	orDefault(&c.gatewayClass, "agentgateway")
	orDefault(&c.gatewayMode, project.GatewayStandalone)
	if c.gatewayMode == project.GatewayKubernetes {
		orDefault(&c.keySettle, 2*time.Second)
	}
	orDefault(&c.keySettle, 90*time.Second)

	if c.sandboxObserver && (c.sandboxObserverClusterRole == "" || c.sandboxObserverServiceAccount == "") {
		return fmt.Errorf("--sandbox-observer-cluster-role and --sandbox-observer-service-account are required with --sandbox-observer")
	}
	if c.sandboxNetworkPolicy && c.sandboxNetworkPolicyName == "" {
		return fmt.Errorf("--sandbox-network-policy-name is required with --sandbox-network-policy")
	}
	if c.sandboxLimitRange && c.sandboxLimitRangeName == "" {
		return fmt.Errorf("--sandbox-limit-range-name is required with --sandbox-limit-range")
	}
	if c.gatewayMode == project.GatewayStandalone && c.gatewayConfigMap == "" {
		return fmt.Errorf("--gateway-config-map is required in standalone mode")
	}
	if c.gatewayMode == project.GatewayKubernetes && c.gatewayName == "" {
		return fmt.Errorf("--gateway-name is required in kubernetes mode")
	}
	if c.gatewayMCPURL != "" {
		// koinon-gateway runs in standalone mode only (ADR 0097 decision 4).
		if c.gatewayMode != project.GatewayStandalone {
			return fmt.Errorf("--gateway-mcp-url needs standalone mode")
		}
		if _, err := c.mcpGatewayEndpoint(); err != nil {
			return err
		}
	}

	policy, err := sandboxres.FromConfig(func(key string, out any) error { return v.UnmarshalKey(key, out) })
	if err != nil {
		return err
	}
	c.sandboxResources = policy
	images, err := harnessImages(v)
	if err != nil {
		return err
	}
	c.harnessImages = images
	if c.execution.IsSubstrate() {
		// Substrate runs a harness image only when it is pinned by digest (issue #1192). Refuse at
		// start, where the image is defined, not at the first sandbox.
		names := make([]string, 0, len(images))
		for name := range images {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if err := substrate.RequireDigest(images[name]); err != nil {
				return fmt.Errorf("config harnesses.%s.image (set harnesses.%s.image.digest in the chart values): %w", name, name, err)
			}
		}
	}
	return nil
}

// harnessImages reads the config file's harnesses section: each harness's image.
func harnessImages(v *viper.Viper) (map[string]string, error) {
	var harnesses map[string]struct {
		Image string `mapstructure:"image"`
	}
	if err := v.UnmarshalKey("harnesses", &harnesses); err != nil {
		return nil, fmt.Errorf("config harnesses: %w", err)
	}
	images := map[string]string{}
	for name, f := range harnesses {
		images[name] = f.Image
	}
	return images, nil
}

func orDefault[T comparable](v *T, def T) {
	var zero T
	if *v == zero {
		*v = def
	}
}

// flags registers the flags of "koinon-reconciler serve".
func (c *config) flags(fs *pflag.FlagSet) {
	fs.StringVar(&c.databaseURL, "database-url", "", "Postgres connection string (default $DATABASE_URL)")
	fs.StringVar(&c.namespace, "namespace", "", "Koinon's namespace, for agent key Secrets (default $POD_NAMESPACE)")
	fs.StringVar(&c.kubeconfig, "kubeconfig", "", "kubeconfig file; empty uses the in-cluster config")
	fs.StringVar(&c.logLevel, "log-level", "info", "debug, info, warn or error")
	c.execution.Flags(fs)
	fs.StringVar(&c.openshellAddress, "openshell-address", "", "OpenShell gateway host:port (--execution-driver=openshell)")
	fs.StringVar(&c.openshellTLSDir, "openshell-tls-dir", "", "directory with tls.crt, tls.key and ca.crt for mTLS; empty connects without TLS")
	fs.StringVar(&c.installMark, "install-mark", "", "this install's random mark (the chart's koinon-install-mark Secret), which labels the OpenShell objects it makes; empty turns the ownership checks off")
	fs.StringVar(&c.runtimeClass, "runtime-class", "", "sandbox runtime class (ADR 0045: kata)")
	fs.StringVar(&c.openshellGateway, "openshell-gateway-id", execution.DefaultGatewayID, "OpenShell's gateway_id, which names the workspace namespaces")
	fs.BoolVar(&c.sandboxObserver, "sandbox-observer", false, "read the pods of sandboxes that never became ready, to say why (ADR 0078); needs the chart's observer ClusterRole")
	fs.StringVar(&c.sandboxObserverClusterRole, "sandbox-observer-cluster-role", "", "the observer ClusterRole, and the name of the RoleBinding to it in each workspace namespace")
	fs.StringVar(&c.sandboxObserverServiceAccount, "sandbox-observer-service-account", "", "the reconciler's ServiceAccount, the subject of those RoleBindings")
	fs.BoolVar(&c.sandboxNetworkPolicy, "sandbox-network-policy", false, "apply a default-deny NetworkPolicy in each OpenShell workspace namespace (spike 8.15, ADR 0045)")
	fs.StringVar(&c.sandboxNetworkPolicyName, "sandbox-network-policy-name", "", "name of the default-deny NetworkPolicy in each workspace namespace")
	fs.BoolVar(&c.sandboxLimitRange, "sandbox-limit-range", false, "apply a LimitRange in each OpenShell workspace namespace so the supervisor and init containers are sized (#76)")
	fs.StringVar(&c.sandboxLimitRangeName, "sandbox-limit-range-name", "", "name of the LimitRange in each workspace namespace")
	c.gatewayMode = project.GatewayStandalone
	fs.Var(&c.gatewayMode, "gateway-mode", "standalone or kubernetes")
	fs.StringVar(&c.gatewayURL, "gateway-url", "", "agentgateway's LLM listener URL as sandboxes reach it; the reconciler also sends its reload probe there")
	fs.StringVar(&c.gatewayModelURL, "gateway-model-url", "", "koinon-gateway's model listener URL as sandboxes reach it (gateway.model.driver=koinon); required with --execution-driver=substrate, where agent model calls go there and the listener checks the actor JWT (issue #1489)")
	fs.StringVar(&c.gatewayMCPURL, "gateway-mcp-url", "", "koinon-gateway's MCP listener URL as sandboxes reach it (gateway.mcp.driver=koinon): agent sandboxes may send /mcp there and not to agentgateway, and the MCP prober lists tools there; empty: agentgateway serves /mcp")
	fs.StringVar(&c.gatewayConfigMap, "gateway-config-map", "", "ConfigMap holding the standalone agentgateway config; created when missing")
	fs.StringVar(&c.gatewayDeployment, "gateway-deployment", "", "standalone agentgateway Deployment that owns the ConfigMap when the reconciler creates it")
	fs.StringVar(&c.gatewayStatsURL, "gateway-stats-url", "", "agentgateway stats URL, to detect rejected configs")
	fs.StringVar(&c.gatewayName, "gateway-name", "", "name of Koinon's Gateway in kubernetes mode")
	fs.StringVar(&c.gatewayClass, "gateway-class", "agentgateway", "GatewayClass of agentgateway's controller in kubernetes mode")
	fs.IntVar(&c.gatewayPort, "gateway-port", 0, "agentgateway LLM listener port in the rendered config")
	fs.StringVar(&c.gatewayDBURL, "gateway-database-url", "", "agentgateway budget store URL in the rendered config")
	fs.StringVar(&c.providerKeysSecret, "provider-keys-secret", "", "Secret that receives the opened provider keys for agentgateway")
	fs.StringVar(&c.providerKeysDir, "provider-keys-dir", "", "directory where agentgateway mounts the provider keys Secret")
	fs.StringVar(&c.mcpKeysSecret, "mcp-keys-secret", "", "Secret that receives the MCP credential files and CA bundles, apart from the provider keys; empty: they go to the provider keys Secret")
	fs.BoolVar(&c.mcpSealed, "gateway-mcp-sealed", false, "serve sealed (v2) MCP credentials: koinon-gateway serves every MCP path (gateway.mcp.driver=koinon)")
	fs.StringVar(&c.egressURL, "gateway-egress-url", "",
		"koinon-gateway's egress listener as sandboxes reach it (#1086 part C2); with it the sandbox of an agent with a code-host grant may send git to the forge routes there. Needs --gateway-mcp-sealed")
	fs.StringVar(&c.mcpKeysDir, "mcp-keys-dir", "", "directory where the gateway pods mount the MCP credentials Secret, for the rendered config; empty: --provider-keys-dir")
	fs.StringVar(&c.kekDir, "kek-dir", "", "directory with the mounted key-encryption keys Secret (files named by KEK ID plus \"active\")")
	fs.StringVar(&c.accessLogOTLP, "gateway-access-log-otlp", "",
		"host:port of koinon-api's OTLP/HTTP receiver, where agentgateway exports its access log for the spend ledger; empty exports nothing")
	fs.StringVar(&c.otlpTokenFile, "gateway-access-log-otlp-token-file", "",
		"file, as the standalone gateway pod sees it, with the bearer token the OTLP receiver requires; agentgateway reads it and sends it with the access log")
	fs.StringVar(&c.otlpTokenSecret, "gateway-access-log-otlp-token-secret", "",
		"Secret (key token) with the bearer token the OTLP receiver requires, for kubernetes mode: the agentgateway controller reads it and hands it to the proxy")
	fs.StringVar(&c.metricsAddr, "metrics-addr", metrics.DefaultPort, "listen address of /metrics (Prometheus); empty disables it")
	c.kekWrapping.Flags(fs)
	fs.StringVar(&c.healthAddr, "health-addr", ":8082", "listen address of /healthz and /readyz (not ready until the key-encryption keys are loaded and the schema version is supported); empty disables it")
	fs.StringSliceVar(&c.agentEnvAllowed, "agent-environment-allowed-hosts", nil, "exact hosts and *.suffix globs an agent may add to its network access without a human (ADR 0129 decision 5)")
	fs.StringSliceVar(&c.agentEnvBlocked, "agent-environment-blocked-hosts", nil, "exact hosts and *.suffix globs that no agent environment entry may reach (ADR 0129 decision 5)")
	fs.BoolVar(&c.agentEnvUnrestricted, "agent-environment-unrestricted", false, "allow the unrestricted level and the host pattern * for an agent (ADR 0129 decision 5)")
	fs.StringVar(&c.egressHosts, "egress-allowed-hosts", "", "comma-separated hosts (optionally host:port) providers and MCP servers may name although they are internal")
	fs.StringVar(&c.allowedHosts, "provider-allowed-hosts", "", "deprecated alias of --egress-allowed-hosts, kept for one release")
	fs.DurationVar(&c.keySettle, "provider-key-settle", 0,
		"how long to wait after writing a new provider key file before applying a gateway config that names it (default 90s in standalone mode: kubelet updates a mounted Secret within about a minute; 2s in kubernetes mode: the controller reads the Secret through the API)")
	fs.DurationVar(&c.archiveAfter, "archive-after", 0, "archive a sandbox (delete it and its volume, home checkpointed) after this long stopped (default 168h; negative turns it off; needs checkpoints)")
	fs.DurationVar(&c.legacyHold, "legacy-cleanup-hold", reconciler.DefaultLegacyHold,
		"how long a legacy kw-<hex> atespace stays after no row names it, so an operator can copy an old home out (issue #1563); 0 turns the hold off and must be set explicitly")
	fs.DurationVar(&c.legacyGrace, "legacy-cleanup-grace", 0,
		"wait after the start of a lead before the first legacy atespace call; set it longer than koinon-agentd's drain deadline plus 30s (default 6m)")
	fs.DurationVar(&c.idleTimeout, "idle-timeout", 0, "stop a sandbox after this long without an active run (default 10m)")
	fs.DurationVar(&c.parkWarm, "park-warm", 0, "keep a sandbox up this long after its run parked on a2a or input_required (default 15m)")
	fs.IntVar(&c.keepWarmPerOrg, "keep-warm-per-org", 0, "keep-warm sandboxes an org may have (default 0: none; a negative value grants none too)")
	fs.IntVar(&c.maxRecreates, "max-recreates-per-pass", 0, "sandboxes that may be recreated at once with a changed spec, such as a new supervisor image; the allowance comes back at this many per resync interval (default 4; negative is no cap)")
	fs.StringVar(&c.openshellConfigNS, "openshell-config-namespace", "", "namespace of OpenShell's gateway ConfigMap, to read its supervisor image")
	fs.StringVar(&c.openshellConfigMap, "openshell-config-map", "", "OpenShell's gateway ConfigMap (<fullname>-config); empty leaves the supervisor image out of the sandbox spec hash")
	fs.IntVar(&c.sandboxJobs, "sandbox-jobs", 0, "sandbox start/stop jobs that run at once (default 8)")
	fs.DurationVar(&c.resyncInterval, "resync-interval", 0, "time between passes without a wake-up (default 30s)")
	restorehold.Flag(fs, &c.restoreHold)
	fs.StringVar(&c.recoveryPolicy, "recovery-policy", "", "this release's ValidatingAdmissionPolicy for PlatformAdminRecovery requests; with --recovery-binding it turns the request handler on (issue #512)")
	fs.StringVar(&c.recoveryBinding, "recovery-binding", "", "the binding of --recovery-policy")
	fs.BoolVar(&c.checkpointsReadOnly, "checkpoints-read-only", false, "restore-only checkpoints (checkpoints.readOnly; ADR 0110 decision 4): koinon-agentd writes no backup, so a recreation uses the newest complete snapshot or is blocked with that reason, and nothing waits for a backup")
	fs.BoolVar(&c.checkpoints, "checkpoints", false, "stop, recreate and restore sandboxes around home checkpoints (koinon-agentd writes them; ADR 0032)")
	fs.StringVar(&c.homeRetention, "home-retention", "", "home volume on archive: delete or retain (default delete)")
	fs.StringVar(&c.clusterDomain, "cluster-domain", "", "the cluster's DNS domain (chart value clusterDomain); the connector URL check accepts a Service name only in its full <service>.<namespace>.svc.<domain> form (default cluster.local)")
	fs.StringVar(&c.githubAPIURL, "github-api-url", "", "GitHub REST API base URL for minting installation tokens (default https://api.github.com)")
	fs.StringVar(&c.mcpGuardURL, "mcp-guard-url", "", "koinon-api's MCP leak guard as agentgateway reaches it, http://host:port (ADR 0091); empty makes the gateway refuse every call to an org's MCP server")
	fs.StringVar(&c.mcpAskURL, "mcp-ask-url", "", "base URL of koinon-api's approval-gated MCP proxy as agentgateway reaches it; empty offers no ask-tier tools of org MCP servers")
	fs.StringVar(&c.koinonToolsURL, "koinon-tools-url", "", "URL of Koinon's own agent tools (ask_user) MCP server as agentgateway reaches it; empty offers no ask_user")
	fs.StringVar(&c.githubToolsURL, "github-tools-url", "", "URL of the GitHub tools MCP server as agentgateway reaches it; empty serves no GitHub tools")
}

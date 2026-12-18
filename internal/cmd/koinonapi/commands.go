// SPDX-License-Identifier: Apache-2.0

package koinonapi

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/stateracloud/koinon/internal/auth"
	"github.com/stateracloud/koinon/internal/cli"
	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/probelimit"
	"github.com/stateracloud/koinon/internal/restorehold"
	"github.com/stateracloud/koinon/internal/sandboxres"
)

// NewRootCommand is koinon-api's command tree (ADR 0088). Every command declares its own flags and
// the ones it requires, so a check that only the server needs cannot reach "migrate"; the chart's
// contract test (test/chartsmoke) builds this tree to check what each rendered container passes.
// Settings come from the flag, then KOINON_<FLAG>, then the default (internal/cli).
func NewRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "koinon-api",
		Short: "Koinon's API server and operator commands",
		Long: "koinon-api serves the Koinon API and web UI (serve, also what runs without a subcommand), " +
			"applies the database migrations (migrate), checks the install prerequisites (preflight), " +
			"creates generated Secrets (ensure-secrets), publishes the image cache CA to Substrate (imagecache-ca), wraps new KEKs with a KMS (key-admin) and offers the operator " +
			"tools (keys, audit, org-limits, prices, model-metadata, restore).\n\n" +
			"Every flag can also be set by an environment variable: KOINON_ plus the flag name in upper case with " +
			"dashes as underscores (--database-url is KOINON_DATABASE_URL). Secrets are read from files, never from flags.",
	}
	v := cli.NewViper()
	// The config file (KOINON_CONFIG, the chart's config.yaml) is optional here: only the sections that are
	// not flags are read from it (sandboxResources); every flag still takes its value from the environment.
	cli.ConfigFile(root, v)
	// The API pod's environment is also the one of "kubectl exec ... koinon-api keys status", which
	// reads KOINON_KEK_ACTIVE_PERIOD (--kek-active-period of the keys commands); serve ignores it.
	cli.AllowEnv(root, "KOINON_MEMORY_LIMIT_BYTES", "KOINON_KEK_ACTIVE_PERIOD")
	cli.DefaultTo(root, "serve")
	root.AddCommand(newServeCommand(v), newMigrateCommand(), newPreflightCommand(), newSubstrateCommand(), newEnsureSecretsCommand(), newImageCacheCACommand(),
		newAuditCommand(), newKeysCommand(), newKeyAdminCommand(), newCheckpointsCommand(), newPricesCommand(), newModelMetadataCommand(), newOrgLimitsCommand(), newUsersCommand(), newRunEvidenceCommand(), newRestoreCommand())
	return root
}

// databaseFlag registers --database-url. DATABASE_URL, as the dev manifests set it, is its alias.
func (c *config) databaseFlag(fs *pflag.FlagSet) {
	fs.StringVar(&c.databaseURL, "database-url", "", "Postgres connection string")
}

func (c *config) durableFlag(fs *pflag.FlagSet, usage string) {
	fs.BoolVar(&c.durable, "durable", false, usage)
}

// restoreHoldFlag registers --restore-hold (issue #462).
func (c *config) restoreHoldFlag(fs *pflag.FlagSet) { restorehold.Flag(fs, &c.restoreHold) }

func (c *config) waitFlag(fs *pflag.FlagSet) {
	fs.DurationVar(&c.wait, "wait", 5*time.Minute, "how long migrations wait for the database to come up")
}

func newServeCommand(v *viper.Viper) *cobra.Command {
	var c config
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the API, the web UI and the listeners beside them",
		Long: "Serves the API and web UI on --addr. It also serves the GitHub connector's MCP tools on --tools-addr, " +
			"a separate listener that only koinon-gateway may reach: the tools trust the gateway's agent header, so the " +
			"listener must never be exposed through the API's Service or ingress.",
		Args: cobra.NoArgs,
		PreRunE: func(*cobra.Command, []string) error {
			// Only the server opens the OTLP receiver; "migrate" (the chart's migrate Job, which
			// mounts no token) must not need its token.
			if c.otlpAddr != "" && c.gatewayTokenAudience == "" {
				return errors.New("--gateway-token-audience is required with --otlp-addr: the gateway paths of the OTLP receiver take only the projected token of a gateway pod (pass --otlp-addr= to turn the receiver off)")
			}
			if c.otlpAddr != "" && len(splitList(c.gatewayServiceAccounts)) == 0 {
				return errors.New("--gateway-service-accounts is required with --otlp-addr: it names the ServiceAccounts of the koinon-gateway Deployments (pass --otlp-addr= to turn the receiver off)")
			}
			if (c.gatewayEgressProbeURL == "") != (c.gatewayEgressProbeKeyFile == "") {
				return errors.New("--gateway-egress-probe-url and --gateway-egress-probe-key-file go together: the probe route of koinon-gateway takes the platform probe key")
			}
			if (c.gatewaySignInURL == "") != (c.gatewaySignInKeyFile == "") {
				return errors.New("--gateway-signin-url and --gateway-signin-key-file go together: the sign-in listener of koinon-gateway takes the sign-in key")
			}
			if c.mcpSignIn && c.gatewaySignInURL == "" {
				return errors.New("--mcp-signin needs --gateway-signin-url: koinon-gateway redeems the code of a sign-in and holds its tokens")
			}
			if err := probelimit.Validate(c.outwardProbeLimit); err != nil {
				return fmt.Errorf("--outward-probe-limit: %w", err)
			}
			if c.mcpSignInCAFile != "" && !c.mcpSignIn {
				return errors.New("--mcp-signin-ca-file needs --mcp-signin: only the calls of an MCP sign-in use it")
			}
			if _, err := ledgerResolver(c.unpricedFallback); err != nil {
				return err
			}
			if c.otlpAddr != "" && c.otlpTracesTokenDir == "" {
				return errors.New("--otlp-traces-token-dir is required with --otlp-addr: /v1/traces has its own bearer token, held only by koinon-agentd (pass --otlp-addr= to turn the receiver off)")
			}
			if c.oidcIssuer == "" {
				mappings, err := auth.ParseGroupMappings(c.defaultOrgGroups)
				if err != nil {
					return err
				}
				if len(mappings) > 0 {
					return errors.New("--default-org-group-mappings needs --oidc-issuer-url")
				}
				if c.oidcPlatformAdmins != "" {
					return errors.New("--oidc-platform-admin-groups needs --oidc-issuer-url")
				}
			}
			if c.oidcRedirectURL == "" && c.publicURL != "" {
				c.oidcRedirectURL = strings.TrimRight(c.publicURL, "/") + "/auth/oidc/callback"
			}
			if err := c.resolvePassportIssuer(); err != nil {
				return err
			}
			policy, err := sandboxres.FromConfig(func(key string, out any) error { return v.UnmarshalKey(key, out) })
			if err != nil {
				return err
			}
			c.sandboxResources = policy
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			c.flags = cmd.Flags()
			return serve(cmd.Context(), c)
		},
	}
	c.serveFlags(cmd.Flags())
	cli.EnvAlias(cmd, "database-url", "DATABASE_URL")
	cli.EnvAlias(cmd, "secrets-namespace", "POD_NAMESPACE")
	mustRequire(cmd, "database-url")
	return cmd
}

func newMigrateCommand() *cobra.Command {
	var (
		c                                                    config
		grantsOnly, requireWriter, waitGateway, requireMCPV2 bool
	)
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Apply the database migrations and exit",
		Long: "Waits for the database, applies the pending migrations and exits; the Helm chart runs it as a hook Job " +
			"with the migration role (ADR 0060). It creates the DBOS tables only with --durable. With --grants-only it " +
			"applies no migration: it waits for the install audit writer role and grants it its privileges, as the " +
			"chart's post-upgrade hook does for a CloudNativePG cluster (ADR 0100 decision 1.1a).",
		Args: cobra.NoArgs,
		PreRunE: func(*cobra.Command, []string) error {
			if grantsOnly && c.durable {
				return errors.New("--grants-only and --durable are exclusive: --grants-only applies no migration")
			}
			if grantsOnly && requireWriter {
				return errors.New("--grants-only and --require-install-writer are exclusive: --grants-only waits for the role")
			}
			if waitGateway && !grantsOnly {
				return errors.New("--wait-gateway-role needs --grants-only")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return migrate(cmd.Context(), c.databaseURL, c.wait, migrateOptions{durable: c.durable, grantsOnly: grantsOnly, requireWriter: requireWriter, waitGateway: waitGateway, requireMCPV2: requireMCPV2})
		},
	}
	c.databaseFlag(cmd.Flags())
	fs := cmd.Flags()
	fs.DurationVar(&c.wait, "wait", 5*time.Minute, "how long migrations wait for the database to come up "+
		"(with --grants-only: for the database, the install audit writer role and its tables)")
	c.durableFlag(fs, "also create the DBOS runtime's tables (needed when the API runs with --durable; ADR 0066)")
	fs.BoolVar(&grantsOnly, "grants-only", false, "apply no migration; wait for the install audit writer role and grant it "+
		"its privileges (the chart's post-upgrade hook in CloudNativePG mode)")
	fs.BoolVar(&requireWriter, "require-install-writer", false, "fail when the install audit writer role does not exist, "+
		"instead of warning (the chart passes it on an external database, where nothing creates the role later; ADR 0100 decision 1.1a). It runs before any migration")
	fs.BoolVar(&requireMCPV2, "require-mcp-v2", true, "refuse to migrate while any stored MCP credential is still envelope v1, which no component of this release serves "+
		"(run keys seal-mcp at the required stop, v0.1.0-rc.41, first; ADR 0097 12.5 step 3). --require-mcp-v2=false migrates anyway: each such server then stays unserved until keys seal-mcp moves it")
	fs.BoolVar(&waitGateway, "wait-gateway-role", false, "with --grants-only: also wait for the Koinon MCP gateway's group role and grant it "+
		"(the chart always passes it, so a new CloudNativePG managed role is granted before the hook ends)")
	cli.EnvAlias(cmd, "database-url", "DATABASE_URL")
	mustRequire(cmd, "database-url")
	return cmd
}

// mustRequire marks flags required. A required flag may come from the environment: cli.Resolve
// runs before cobra's check.
func mustRequire(cmd *cobra.Command, names ...string) {
	for _, n := range names {
		if err := cmd.MarkFlagRequired(n); err != nil {
			panic(fmt.Sprintf("%s: %v", cmd.Name(), err))
		}
	}
}

// resolvePassportIssuer sets the issuer of the agent passports (ADR 0073 amendment 2026-12-14, D6): --passport-issuer,
// which must be an origin, else the origin of --public-url, else none.
func (c *config) resolvePassportIssuer() error {
	switch {
	case c.passportIssuer != "" && passport.IssuerOf(c.passportIssuer) != c.passportIssuer:
		return fmt.Errorf("--passport-issuer %q must be an origin: an http or https URL with a host and nothing after it", c.passportIssuer)
	case c.passportIssuer == "":
		c.passportIssuer = passport.IssuerOf(c.publicURL)
	}
	return nil
}

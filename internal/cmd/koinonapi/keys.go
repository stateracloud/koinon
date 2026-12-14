// SPDX-License-Identifier: Apache-2.0

package koinonapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/cli"
	"github.com/stateracloud/koinon/internal/installid"
	"github.com/stateracloud/koinon/internal/keyset"
	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/passportmint"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/secretstore/wrapping"
)

type keysOptions struct {
	probeTimeout                                        time.Duration
	dbURL, kekSecret, kekDir, namespace, kubeconfig, id string
	period                                              time.Duration
	yes                                                 bool
	// allowRetired lets import add KEKs that keys retire removed, inactive.
	allowRetired bool
	// noDatabase lets import run without --database-url, skipping the retired-KEK check.
	noDatabase bool
	// recordStarted writes the .started audit event of rewrap and reencrypt.
	recordStarted bool
	// in is what import reads.
	in io.Reader
	// all and agents choose the agents of new-repositories.
	all    bool
	agents []string
	// wrapping is how the KEKs are wrapped; zero is the default local Secret-held KEK.
	wrapping wrapping.Config
	// org and dryRun are the flags of seal-mcp.
	org    string
	dryRun bool
	// emergency is the flag of passport-rotate.
	emergency bool
}

// prompterFor decides whether a keys command may ask the person (cli.PrompterFor); tests replace it.
var prompterFor = cli.PrompterFor

// oneOrPrompt accepts a missing ID: on a terminal the command asks for it. PreRunE rejects a missing
// ID when it cannot ask, with the error ExactArgs(1) gives.
func oneOrPrompt(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return cobra.ExactArgs(1)(cmd, args)
}

// newKeysCommand is "koinon-api keys", the key-encryption key (KEK) tool.
func newKeysCommand() *cobra.Command {
	var o keysOptions
	keys := &cobra.Command{
		Use:   "keys",
		Short: "Manage the key-encryption keys (KEKs)",
		Long:  "Run it in a koinon-api pod: kubectl exec deploy/koinon-api -- koinon-api keys status",
	}
	pf := keys.PersistentFlags()
	pf.StringVar(&o.dbURL, "database-url", "", "Postgres connection string (add, activate, status, verify, rewrap, retire, reencrypt, forget, new-repositories and, when given, import; every command for the install ID that KMS-wrapped KEKs are bound to)")
	pf.StringVar(&o.kekSecret, "kek-secret", "", "name of the KEK Secret; the key set is read and changed through the Kubernetes API")
	pf.StringVar(&o.kekDir, "kek-dir", "", "mounted KEK directory, read-only; used when --kek-secret is not set")
	pf.StringVar(&o.namespace, "namespace", "", "namespace of the KEK Secret")
	pf.StringVar(&o.kubeconfig, "kubeconfig", "", "kubeconfig file; empty uses the in-cluster config")
	pf.DurationVar(&o.period, "kek-active-period", keyset.DefaultActivePeriod, "status warns when the active KEK is older than this")
	pf.DurationVar(&o.probeTimeout, "probe-timeout", 0, "how long new-repositories and forget wait for koinon-agentd to check the storage before they refuse (default 2m plus 250ms per agent)")
	o.wrapping.Flags(pf)
	cli.EnvAlias(keys, "database-url", "DATABASE_URL")
	cli.EnvAlias(keys, "namespace", "POD_NAMESPACE")

	sub := func(use, short string, args cobra.PositionalArgs, needsDB bool) *cobra.Command {
		name, _, _ := strings.Cut(use, " ")
		return &cobra.Command{
			Use: use, Short: short, Args: args,
			PreRunE: func(cmd *cobra.Command, args []string) error {
				// A missing ID is for the person to pick, if there is one to ask (the flags and
				// KOINON_NO_INPUT are resolved by now); otherwise it is the error ExactArgs gives.
				if len(args) == 0 && strings.Contains(use, " ") && prompterFor(cmd) == nil {
					return cobra.ExactArgs(1)(cmd, args)
				}
				if needsDB && o.dbURL == "" {
					return errors.New("--database-url is required")
				}
				return nil
			},
			RunE: func(cmd *cobra.Command, args []string) error {
				o.in = cmd.InOrStdin()
				return runKeys(cmd.Context(), o, name, args, cmd.OutOrStdout(), prompterFor(cmd))
			},
		}
	}
	confirmed := func(c *cobra.Command) *cobra.Command {
		c.Flags().BoolVar(&o.yes, "yes", false, "on a terminal, do not ask for confirmation")
		return c
	}
	withAllowRetired := func(c *cobra.Command) *cobra.Command {
		c.Flags().BoolVar(&o.allowRetired, "allow-retired", false, "add KEKs that keys retire removed (an old backup holds them), inactive; they never become active. Retired means a keys.retire event is in the audit chain: a retire whose event was lost, or a database restored from before the retire, is not seen")
		c.Flags().BoolVar(&o.noDatabase, "no-database", false, "run import without --database-url: the retired-KEK check is skipped, with a warning (import refuses without a database otherwise)")
		return c
	}
	// The per-row loop of rewrap and reencrypt is not atomic, so it may also record its start (ADR 0100
	// decision 3): a run that dies half way then shows in the install audit log.
	started := func(c *cobra.Command) *cobra.Command {
		c.Flags().BoolVar(&o.recordStarted, "record-started", false, "also write a keys."+c.Name()+".started install audit event before the run, so a run that dies half way shows")
		return c
	}
	add := sub("add", "Generate a new KEK (not active yet)", cobra.NoArgs, true)
	newRepos := confirmed(sub("new-repositories", "After a compromise: give agents new home repositories (new master keys) seeded with their newest checkpoint, and drop the older checkpoints", cobra.NoArgs, true))
	newRepos.Flags().BoolVar(&o.all, "all", false, "every agent with a home repository")
	newRepos.Flags().StringSliceVar(&o.agents, "agent", nil, "an agent ID (repeat it, or separate IDs with commas)")
	newRepos.MarkFlagsMutuallyExclusive("all", "agent")
	newRepos.MarkFlagsOneRequired("all", "agent")
	sealMCP := confirmed(sub("seal-mcp", "Seal every stored v1 MCP credential to the active gateway recipient key (envelope v2); idempotent, resumable, safe to rerun; run it with --dry-run first (ADR 0097 12.5 step 2)", cobra.NoArgs, true))
	sealMCP.Flags().StringVar(&o.org, "org", "", "move only the credentials of this org (a UUID)")
	sealMCP.Flags().BoolVar(&o.dryRun, "dry-run", false, "open every credential that would move and report the counts; write nothing")
	add.Flags().StringVar(&o.id, "id", "", "the new KEK's ID (default kek-YYYYMMDD-xxxx)")
	// passport-rotate needs no KEK: it only revokes the published passport signing keys (ADR 0073 P1.9).
	passportRotate := confirmed(&cobra.Command{
		Use:   "passport-rotate",
		Short: "After a leak of a passport signing key or of the gateway key: revoke every published passport signing key (needs --emergency); koinon-gateway then makes a new key that signs at once",
		Long: "With --emergency, set every published passport signing key (next, current and previous) to revoked and write one " +
			"install audit event. While it can read the key table, each koinon-gateway copy finds the change within 30 s, drops its " +
			"cached passports and makes a new key that signs at once. A receiver accepts an old passport until it reads the new JWK set again (at most 300 s). " +
			"After a leak of the gateway key, rotate the gateway key first. Without --emergency it does nothing: koinon-gateway " +
			"rotates the keys on its schedule.",
		Args: cobra.NoArgs,
		PreRunE: func(*cobra.Command, []string) error {
			if !o.emergency {
				return errors.New("passport-rotate runs only with --emergency: koinon-gateway rotates the passport signing keys on its schedule")
			}
			if o.dbURL == "" {
				return errors.New("--database-url is required")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runPassportRotate(cmd.Context(), o, cmd.OutOrStdout(), prompterFor(cmd))
		},
	})
	passportRotate.Flags().BoolVar(&o.emergency, "emergency", false, "revoke every published passport signing key now")
	// passport-pairwise-rotate needs the KEK: the pairwise secret is sealed under it (ADR 0073 P4.7).
	pairwiseRotate := confirmed(sub("passport-pairwise-rotate",
		"After a leak of the passport pairwise secret: make a new secret with the next version; every pairwise subject and claim ID changes from the next passport",
		cobra.NoArgs, true))
	pairwiseRotate.Long = "Make a new passport pairwise secret with the next version (v2 after the first) and write one install audit event. " +
		"From the next passport, every pairwise subject and claim ID at every org server changes, so receivers see new subjects " +
		"and must map them again. Koinon's own tool servers get the internal IDs and see no change. Use it only after a leak of the secret: " +
		"it does not rotate on a schedule."
	keys.AddCommand(
		sub("status", "List the KEKs, the active one and the values each wraps", cobra.NoArgs, true),
		add,
		confirmed(sub("activate [ID]", "Make a KEK the one that wraps new data keys; needs --database-url to record it (on a terminal, pick it from a list without ID)", oneOrPrompt, true)),
		started(confirmed(sub("rewrap", "Wrap every stored data key under the active KEK (payloads are not decrypted)", cobra.NoArgs, true))),
		confirmed(sub("retire [ID]", "Remove a KEK; refuses while any value uses it (on a terminal, pick it from a list without ID)", oneOrPrompt, true)),
		started(confirmed(sub("reencrypt", "Seal every value again under a new data key (the compromise path)", cobra.NoArgs, true))),
		confirmed(sub("forget [ID]", "Give up on a lost KEK: mark every value it sealed as lost and start new home repositories (on a terminal, pick it from a list without ID)", oneOrPrompt, true)),
		newRepos,
		sealMCP,
		passportRotate,
		pairwiseRotate,
		sub("verify", "Open every sealed value with the key set and report what does not open, and count the MCP credentials, MCP sign-ins and pending sign-in flows; read-only (the check after a restore)", cobra.NoArgs, true),
		sub("compare", "Read the output of keys status of another install from standard input and check that this key set holds its KEKs with the same fingerprints and the same active KEK; only IDs and fingerprints cross (the check before and after a restore into a fresh namespace)", cobra.NoArgs, false),
		sub("export", "Print the key set as a Secret manifest, the KEK backup (redirect it into a file; restore it with import)", cobra.NoArgs, false),
		withAllowRetired(confirmed(sub("import", "Read a KEK backup (the output of export) from standard input and merge it into the KEK Secret: adds its KEKs, makes its active KEK active, removes none, refuses KEKs that keys retire removed (see --allow-retired); needs --yes; the restore, run through kubectl exec as koinon-api's identity", cobra.NoArgs, false))),
	)
	return keys
}

func runKeys(ctx context.Context, o keysOptions, cmd string, rest []string, out io.Writer, prompt *cli.Prompter) error {
	var store keyset.Store
	// These commands run in the koinon-api pod, so they are a service: with the default local KEK
	// they add keys as before; with an opted-in KMS, only the key-admin Job adds them.
	// KMS-wrapped KEKs are bound to the install ID in the database (old issue 615), and the bound-only marker
	// is there too: every command that opens them, export too, reads both there, and only when such
	// a KEK is opened. Without a database a KMS KEK stored unbound does not open (fail closed).
	var pool *pgxpool.Pool
	boundOnly := secretstore.UnreadableBoundOnly(errors.New("no --database-url to read the bound-only marker from"))
	if o.dbURL != "" {
		var err error
		if pool, err = pgxpool.New(ctx, o.dbURL); err != nil {
			return fmt.Errorf("connect to postgres: %w", err)
		}
		defer pool.Close()
		boundOnly = installid.BoundOnlySource(pool)
	}
	wrappers, err := wrapping.New(ctx, o.wrapping, wrapping.Service, boundOnly)
	if err != nil {
		return err
	}
	if pool != nil {
		wrappers = wrappers.WithInstallID(installid.Source(pool))
	}
	switch {
	case o.kekSecret != "":
		if o.namespace == "" {
			return errors.New("--namespace (or $POD_NAMESPACE) is required with --kek-secret")
		}
		client, err := keysKubeClient(o.kubeconfig)
		if err != nil {
			return err
		}
		store = keyset.KubeStore{Client: client, Namespace: o.namespace, Name: o.kekSecret, Wrappers: wrappers}
	case o.kekDir != "":
		store = keyset.DirStore{Dir: o.kekDir, Wrappers: wrappers}
	default:
		return errors.New("set --kek-secret or --kek-dir")
	}

	tool := &keyset.Tool{AllowRetired: o.allowRetired, NoDatabase: o.noDatabase, Store: store, Out: out, In: o.in, ActivePeriod: o.period, Prompt: prompt, Yes: o.yes, RecordStarted: o.recordStarted, SecretName: o.kekSecret, Wrappers: wrappers, ProbeTimeout: o.probeTimeout}
	// activate uses the database to record the activation and to show, in its picker, the values each KEK wraps.
	// With the database, every command that changes the key set also records it in the install audit chain
	// (actor cli, "keys <command>").
	if pool != nil && cmd != "export" {
		tool.Pool = pool
	}
	if pool != nil {
		// add refuses an ID the database still carries; a missing table fails closed (not migrated yet).
		tool.UsedID = func(ctx context.Context, id string) (bool, error) { return kekIDUsedYet(ctx, pool, id) }
	}
	switch cmd {
	case "seal-mcp":
		return tool.SealMCP(ctx, keyset.SealMCPOptions{Org: o.org, DryRun: o.dryRun})
	case "status":
		return tool.Status(ctx)
	case "add":
		return tool.Add(ctx, o.id)
	case "activate":
		return tool.Activate(ctx, firstOrEmpty(rest))
	case "rewrap":
		return tool.Rewrap(ctx)
	case "retire":
		return tool.Retire(ctx, firstOrEmpty(rest))
	case "reencrypt":
		return tool.Reencrypt(ctx)
	case "forget":
		return tool.Forget(ctx, firstOrEmpty(rest))
	case "new-repositories":
		return tool.NewRepositories(ctx, o.all, o.agents)
	case "verify":
		return tool.Verify(ctx)
	case "compare":
		return tool.Compare(ctx)
	case "export":
		return tool.Export(ctx)
	case "import":
		return tool.Import(ctx)
	case "passport-pairwise-rotate":
		return runPairwiseRotate(ctx, o, store, pool, out, prompt)
	}
	return fmt.Errorf("unknown keys command %q", cmd)
}

// runPassportRotate is "keys passport-rotate --emergency" (ADR 0073 P1.9). It writes nothing but the key states
// and its install audit event: no State field and no message to the gateway.
func runPassportRotate(ctx context.Context, o keysOptions, out io.Writer, prompt *cli.Prompter) error {
	if prompt != nil && !o.yes {
		ok, err := prompt.Confirm(ctx, "Revoke every published passport signing key?",
			"Passports signed with them stop verifying at Koinon at once, and at a receiver when it reads the JWK set again. "+
				"koinon-gateway makes a new key within 30 s while it can read the key table; until then it signs no passport.")
		if err != nil {
			return err
		}
		if !ok {
			return cli.ErrCancelled
		}
	}
	pool, err := pgxpool.New(ctx, o.dbURL)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer pool.Close()
	kids, err := passportkeys.RevokeAll(ctx, pool, audit.CLI("keys passport-rotate"))
	if err != nil {
		return err
	}
	if len(kids) == 0 {
		_, err = fmt.Fprintln(out, "no passport signing key was published; koinon-gateway makes a new one")
		return err
	}
	for _, kid := range kids {
		if _, err := fmt.Fprintf(out, "revoked %s\n", kid); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(out, "revoked %d passport signing key(s); koinon-gateway makes a new key that signs at once, within 30 s while it can read the key table\n", len(kids))
	return err
}

// runPairwiseRotate is "keys passport-pairwise-rotate" (ADR 0073 P4.7): a new pairwise secret under the active KEK,
// and one install audit event in the same transaction.
func runPairwiseRotate(ctx context.Context, o keysOptions, store keyset.Store, pool *pgxpool.Pool, out io.Writer, prompt *cli.Prompter) error {
	if prompt != nil && !o.yes {
		ok, err := prompt.Confirm(ctx, "Make a new passport pairwise secret?",
			"From the next passport, every pairwise subject and claim ID at every org server changes. Receivers must map them again.")
		if err != nil {
			return err
		}
		if !ok {
			return cli.ErrCancelled
		}
	}
	ks, err := store.Load(ctx)
	if err != nil {
		return err
	}
	defer func() {
		for _, k := range ks.Keys {
			clear(k)
		}
	}()
	ring, err := secretstore.NewKeyring(ks.Keys, ks.Active)
	if err != nil {
		return err
	}
	version, err := passportmint.RotatePairwise(ctx, pool, ring, audit.CLI("keys passport-pairwise-rotate"))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "made passport pairwise secret v%d; from the next passport every pairwise subject and claim ID changes: tell the receivers to map them again\n", version)
	return err
}

func firstOrEmpty(a []string) string {
	if len(a) == 0 {
		return ""
	}
	return a[0]
}

func keysKubeClient(kubeconfig string) (kubernetes.Interface, error) {
	var (
		rc  *rest.Config
		err error
	)
	if kubeconfig != "" {
		rc, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		rc, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("kubernetes config: %w", err)
	}
	return kubernetes.NewForConfig(rc)
}

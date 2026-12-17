// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/stateracloud/koinon/internal/cli"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/installid"
	"github.com/stateracloud/koinon/internal/project"
	"github.com/stateracloud/koinon/internal/sealed/registry"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/secretstore/wrapping"
)

// keysOptions are the flags of every "keys" command: the database, the Secret and the wrapping key.
type keysOptions struct {
	dbURL      string
	secret     string
	namespace  string
	kubeconfig string
	replicas   int
	wait       time.Duration
	waitLoaded time.Duration
	grace      time.Duration
	forgetKey  string
	wrapping   wrapping.Config
}

// newKeysCommand returns "koinon-gateway keys": the lifecycle of the gateway's recipient key (ADR 0097
// decision 12). The chart runs it as the gateway key-admin Job, with its own identity: the only one that
// may encrypt with the gateway's wrapping key, write the Secret of wrapped keys and change the key table.
func newKeysCommand() *cobra.Command {
	o := &keysOptions{}
	root := &cobra.Command{
		Use:   "keys",
		Short: "The gateway's recipient key: init, rotate, activate, retire (the gateway key-admin Job)",
		Long: "The gateway's recipient key is the key koinon-api seals a stored MCP credential to (an HPKE envelope, ADR 0097 decision 12). " +
			"The private key is wrapped by the gateway's own wrapping key (an OpenBao transit key or an AWS KMS key; on the local backend the Secret holds it unwrapped) " +
			"and stored in a Secret that only the gateway mounts. The public key is a row of gateway_recipient_keys.\n\n" +
			"A key moves pending, active, retiring, retired. A key becomes active only after every gateway process reported it loaded.",
		Args: cobra.NoArgs,
	}
	pf := root.PersistentFlags()
	pf.StringVar(&o.dbURL, "database-url", "", "Postgres connection string of the key-admin login (role "+"koinon_gateway_key_admin"+")")
	pf.StringVar(&o.secret, "secret", "", "name of the Secret that holds the wrapped private keys")
	pf.StringVar(&o.namespace, "namespace", "", "namespace of that Secret")
	pf.StringVar(&o.kubeconfig, "kubeconfig", "", "kubeconfig file; empty uses the in-cluster config")
	pf.IntVar(&o.replicas, "replicas", 1, "how many gateway processes must report a pending key loaded before it becomes active")
	pf.DurationVar(&o.wait, "wait", 5*time.Minute, "how long to wait for the database to come up and be migrated")
	o.wrapping.Flags(pf)

	cmds := []*cobra.Command{
		{
			Use:   "init",
			Short: "Make the first key, when there is none, and activate it once the gateways loaded it",
			Long: "Idempotent: with a key already there it only finishes a pending activation. With --wait-loaded it waits for the gateways to load the key; " +
				"without a wait that ends in time it leaves the key pending and says so (run \"keys activate\" later).",
			RunE: func(cmd *cobra.Command, _ []string) error { return o.run(cmd, "init") },
		},
		{
			Use:   "rotate",
			Short: "Add a new key (pending) and activate it once the gateways loaded it; the old key becomes retiring",
			RunE:  func(cmd *cobra.Command, _ []string) error { return o.run(cmd, "rotate") },
		},
		{
			Use:   "activate",
			Short: "Activate the pending key if every gateway process loaded it",
			RunE:  func(cmd *cobra.Command, _ []string) error { return o.run(cmd, "activate") },
		},
		{
			Use:   "retire",
			Short: "Retire each retiring key whose wait is over and that no stored value names; delete its wrapped private key",
			RunE:  func(cmd *cobra.Command, _ []string) error { return o.run(cmd, "retire") },
		},
		{
			Use:   "forget",
			Short: "Give up a lost key: retire it and clear each stored value that only it opens (ADR 0097, amendment of 2026-12-17)",
			Long: "A key is lost when its wrapped private key is no longer in the Secret. The command refuses a key whose entry is still there, whatever the KMS answers, " +
				"and a Secret that it cannot read. It retires the key and clears what only that key opens: MCP credentials (enter them again), MCP sign-ins (sign in again), " +
				"DCR clients (deleted; the next sign-in registers again), the client secrets of admin-entered OAuth clients (enter them again) and passport signing keys (revoked; " +
				"the gateway makes a new one). When no key is active after that, it adds and activates a new key as init does. A second run for the same key changes nothing.",
			RunE: func(cmd *cobra.Command, _ []string) error { return o.run(cmd, "forget") },
		},
		{
			Use:   "status",
			Short: "List the keys, their states, which gateway processes loaded them, and what each key seals: MCP credentials, State envelopes, MCP sign-ins, OAuth clients and passport signing keys",
			RunE:  func(cmd *cobra.Command, _ []string) error { return o.run(cmd, "status") },
		},
	}
	for _, c := range cmds {
		c.Args = cobra.NoArgs
		root.AddCommand(c)
	}
	fc, _, _ := root.Find([]string{"forget"})
	fc.Flags().StringVar(&o.forgetKey, "key-id", "", "the ID of the lost gateway key (gk-…); it is the confirmation")
	for _, name := range []string{"init", "rotate", "forget"} {
		c, _, _ := root.Find([]string{name})
		c.Flags().DurationVar(&o.waitLoaded, "wait-loaded", 0, "how long to wait for every gateway process to load the new key before it is activated; 0 does not wait")
	}
	rc, _, _ := root.Find([]string{"retire"})
	rc.Flags().DurationVar(&o.grace, "grace", gatewaykeys.DefaultRetireGrace, "the wait between a key leaving active and its retirement; it must exceed koinon-api's reload interval")
	cli.EnvAlias(root, "database-url", "DATABASE_URL")
	cli.EnvAlias(root, "namespace", "POD_NAMESPACE")
	root.AddCommand(o.resealCommand())
	return root
}

// resealCommand is "keys reseal": the re-seal Job of a rotation (ADR 0097 12.4, ADR 0096 A1.7). It runs under the
// gateway's identity (only the gateway unwraps its keys) and the re-seal database login, which may read and write
// only the columns sealed to the gateway key: the MCP credential, the two sign-in tokens, and the client secret and
// registration access token of an OAuth client.
func (o *keysOptions) resealCommand() *cobra.Command {
	var keyDir, org string
	var dryRun bool
	c := &cobra.Command{
		Use:   "reseal",
		Short: "Seal every stored value that names an older gateway key to the active key: MCP credentials, MCP sign-in tokens, OAuth client secrets",
		Long: "It moves the MCP credentials, the access and refresh tokens of the MCP sign-ins, and the client secrets and registration access tokens of the OAuth clients. " +
			"Idempotent and resumable: a value already sealed to the active key is left alone. Each value is one write that " +
			"changes the row only if it is still the envelope that was read, so a value that the API or a gateway refresh writes meanwhile is not lost; a rerun moves it. " +
			"A revoked sign-in does not change: its tokens are skipped and counted, and the old key retires after koinon-api deletes it. " +
			"When \"keys status\" shows nothing on the old key, \"keys retire\" retires that key. The report holds counts and key IDs, never a value.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.reseal(cmd, keyDir, org, dryRun)
		},
	}
	c.Flags().StringVar(&keyDir, "recipient-key-dir", "", "the mounted Secret with the wrapped gateway recipient keys")
	c.Flags().StringVar(&org, "org", "", "re-seal only the values of this org (a UUID)")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "open every value that would move and report the counts; write nothing (a revoked sign-in counts as a value that would move)")
	return c
}

func (o *keysOptions) reseal(cmd *cobra.Command, keyDir, org string, dryRun bool) error {
	if o.dbURL == "" {
		return errors.New("--database-url is required")
	}
	if keyDir == "" {
		return errors.New("--recipient-key-dir is required")
	}
	ctx, out := cmd.Context(), cmd.OutOrStdout()
	pool, err := waitForPool(ctx, o.dbURL, o.wait)
	if err != nil {
		return err
	}
	defer pool.Close()
	waitCtx, cancel := context.WithTimeout(ctx, o.wait)
	install, err := installid.Wait(waitCtx, pool, 2*time.Second)
	cancel()
	if err != nil {
		return err
	}
	ws, err := wrapping.New(ctx, o.wrapping, wrapping.Service, installid.BoundOnlySource(pool))
	if err != nil {
		return fmt.Errorf("the gateway's key-wrapping key: %w", err)
	}
	l := gatewaykeys.NewLoader(keyDir, pool, ws.WithInstallID(secretstore.StaticInstallID(install)), "reseal", nil)
	l.NoReport = true
	if err := l.Load(ctx); err != nil {
		return fmt.Errorf("load the gateway keys: %w", err)
	}
	rep, err := gatewaykeys.Resealer{DB: pool, Keyring: l.Keyring, Declared: registry.Columns(), Org: org, DryRun: dryRun}.Run(ctx)
	printReseal(out, rep, dryRun)
	return err
}

func printReseal(out io.Writer, rep gatewaykeys.ResealReport, dryRun bool) {
	if dryRun {
		_, _ = fmt.Fprintf(out, "Dry run: %d sealed value(s) would move to gateway key %s. Nothing was written.\n", rep.WouldMove, rep.KeyID)
	} else {
		_, _ = fmt.Fprintf(out, "%d sealed value(s) moved to gateway key %s; %d skipped (changed during the run, run it again); %d failed.\n",
			rep.Moved, rep.KeyID, rep.Skipped, rep.Failed)
	}
	if rep.Revoked > 0 {
		_, _ = fmt.Fprintf(out, "%d token(s) of revoked MCP sign-ins skipped: a revoked sign-in does not change. The old key retires after koinon-api deletes it.\n", rep.Revoked)
	}
	cols := make([]string, 0, len(rep.Columns))
	for c := range rep.Columns {
		cols = append(cols, c)
	}
	sort.Strings(cols)
	for _, c := range cols {
		_, _ = fmt.Fprintf(out, "  %s: %d\n", c, rep.Columns[c])
	}
	from := make([]string, 0, len(rep.From))
	for id := range rep.From {
		from = append(from, id)
	}
	sort.Strings(from)
	for _, id := range from {
		_, _ = fmt.Fprintf(out, "  from %s: %d\n", id, rep.From[id])
	}
	kinds := make([]string, 0, len(rep.Failures))
	for k := range rep.Failures {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		_, _ = fmt.Fprintf(out, "  failed (%s): %d\n", k, rep.Failures[k])
	}
}

func (o *keysOptions) run(cmd *cobra.Command, what string) error {
	switch {
	case o.dbURL == "":
		return errors.New("--database-url is required")
	case what == "forget" && o.forgetKey == "":
		return errors.New("--key-id is required: the ID of the lost gateway key is the confirmation")
	case o.secret == "" || o.namespace == "":
		return errors.New("--secret and --namespace are required")
	}
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	pool, err := waitForPool(ctx, o.dbURL, o.wait)
	if err != nil {
		return err
	}
	defer pool.Close()
	waitCtx, cancel := context.WithTimeout(ctx, o.wait)
	install, err := installid.Wait(waitCtx, pool, 2*time.Second)
	cancel()
	if err != nil {
		return err
	}
	ws, err := wrapping.New(ctx, o.wrapping, wrapping.KeyAdmin, installid.BoundOnlySource(pool))
	if err != nil {
		return err
	}
	ws = ws.WithInstallID(secretstore.StaticInstallID(install))
	rc, err := o.restConfig()
	if err != nil {
		return err
	}
	client, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return fmt.Errorf("kubernetes client: %w", err)
	}
	a := gatewaykeys.Admin{
		DB:       pool,
		Secrets:  gatewaykeys.SecretStore{Client: client, Namespace: o.namespace, Name: o.secret},
		Wrap:     ws,
		Replicas: o.replicas,
		Grace:    o.grace,
		Logf:     func(f string, args ...any) { _, _ = fmt.Fprintf(out, f+"\n", args...) },
		Version:  project.Version,
	}
	switch what {
	case "init", "rotate":
		return o.addAndActivate(ctx, a, what == "rotate", out)
	case "forget":
		return o.forget(ctx, a, out)
	case "activate":
		id, err := a.Activate(ctx)
		return reportActivation(out, id, err)
	case "retire":
		retired, kept, err := a.Retire(ctx)
		for _, id := range retired {
			_, _ = fmt.Fprintf(out, "gateway key %s is retired and its wrapped private key is deleted\n", id)
		}
		for id, why := range kept {
			_, _ = fmt.Fprintf(out, "gateway key %s stays retiring: %s\n", id, why)
		}
		return err
	default:
		return status(ctx, pool, out)
	}
}

// addAndActivate is init and rotate. Init adds a key only when the table has none; rotate adds one
// when no key is pending.
func (o *keysOptions) addAndActivate(ctx context.Context, a gatewaykeys.Admin, rotate bool, out io.Writer) error {
	rows, err := gatewaykeys.List(ctx, a.DB)
	if err != nil {
		return err
	}
	if len(rows) == 0 || rotate {
		if _, err := a.Add(ctx); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(o.waitLoaded)
	for {
		id, err := a.Activate(ctx)
		if errors.Is(err, gatewaykeys.ErrNoPending) {
			_, _ = fmt.Fprintln(out, "no pending gateway key")
			return nil
		}
		if errors.Is(err, gatewaykeys.ErrNotLoaded) && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
				continue
			}
		}
		if errors.Is(err, gatewaykeys.ErrNotLoaded) && o.waitLoaded > 0 {
			// The Job was told to wait for the gateways and they did not load the key in time: fail the
			// Job, so the person sees it. The key stays pending; nothing seals to it.
			return fmt.Errorf("gateway key %s stays pending after %s: %w", id, o.waitLoaded, err)
		}
		return reportActivation(out, id, err)
	}
}

// forget gives up a lost key (gatewaykeys.Admin.Forget). It prints the counts before the change, then what the
// admins and the people do next, and waits like init for the gateways to load a new key when it made one.
func (o *keysOptions) forget(ctx context.Context, a gatewaykeys.Admin, out io.Writer) error {
	if u, err := gatewaykeys.UsageOf(ctx, a.DB, o.forgetKey); err == nil {
		_, _ = fmt.Fprintf(out, "gateway key %s seals: mcp-credentials=%d state-envelopes=%d sign-ins=%d revoked-sign-ins=%d oauth-clients=%d passport-keys=%d registry-logins=%d\n",
			o.forgetKey, u.MCPCredentials, u.StateEnvelopes, u.SignIns, u.RevokedSignIns, u.OAuthClients, u.PassportKeys, u.RegistryLogins)
	}
	res, err := a.Forget(ctx, o.forgetKey)
	if res.StateBefore != "" {
		printForget(out, res)
	}
	if !errors.Is(err, gatewaykeys.ErrNotLoaded) {
		if err == nil && res.NewKeyID != "" {
			_, _ = fmt.Fprintf(out, "gateway key %s is active\n", res.NewKeyID)
		}
		return err
	}
	// The forget is done and a new key is pending: wait for the gateways as init does.
	deadline := time.Now().Add(o.waitLoaded)
	for {
		id, err := a.Activate(ctx)
		if errors.Is(err, gatewaykeys.ErrNotLoaded) && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
				continue
			}
		}
		if errors.Is(err, gatewaykeys.ErrNotLoaded) {
			// Unlike init, no key is active now: koinon-api seals no new MCP credential and a sign-in cannot start.
			// The Job fails, so the operator sees it and runs it again.
			_, _ = fmt.Fprintf(out, "gateway key %s stays pending: %v\n", id, err)
			return fmt.Errorf("no gateway key is active: the new key %s stays pending after %s; run the Job again: %w", id, o.waitLoaded, err)
		}
		return reportActivation(out, id, err)
	}
}

// printForget is the report of a forget: what changed, and which logins the admins and the people enter again.
func printForget(out io.Writer, res gatewaykeys.ForgetResult) {
	if res.NewKeyID != "" {
		defer func() {
			_, _ = fmt.Fprintf(out, "No gateway key was active: gateway key %s is the new key, and it becomes active once every gateway pod loaded it.\n", res.NewKeyID)
		}()
	}
	if res.Already {
		_, _ = fmt.Fprintf(out, "gateway key %s is forgotten already: nothing else changed\n", res.KeyID)
		return
	}
	u := res.Usage
	_, _ = fmt.Fprintf(out, "gateway key %s (%s) is retired as lost.\n", res.KeyID, res.StateBefore)
	_, _ = fmt.Fprintf(out, "  MCP credentials lost: %d. An org admin enters each again on its MCP server page.\n", u.MCPCredentials)
	_, _ = fmt.Fprintf(out, "  MCP sign-ins under the key: %d, of which %d revoked. Each sign-in that was active or needed a sign-in is lost: "+
		"its person signs in again. A revoked sign-in stays until koinon-api deletes it.\n", u.SignIns, u.RevokedSignIns)
	_, _ = fmt.Fprintf(out, "  OAuth clients cleared: %d. A DCR client is deleted and the next sign-in registers again; "+
		"an org admin enters the client secret of an admin-entered client again.\n", u.OAuthClients)
	_, _ = fmt.Fprintf(out, "  Passport signing keys revoked: %d. The gateway makes a new one.\n", u.PassportKeys)
	_, _ = fmt.Fprintf(out, "  Registry logins lost: %d. An org admin enters each again on the package registries page.\n", u.RegistryLogins)
	_, _ = fmt.Fprintf(out, "  State envelopes: %d. koinon-reconciler seals the credentials to the active key; retention deletes the old rows.\n", u.StateEnvelopes)
	_, _ = fmt.Fprintln(out, "  The audit log of each org lists its counts (gateway_key.forget).")
}

func reportActivation(out io.Writer, id string, err error) error {
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(out, "gateway key %s is active\n", id)
		return nil
	case errors.Is(err, gatewaykeys.ErrNoPending):
		_, _ = fmt.Fprintln(out, "no pending gateway key")
		return nil
	case errors.Is(err, gatewaykeys.ErrNotLoaded):
		// Not a failure of the Job: the gateways load a key within a minute of the Secret changing. Run
		// "keys activate" again; the key stays pending and nothing seals to it until then.
		_, _ = fmt.Fprintf(out, "gateway key %s stays pending: %v\n", id, err)
		return nil
	default:
		return err
	}
}

func status(ctx context.Context, pool *pgxpool.Pool, out io.Writer) error {
	rows, err := gatewaykeys.List(ctx, pool)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "no gateway keys")
	}
	for _, r := range rows {
		by, err := gatewaykeys.LoadedBy(ctx, pool, r.KeyID, gatewaykeys.DefaultLoadWindow)
		if err != nil {
			return err
		}
		u, err := gatewaykeys.UsageOf(ctx, pool, r.KeyID)
		if err != nil {
			return err
		}
		state := string(r.State)
		if r.LostAt != nil {
			state += " (lost)"
		}
		_, _ = fmt.Fprintf(out, "%s %s %s loaded-by=%d mcp-credentials=%d state-envelopes=%d sign-ins=%d revoked-sign-ins=%d oauth-clients=%d passport-keys=%d registry-logins=%d\n",
			r.KeyID, r.Recipient, state, len(by), u.MCPCredentials, u.StateEnvelopes, u.SignIns, u.RevokedSignIns, u.OAuthClients, u.PassportKeys,
			u.RegistryLogins)
	}
	return nil
}

func (o *keysOptions) restConfig() (*rest.Config, error) {
	if o.kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", o.kubeconfig)
	}
	rc, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("kubernetes client config: %w", err)
	}
	return rc, nil
}

// waitForPool connects to the database and waits up to wait for it to answer.
func waitForPool(ctx context.Context, dsn string, wait time.Duration) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, errors.New("the connection string does not parse")
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		if err = pool.Ping(waitCtx); err == nil {
			return pool, nil
		}
		select {
		case <-waitCtx.Done():
			pool.Close()
			return nil, fmt.Errorf("connect to postgres: %w", err)
		case <-time.After(2 * time.Second):
		}
	}
}

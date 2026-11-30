// SPDX-License-Identifier: Apache-2.0

package koinonagentd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"

	"github.com/stateracloud/koinon/internal/checkpoint"
	"github.com/stateracloud/koinon/internal/cli"
	"github.com/stateracloud/koinon/internal/homeexport"
)

// newHomeCommand is "koinon-agentd home", the operator's tools for agent homes.
func newHomeCommand() *cobra.Command {
	home := &cobra.Command{
		Use:   "home",
		Short: "Tools for agent homes (platform administrators)",
		Long:  "Run them in a koinon-agentd pod: kubectl exec deploy/koinon-agentd -- koinon-agentd home export ...",
	}
	home.AddCommand(newHomeExportCommand())
	return home
}

// newHomeExportCommand is "koinon-agentd home export" (#1568).
func newHomeExportCommand() *cobra.Command {
	var (
		c                  config
		org, agent, cpID   string
		output             string
		scratchDir, dbURL  string
		checkpointsEnabled bool
	)
	cmd := &cobra.Command{
		Use:   "export --org <uuid> --agent <uuid> [--checkpoint <id>] -o <file|->",
		Short: "Write an agent's home checkpoint as a tar archive",
		Long: "Writes the newest complete home checkpoint of an agent (or the one named with --checkpoint) as a tar " +
			"archive to a file, or to stdout with -o -. It works for active, archived and retained agents, and for agents " +
			"of a legacy atespace: it reads the checkpoint bucket only and never touches the sandbox backend. The archive " +
			"is written only after its content digest matches the checkpoint's record. Each export is audited twice: " +
			"home.export_started before the first byte (when it cannot be written, nothing is exported) and home.exported " +
			"after the last (org, agent, checkpoint, bytes, result; never the contents). A file output is never " +
			"overwritten, also not one that another writer makes during the export.\n\n" +
			"For platform administrators: the command uses the pod's own database, bucket and koinon-api settings (they " +
			"are the pod's environment), so run it with kubectl exec in the koinon-agentd pod. With stdout, " +
			"kubectl exec streams the archive to your terminal: redirect it to a file (kubectl exec ... -- koinon-agentd " +
			"home export ... -o - > home.tar), and do not pass -t.\n\n" +
			"Cost: the export stages the whole home in a directory of its own under --checkpoints-scratch-dir (the run " +
			"driver's emptyDir, which checkpoints.scratchSize sizes with room for one export) and its kopia restore needs " +
			"about 512Mi of memory more than the running pod uses. Run one export at a time, and not while many backups run.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var orgID, agentID, cpUUID pgtype.UUID
			for _, f := range []struct {
				name, v string
				dst     *pgtype.UUID
				must    bool
			}{{"--org", org, &orgID, true}, {"--agent", agent, &agentID, true}, {"--checkpoint", cpID, &cpUUID, false}} {
				if f.v == "" && !f.must {
					continue
				}
				if err := f.dst.Scan(f.v); err != nil || !f.dst.Valid {
					return fmt.Errorf("%s must be a UUID", f.name)
				}
			}
			if output == "" {
				return errors.New("-o/--output is required: a file, or - for stdout")
			}
			if dbURL == "" {
				return errors.New("--database-url is required (or KOINON_DATABASE_URL, or its alias DATABASE_URL)")
			}
			c.checkpointScratch = scratchDir
			// The install without checkpoints fails here, with its own words, before anything is opened.
			if !checkpointsEnabled {
				return homeexport.ErrNoCheckpoints
			}
			tool := &homeexport.Tool{Checkpoints: true}
			if c.pool.SavedWorkURL == "" || c.savedWorkKeyFile == "" {
				return errors.New("--saved-work-url and --saved-work-key-file are required: koinon-api hands out the repository passwords")
			}
			s3, err := c.storage()
			if err != nil {
				return err
			}
			// The export gets its own directory (and with it its own kopia cache, XDG_CACHE_HOME), apart from
			// the run driver's staging in the same emptyDir, and removes it on exit.
			if err := os.MkdirAll(scratchDir, 0o700); err != nil {
				return fmt.Errorf("checkpoint scratch directory: %w", err)
			}
			exportScratch, err := os.MkdirTemp(scratchDir, "home-export-")
			if err != nil {
				return fmt.Errorf("export scratch directory: %w", err)
			}
			defer func() { _ = os.RemoveAll(exportScratch) }()
			c.checkpointScratch = exportScratch
			if err := c.prepareScratch(); err != nil {
				return err
			}
			db, err := pgxpool.New(cmd.Context(), dbURL)
			if err != nil {
				return fmt.Errorf("database: %w", err)
			}
			defer db.Close()
			tool.DB = db
			// Read-only: the repository opens so that no write goes through it (a bucket the export must not change).
			tool.Store = &checkpoint.Writer{Storage: s3, Scratch: c.checkpointScratch, ReadOnly: true}
			tool.Repositories = checkpoint.Remote{
				HTTP: &http.Client{Timeout: time.Minute}, BaseURL: c.pool.SavedWorkURL,
				Key: func() ([]byte, error) { return os.ReadFile(c.savedWorkKeyFile) },
			}
			// stdout may carry the archive: slog writes to stderr.
			tool.Log = func(msg string, args ...any) { slog.Info(msg, args...) }
			return exportTo(cmd, func(ctx context.Context, dst io.Writer) error {
				_, err := tool.Export(ctx, orgID, agentID, cpUUID, dst)
				return err
			}, output)
		},
	}
	f := cmd.Flags()
	f.StringVar(&org, "org", "", "the org's ID (UUID)")
	f.StringVar(&agent, "agent", "", "the agent's ID (UUID)")
	f.StringVar(&cpID, "checkpoint", "", "export this checkpoint (its ID) instead of the newest complete one")
	f.StringVarP(&output, "output", "o", "", "file to write, or - for stdout")
	f.StringVar(&dbURL, "database-url", "", "Postgres connection string")
	f.BoolVar(&checkpointsEnabled, "checkpoints", false, "the install takes home checkpoints (the pod's KOINON_CHECKPOINTS)")
	f.StringVar(&scratchDir, "checkpoints-scratch-dir", "/var/lib/koinon/checkpoints", "scratch space for staging the home (about the size of the home)")
	f.StringVar(&c.s3Endpoint, "checkpoints-s3-endpoint", "", "S3 endpoint of the checkpoint bucket, host:port or an http(s) URL")
	f.StringVar(&c.s3Region, "checkpoints-s3-region", "", "S3 region")
	f.StringVar(&c.s3Bucket, "checkpoints-s3-bucket", "", "S3 bucket of the checkpoints (credentials: AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY)")
	f.StringVar(&c.savedWorkKeyFile, "saved-work-key-file", "", "file with the key that signs requests to koinon-api (the Secret koinon-api creates, mounted read-only)")
	f.StringVar(&c.pool.SavedWorkURL, "saved-work-url", "", "koinon-api's tools listener, where the repository password is asked for")
	cli.EnvAlias(cmd, "database-url", "DATABASE_URL")
	for _, n := range []string{"org", "agent"} {
		if err := cmd.MarkFlagRequired(n); err != nil {
			panic(fmt.Sprintf("koinon-agentd home export: %v", err))
		}
	}
	return cmd
}

// exportTo runs export into the output: stdout for "-", else a new file that appears under its
// name only when the export succeeded and was audited (it is written beside it, mode 0600, and
// linked to its name), so an archive without its audit events never stays. The link fails when
// the name exists, also when another writer made it during the export: an export never replaces
// a file.
func exportTo(cmd *cobra.Command, export func(ctx context.Context, dst io.Writer) error, output string) error {
	if output == "-" {
		return export(cmd.Context(), cmd.OutOrStdout())
	}
	// A quick check, so that a long export does not run for nothing. The link below is the real one.
	if _, err := os.Lstat(output); err == nil {
		return fmt.Errorf("%s exists: remove it first, an export does not overwrite", output)
	}
	tmp, err := os.CreateTemp(filepath.Dir(output), ".home-export-*")
	if err != nil {
		return fmt.Errorf("create the output file: %w", err)
	}
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	// CreateTemp makes it 0600.
	if err := export(cmd.Context(), tmp); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write the output file: %w", err)
	}
	// link, not rename: a rename replaces a file that appeared at the name meanwhile. The deferred
	// cleanup removes the staging file when the link fails.
	if err := os.Link(tmp.Name(), output); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s exists (it appeared during the export): the export is not written, an export does not overwrite", output)
		}
		return fmt.Errorf("name the output file: %w", err)
	}
	done = true
	if err := os.Remove(tmp.Name()); err != nil {
		return fmt.Errorf("the export is in %s, but its staging name %s stays: remove it: %w", output, tmp.Name(), err)
	}
	return nil
}

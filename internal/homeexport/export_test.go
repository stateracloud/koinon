// SPDX-License-Identifier: Apache-2.0

package homeexport_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/checkpoint"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/homeexport"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

const password = "koinon_test_not-a-real-token"

// repos plays koinon-api's repository endpoint: the epochs it knows.
type repos map[int32]checkpoint.Repository

func (r repos) At(_ context.Context, _, _ pgtype.UUID, epoch int32) (checkpoint.Repository, error) {
	if got, ok := r[epoch]; ok {
		return got, nil
	}
	return checkpoint.Repository{}, checkpoint.ErrNoRepository
}

// tarOf makes a home tar: the notes, and a big file when bigMiB is above zero.
func tarOf(note string, bigMiB int) *bytes.Buffer {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	put := func(name string, body []byte) {
		Expect(tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})).To(Succeed())
		_, err := tw.Write(body)
		Expect(err).NotTo(HaveOccurred())
	}
	Expect(tw.WriteHeader(&tar.Header{Name: "./notes/", Typeflag: tar.TypeDir, Mode: 0o755})).To(Succeed())
	put("./notes/a.md", []byte(note))
	if bigMiB > 0 {
		big := make([]byte, bigMiB<<20)
		_, err := rand.Read(big) // incompressible: more than one kopia chunk
		Expect(err).NotTo(HaveOccurred())
		put("./big.bin", big)
	}
	Expect(tw.Close()).To(Succeed())
	return &b
}

func files(b []byte) map[string]int {
	out := map[string]int{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		Expect(err).NotTo(HaveOccurred())
		n, err := io.Copy(io.Discard, tr)
		Expect(err).NotTo(HaveOccurred())
		out[strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")] = int(n)
	}
}

var _ = Describe("koinon-agentd home export", func() {
	var (
		org, agent pgtype.UUID
		w          *checkpoint.Writer
		tool       *homeexport.Tool
		prefix     string
		dst        *bytes.Buffer
	)

	// backup writes a home into the agent's repository and records the complete checkpoint, as agentd does.
	backup := func(ctx context.Context, home *bytes.Buffer, epoch int32, digest string) store.HomeCheckpoint {
		GinkgoHelper()
		p := checkpoint.EpochPrefix(org.String(), agent.String(), epoch)
		var id pgtype.UUID
		Expect(pool.QueryRow(ctx, `SELECT uuidv7()`).Scan(&id)).To(Succeed())
		res, err := w.Backup(ctx, p, password, home, checkpoint.Meta{CheckpointID: id.String()})
		Expect(err).NotTo(HaveOccurred())
		if digest == "" {
			digest = res.Digest
		}
		cp, err := store.New(pool).GetHomeCheckpoint(ctx, store.GetHomeCheckpointParams{OrgID: org, ID: id})
		Expect(err).To(HaveOccurred(), "the ID is new")
		Expect(pool.QueryRow(ctx, `INSERT INTO home_checkpoints (org_id, id, agent_id, reason, status, snapshot_id, size_bytes, finished_at, repository_epoch, content_digest)
			VALUES ($1, $2, $3, 'hourly', 'complete', $4, $5, clock_timestamp(), $6, $7) RETURNING id`,
			org, id, agent, res.SnapshotID, res.Bytes, epoch, digest).Scan(&cp.ID)).To(Succeed())
		return cp
	}
	audits := func(ctx context.Context) (n int, summary string) {
		GinkgoHelper()
		Expect(pool.QueryRow(ctx, `SELECT count(*), coalesce(max(summary::text), '') FROM audit_events
			WHERE org_id = $1 AND action = $2 AND target_id = $3`, org, homeexport.Action, agent.String()).Scan(&n, &summary)).To(Succeed())
		return n, summary
	}

	BeforeEach(func(ctx SpecContext) {
		pgtest.TruncateOrgs(ctx, pool)
		org, _, _ = pgtest.NewOrg(ctx, pool)
		Expect(pool.QueryRow(ctx, `INSERT INTO agents (org_id, display_name, harness) VALUES ($1, $2, 'opencode') RETURNING id`, org, pgtest.Uniq("a")).Scan(&agent)).To(Succeed())
		w = &checkpoint.Writer{Storage: checkpoint.Dir(GinkgoT().TempDir()), Scratch: GinkgoT().TempDir()}
		prefix = checkpoint.Prefix(org.String(), agent.String())
		dst = &bytes.Buffer{}
		tool = &homeexport.Tool{
			DB: pool, Checkpoints: true,
			// The export's own writer is read-only, over the same bucket.
			Store:        &checkpoint.Writer{Storage: w.Storage, Scratch: GinkgoT().TempDir(), ReadOnly: true},
			Repositories: repos{0: {Epoch: 0, Prefix: prefix, Password: password}},
		}
	})

	It("exports the newest complete checkpoint of a retained (archived) agent, and audits it without the contents", func(ctx SpecContext) {
		backup(ctx, tarOf("first", 0), 0, "")
		newest := backup(ctx, tarOf("second", 0), 0, "")
		_, err := store.New(pool).ArchiveAgent(ctx, store.ArchiveAgentParams{OrgID: org, ID: agent})
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `INSERT INTO org_workspaces (org_id, workspace) VALUES ($1, 'kw-owner-abc')`, org)
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `INSERT INTO agent_sandboxes (org_id, agent_id, workspace, sandbox_name, provider_name, key_secret_name, state)
			VALUES ($1, $2, 'kw-owner-abc', 'sb', 'pv', 'ks', 'retained')`, org, agent)
		Expect(err).NotTo(HaveOccurred())

		res, err := tool.Export(ctx, org, agent, pgtype.UUID{}, dst)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.CheckpointID).To(Equal(newest.ID.String()))
		Expect(res.Verified).To(BeTrue())
		Expect(files(dst.Bytes())).To(HaveKeyWithValue("notes/a.md", len("second")))
		Expect(res.Bytes).To(Equal(int64(dst.Len())))

		n, summary := audits(ctx)
		Expect(n).To(Equal(1))
		Expect(summary).To(And(ContainSubstring(newest.ID.String()), ContainSubstring(`"bytes"`)))
		Expect(summary).NotTo(ContainSubstring(password))
		Expect(summary).NotTo(ContainSubstring("second"))
	})

	It("exports a named, older checkpoint", func(ctx SpecContext) {
		old := backup(ctx, tarOf("first", 0), 0, "")
		backup(ctx, tarOf("second", 0), 0, "")
		_, err := tool.Export(ctx, org, agent, old.ID, dst)
		Expect(err).NotTo(HaveOccurred())
		Expect(files(dst.Bytes())).To(HaveKeyWithValue("notes/a.md", len("first")))
	})

	It("refuses a named checkpoint that a restore hides: an ownership epoch above any run's", func(ctx SpecContext) {
		ok := backup(ctx, tarOf("first", 0), 0, "")
		hidden := backup(ctx, tarOf("second", 0), 0, "")
		_, err := pool.Exec(ctx, `UPDATE home_checkpoints SET epoch = 9 WHERE org_id = $1 AND id = $2`, org, hidden.ID)
		Expect(err).NotTo(HaveOccurred())

		_, err = tool.Export(ctx, org, agent, hidden.ID, dst)
		Expect(err).To(MatchError(homeexport.ErrNoCheckpoint))
		Expect(err).To(MatchError(ContainSubstring("hidden from a restore")))
		Expect(dst.Len()).To(BeZero())
		n, _ := audits(ctx)
		Expect(n).To(BeZero())

		By("the newest export and a named usable one still work")
		res, err := tool.Export(ctx, org, agent, pgtype.UUID{}, dst)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.CheckpointID).To(Equal(ok.ID.String()))
	})

	It("exports an agent whose sandbox row still names a legacy atespace, and a retired repository epoch", func(ctx SpecContext) {
		_, err := pool.Exec(ctx, `INSERT INTO org_workspaces (org_id, workspace) VALUES ($1, 'kw-0123456789abcdef')`, org)
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `INSERT INTO agent_sandboxes (org_id, agent_id, workspace, sandbox_name, provider_name, key_secret_name, state)
			VALUES ($1, $2, 'kw-0123456789abcdef', 'sb', 'pv', 'ks', 'stopped')`, org, agent)
		Expect(err).NotTo(HaveOccurred())
		backup(ctx, tarOf("in epoch 2", 0), 2, "")
		tool.Repositories = repos{2: {Epoch: 2, Prefix: checkpoint.EpochPrefix(org.String(), agent.String(), 2), Password: password}}
		_, err = tool.Export(ctx, org, agent, pgtype.UUID{}, dst)
		Expect(err).NotTo(HaveOccurred())
		Expect(files(dst.Bytes())).To(HaveKeyWithValue("notes/a.md", len("in epoch 2")))
	})

	It("exports a home larger than one kopia chunk", func(ctx SpecContext) {
		backup(ctx, tarOf("big", 20), 0, "")
		res, err := tool.Export(ctx, org, agent, pgtype.UUID{}, dst)
		Expect(err).NotTo(HaveOccurred())
		Expect(files(dst.Bytes())).To(HaveKeyWithValue("big.bin", 20<<20))
		Expect(res.Bytes).To(BeNumerically(">", 20<<20))
	})

	It("says so for an agent with no checkpoint, an unknown agent, and an install without checkpoints", func(ctx SpecContext) {
		_, err := tool.Export(ctx, org, agent, pgtype.UUID{}, dst)
		Expect(err).To(MatchError(homeexport.ErrNoCheckpoint))

		var other pgtype.UUID
		Expect(other.Scan("0198a000-0000-7000-8000-000000000009")).To(Succeed())
		_, err = tool.Export(ctx, org, other, pgtype.UUID{}, dst)
		Expect(err).To(MatchError(homeexport.ErrNoAgent))

		cp := backup(ctx, tarOf("x", 0), 0, "")
		_, err = tool.Export(ctx, org, agent, cp.ID, dst)
		Expect(err).NotTo(HaveOccurred())
		var failed pgtype.UUID
		Expect(pool.QueryRow(ctx, `INSERT INTO home_checkpoints (org_id, agent_id, reason, status, error, finished_at)
			VALUES ($1, $2, 'hourly', 'failed', 'x', now()) RETURNING id`, org, agent).Scan(&failed)).To(Succeed())
		_, err = tool.Export(ctx, org, agent, failed, dst)
		Expect(err).To(MatchError(homeexport.ErrNoCheckpoint), "a failed checkpoint is not exported")

		tool.Checkpoints = false
		_, err = tool.Export(ctx, org, agent, pgtype.UUID{}, dst)
		Expect(err).To(MatchError(homeexport.ErrNoCheckpoints))
		Expect(err.Error()).To(ContainSubstring("no home checkpoints"))
	})

	It("does not cross orgs: another org's agent and its checkpoint are not found, nothing is written or audited", func(ctx SpecContext) {
		backup(ctx, tarOf("mine", 0), 0, "")
		orgB, _, _ := pgtest.NewOrg(ctx, pool)
		var agentB, cpB pgtype.UUID
		Expect(pool.QueryRow(ctx, `INSERT INTO agents (org_id, display_name, harness) VALUES ($1, $2, 'opencode') RETURNING id`, orgB, pgtest.Uniq("b")).Scan(&agentB)).To(Succeed())
		Expect(pool.QueryRow(ctx, `INSERT INTO home_checkpoints (org_id, agent_id, reason, status, snapshot_id, size_bytes, finished_at, repository_epoch, content_digest)
			VALUES ($1, $2, 'hourly', 'complete', 'snap-b', 1, clock_timestamp(), 0, 'sha256:'||repeat('0', 64)) RETURNING id`, orgB, agentB).Scan(&cpB)).To(Succeed())

		_, err := tool.Export(ctx, org, agentB, pgtype.UUID{}, dst)
		Expect(err).To(MatchError(homeexport.ErrNoAgent))
		_, err = tool.Export(ctx, org, agent, cpB, dst)
		Expect(err).To(MatchError(homeexport.ErrNoCheckpoint))

		Expect(dst.Len()).To(BeZero())
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = $1`, homeexport.Action).Scan(&n)).To(Succeed())
		Expect(n).To(BeZero())
	})

	It("refuses a snapshot that does not match its recorded digest: nothing is written, and the end event says corrupt", func(ctx SpecContext) {
		backup(ctx, tarOf("tampered", 0), 0, "sha256:"+strings.Repeat("0", 64))
		res, err := tool.Export(ctx, org, agent, pgtype.UUID{}, dst)
		Expect(err).To(MatchError(checkpoint.ErrDigestMismatch))
		Expect(err.Error()).To(ContainSubstring("corrupt"))
		Expect(dst.Len()).To(BeZero())
		Expect(res.Bytes).To(BeZero())
		n, summary := audits(ctx)
		Expect(n).To(Equal(1))
		Expect(summary).To(And(ContainSubstring(`"bytes": 0`), ContainSubstring(`"complete": false`), ContainSubstring(`"result": "corrupt"`)))
	})

	It("writes the start event before the first byte and the end event after the last, in that order", func(ctx SpecContext) {
		cp := backup(ctx, tarOf("x", 0), 0, "")
		var seen []string
		tool.Store = watchFirstWrite{Store: tool.Store, onWrite: func() { seen = actions(ctx, org) }}
		res, err := tool.Export(ctx, org, agent, pgtype.UUID{}, dst)
		Expect(err).NotTo(HaveOccurred())
		Expect(seen).To(Equal([]string{homeexport.StartAction}), "the start is audited before any byte goes out")
		Expect(actions(ctx, org)).To(Equal([]string{homeexport.StartAction, homeexport.Action}))
		var start, end string
		Expect(pool.QueryRow(ctx, `SELECT summary::text FROM audit_events WHERE org_id = $1 AND action = $2`, org, homeexport.StartAction).Scan(&start)).To(Succeed())
		Expect(pool.QueryRow(ctx, `SELECT summary::text FROM audit_events WHERE org_id = $1 AND action = $2`, org, homeexport.Action).Scan(&end)).To(Succeed())
		Expect(start).To(ContainSubstring(cp.ID.String()))
		Expect(start).NotTo(ContainSubstring(`"bytes"`))
		Expect(end).To(And(ContainSubstring(fmt.Sprintf(`"bytes": %d`, res.Bytes)), ContainSubstring(`"result": "complete"`)))
		for _, s := range []string{start, end} {
			Expect(s).NotTo(ContainSubstring(password))
		}
	})

	It("writes no byte when the start of the export cannot be audited", func(ctx SpecContext) {
		backup(ctx, tarOf("secret notes", 0), 0, "")
		tool.DB = noAudit{DBTX: pool}
		restores := &countRestores{Store: tool.Store}
		tool.Store = restores
		_, err := tool.Export(ctx, org, agent, pgtype.UUID{}, dst)
		Expect(err).To(MatchError(ContainSubstring("could not be audited, so nothing was written")))
		Expect(dst.Len()).To(BeZero())
		Expect(restores.n).To(BeZero(), "the store is not read")
		Expect(actions(ctx, org)).To(BeEmpty())
	})

	It("names a lost repository password", func(ctx SpecContext) {
		backup(ctx, tarOf("x", 0), 0, "")
		tool.Repositories = lost{}
		_, err := tool.Export(ctx, org, agent, pgtype.UUID{}, dst)
		Expect(err).To(MatchError(checkpoint.ErrRepositoryLost))
	})
})

// actions lists the org's home export audit actions, oldest first.
func actions(ctx context.Context, org pgtype.UUID) []string {
	GinkgoHelper()
	rows, err := pool.Query(ctx, `SELECT action FROM audit_events WHERE org_id = $1 AND action LIKE 'home.%' ORDER BY created_at, id`, org)
	Expect(err).NotTo(HaveOccurred())
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	Expect(err).NotTo(HaveOccurred())
	return out
}

// watchFirstWrite calls onWrite before the first byte of the restore reaches its writer.
type watchFirstWrite struct {
	homeexport.Store
	onWrite func()
}

func (s watchFirstWrite) Restore(ctx context.Context, prefix, pw, snapshotID, digest string, dst io.Writer) error {
	return s.Store.Restore(ctx, prefix, pw, snapshotID, digest, &firstWrite{w: dst, f: s.onWrite})
}

type firstWrite struct {
	w    io.Writer
	f    func()
	done bool
}

func (f *firstWrite) Write(p []byte) (int, error) {
	if !f.done {
		f.done = true
		f.f()
	}
	return f.w.Write(p)
}

// countRestores counts the restores.
type countRestores struct {
	homeexport.Store
	n int
}

func (c *countRestores) Restore(ctx context.Context, prefix, pw, snapshotID, digest string, dst io.Writer) error {
	c.n++
	return c.Store.Restore(ctx, prefix, pw, snapshotID, digest, dst)
}

// noAudit is the database with its audit log refusing every write.
type noAudit struct{ store.DBTX }

// auditWrite reports whether sql is the audit package's insert of an org event (its sqlc name).
func auditWrite(sql string) bool {
	return strings.Contains(sql, "-- name: InsertAuditEvent ")
}

func (d noAudit) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if auditWrite(sql) {
		return errRow{}
	}
	return d.DBTX.QueryRow(ctx, sql, args...)
}

func (d noAudit) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if auditWrite(sql) {
		return pgconn.CommandTag{}, errAuditDown
	}
	return d.DBTX.Exec(ctx, sql, args...)
}

var errAuditDown = errors.New("the audit log is down")

type errRow struct{}

func (errRow) Scan(...any) error { return errAuditDown }

type lost struct{}

func (lost) At(context.Context, pgtype.UUID, pgtype.UUID, int32) (checkpoint.Repository, error) {
	return checkpoint.Repository{}, checkpoint.ErrRepositoryLost
}

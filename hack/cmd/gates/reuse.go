// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/stateracloud/koinon/hack/internal/pathrules"
)

// Verdict reuse of the local gates (#990), the Go form of hack/gate-reuse-lib.sh (#1688). A green verdict
// is stored under the worktree's preflight log directory with a fingerprint of the gate's inputs; the
// next run of the same gate with the same fingerprint reports it from the store instead of running it
// again. The fingerprint is the same string as the bash form's, so the two forms read each other's
// verdicts (`gates gate-reuse` prints it; hack/preflight-stop-test.sh compares both).
//
// A job or gate that runs Go code (and the `tree` kind) uses the tree kind: git's own snapshot of the
// whole working tree. The inputs of any other gate are what its rule in hack/paths.rules says can affect
// it (the CI job rule for the gates that are CI jobs, the `gate` rule for the others), read from the
// working tree, so an uncommitted edit changes the fingerprint exactly like a commit does. Added to
// that: the merge base with the base ref, and the gate programs (reuseSources). A fingerprint never
// stands for a failed, incomplete or skipped run: only a pass is stored.
//
// CI never reuses a verdict: it runs every gate (CI=true, which GitHub Actions sets), and
// KOINON_GATE_REUSE=0 turns reuse off by hand (preflight --no-reuse).

// reuseSources are the gate programs a fingerprint hashes (git hash-object, which stops at the first
// file it cannot read, as in the bash form). A change to how a gate runs is a new input.
var reuseSources = []string{
	"hack/preflight.sh", "hack/lane-gates.sh", "hack/paths-lib.sh", "hack/gate-reuse-lib.sh", "hack/paths.rules",
	"hack/versions.env", "hack/ci-changes.sh", "hack/cmd/gates/preflight.go", "hack/cmd/gates/reuse.go",
	"hack/cmd/gates/lane.go",
}

// treeJobs are the CI jobs that compile or run Go code. RULE (#990, three review rounds of false greens):
// they fingerprint the WHOLE tree. A narrow per-job path list only guesses what the Go build reads
// (imports, embeds, testdata, go.mod, the computed package graph of hack/ci-changes.sh). Only a non-Go
// script or lint gate whose inputs are declared in hack/paths.rules and tripwire-tested may keep a
// narrower fingerprint.
var treeJobs = map[string]bool{
	"go": true, "chartsmoke": true, "harnesses": true, "escape": true, "fuzz": true, "tidy": true, "generate": true,
}

// gateLogdir is the per-worktree log directory: ${TMPDIR:-/tmp}/koinon-preflight/<12 hex digits of the
// sha256 of the physical repository root>. Joined as text, as the bash form does, so a TMPDIR with a
// trailing slash gives the same path in both forms.
func gateLogdir(root, tmpdir string) string {
	if tmpdir == "" {
		tmpdir = "/tmp"
	}
	sum := sha256.Sum256([]byte(root))
	return tmpdir + "/koinon-preflight/" + hex.EncodeToString(sum[:])[:12]
}

// reuseEnabled: reuse is on unless CI is set or KOINON_GATE_REUSE is 0.
func reuseEnabled(getenv func(string) string) bool {
	return getenv("CI") == "" && getenv("KOINON_GATE_REUSE") != "0"
}

// reuse computes fingerprints in the repository root dir with the rules of the run.
type reuse struct {
	dir    string
	rules  *pathrules.Rules
	getenv func(string) string
}

// git runs git in the root and returns its stdout, whatever its exit code (as `$(git ...)` does).
func (r *reuse) git(env []string, stdin io.Reader, args ...string) (string, error) {
	c := exec.CommandContext(context.Background(), "git", args...) //nolint:gosec // git with the arguments of this tool
	c.Dir = r.dir
	if env != nil {
		c.Env = append(os.Environ(), env...)
	}
	c.Stdin = stdin
	var out bytes.Buffer
	c.Stdout = &out
	err := c.Run()
	return out.String(), err
}

// tree prints the id of a git tree that is a snapshot of the working tree (tracked files as on disk,
// untracked files that are not ignored, deletions, modes, symlink targets, renames). Git builds it in a
// COPY of the index (the copy keeps the stat cache, so an unchanged file is not read again), so the real
// index and the working tree are never touched. Nothing here guesses what changed.
func (r *reuse) tree() (string, error) {
	tmpdir := r.getenv("TMPDIR")
	if tmpdir == "" {
		tmpdir = "/tmp"
	}
	f, err := os.CreateTemp(tmpdir, "gate-index.")
	if err != nil {
		return "", err
	}
	idx := f.Name()
	_ = f.Close()
	defer func() { _ = os.Remove(idx) }()
	// The copy keeps the index mtime (a fresh one can hide a racily-clean entry). It loses the
	// assume-unchanged and skip-worktree bits, or `git add -A` would skip edits to those files; the real
	// index keeps them.
	if p, err := r.git(nil, nil, "rev-parse", "--git-path", "index"); err == nil {
		src := strings.TrimRight(p, "\n")
		if !filepath.IsAbs(src) {
			src = filepath.Join(r.dir, src)
		}
		if b, err := os.ReadFile(src); err == nil { //nolint:gosec // the repository's own index
			if err := os.WriteFile(idx, b, 0o600); err != nil { //nolint:gosec // idx is this run's own temporary file
				return "", err
			}
			if st, err := os.Stat(src); err == nil {
				_ = os.Chtimes(idx, st.ModTime(), st.ModTime())
			}
		}
	}
	env := []string{"GIT_INDEX_FILE=" + idx}
	ls, _ := r.git(env, nil, "ls-files", "-v", "-z")
	var bits []string
	for _, rec := range strings.Split(ls, "\x00") {
		if len(rec) > 2 && rec[1] == ' ' && (rec[0] >= 'a' && rec[0] <= 'z' || rec[0] == 'S') {
			bits = append(bits, rec[2:])
		}
	}
	// update-index applies only one of the two flags per call, so it runs once for each.
	for _, flag := range []string{"--no-assume-unchanged", "--no-skip-worktree"} {
		for i := 0; i < len(bits); i += 500 {
			_, _ = r.git(env, nil, append([]string{"update-index", flag, "--"}, bits[i:min(i+500, len(bits))]...)...)
		}
	}
	if _, err := r.git(env, nil, "add", "-A", "--", "."); err != nil {
		return "", err
	}
	t, err := r.git(env, nil, "write-tree")
	t = strings.TrimRight(t, "\n")
	if err != nil || t == "" {
		return "", errors.New("cannot snapshot the tree")
	}
	return t, nil
}

// fingerprint is the fingerprint of the inputs of a gate: kind is job, gate or tree; mb the merge base.
func (r *reuse) fingerprint(kind, name, mb string) (string, error) {
	if kind == "job" && treeJobs[name] {
		kind = "tree"
	}
	tree, err := r.tree()
	if err != nil {
		return "", fmt.Errorf("gate_fingerprint: %w", err)
	}
	var sel strings.Builder
	if kind == "tree" {
		sel.WriteString("tree " + tree + "\n")
	} else {
		// NUL-separated records ("<mode> <type> <blob>\t<path>"), so a path with quotes or newlines matches
		// the rules as is.
		ls, _ := r.git(nil, nil, "ls-tree", "-r", "-z", tree)
		for _, rec := range strings.Split(ls, "\x00") {
			meta, f, ok := strings.Cut(rec, "\t")
			if !ok || f == "" {
				continue
			}
			hit := r.rules.Match("everything", "-", f) || r.rules.Match("everything", "ci", f)
			if kind == "job" {
				hit = hit || r.rules.Triggers(name, f)
			} else {
				hit = hit || r.rules.Match("gate", name, f)
			}
			if hit {
				sel.WriteString(f + "\t" + meta + "\n")
			}
		}
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s %s mb=%s\n", kind, name, mb)
	// The scripts job also checks the commits (subject, identity): a new commit is a new input.
	if name == "scripts" {
		head, _ := r.git(nil, nil, "rev-parse", "HEAD")
		_, _ = io.WriteString(h, head)
	}
	objs, _ := r.git(nil, nil, append([]string{"hash-object"}, reuseSources...)...)
	_, _ = io.WriteString(h, objs)
	_, _ = io.WriteString(h, sel.String())
	return hex.EncodeToString(h.Sum(nil)), nil
}

// reusable: reuse is on and a green run with this fingerprint is stored under key.
func reusable(getenv func(string) string, logdir, key, fp string) bool {
	if !reuseEnabled(getenv) || fp == "" {
		return false
	}
	b, err := os.ReadFile(filepath.Join(logdir, "verdicts", key)) //nolint:gosec // a verdict file of this worktree
	return err == nil && strings.TrimRight(string(b), "\n") == fp
}

// record stores a green run (write and rename, so a reader never sees half a fingerprint).
func record(getenv func(string) string, logdir, key, fp string) {
	if !reuseEnabled(getenv) {
		return
	}
	d := filepath.Join(logdir, "verdicts")
	if os.MkdirAll(d, 0o750) != nil {
		return
	}
	tmp := filepath.Join(d, key+".tmp."+strconv.Itoa(os.Getpid()))
	if os.WriteFile(tmp, []byte(fp+"\n"), 0o644) == nil { //nolint:gosec // a fingerprint, read by later runs
		_ = os.Rename(tmp, filepath.Join(d, key))
	}
}

// gateReuse is `gates gate-reuse`, for hack/preflight-stop-test.sh, which runs the same checks against
// the bash functions and this form: `logdir`, and `fingerprint <job|gate|tree> <name> <merge-base>`.
// It runs in the working directory, which must be the repository root, as the bash functions do.
func gateReuse(args []string, stdout, stderr io.Writer) int {
	dir, err := os.Getwd()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "gates:", err)
		return 2
	}
	switch {
	case len(args) == 1 && args[0] == "logdir":
		root, err := filepath.EvalSymlinks(dir)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "gates:", err)
			return 2
		}
		_, _ = fmt.Fprintln(stdout, gateLogdir(root, os.Getenv("TMPDIR")))
		return 0
	case len(args) == 4 && args[0] == "fingerprint":
		rules, err := loadRules(os.Getenv, dir)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
		r := &reuse{dir: dir, rules: rules, getenv: os.Getenv}
		fp, err := r.fingerprint(args[1], args[2], args[3])
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, fp)
		return 0
	}
	return usage(stderr)
}

// loadRules reads HACK_PATHS_RULES, else hack/paths.rules of the repository root.
func loadRules(getenv func(string) string, root string) (*pathrules.Rules, error) {
	p := getenv("HACK_PATHS_RULES")
	if p == "" {
		p = filepath.Join(root, "hack", "paths.rules")
	}
	return pathrules.Load(p)
}

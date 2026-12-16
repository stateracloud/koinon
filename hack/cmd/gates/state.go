// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Where the local gates write their tool state (#1296); it replaced the bash library (#1689; deleted in #1690).
// A lane runs `gates lane` inside the Claude Code sandbox, which allows writes only to the worktree,
// $TMPDIR and the paths the sandbox settings allow. The tools under the gates write state outside those
// paths by default (buildx its activity file under ~/.docker/buildx, pnpm its store under ~/.local/share
// or ~/Library, buf its module cache under ~/.cache/buf), so a sandboxed run got EPERM instead of a
// verdict. gateStateEnv points each one at a path the sandbox allows.
//
// A value that is already set (and not empty) wins: CI and a person who exports one keep their own.
//
//	BUILDX_CONFIG       <gate log dir>/state/buildx, a per-worktree copy of the builder selection
//	                    (current, instances, defaults, certs) of ${DOCKER_CONFIG:-~/.docker}/buildx. Only
//	                    client state lives there; the build cache stays in the builder, so nothing is
//	                    rebuilt. The copy is made again each run, so `docker buildx use` still counts.
//	DOCKER_CONFIG       <gate log dir>/state/docker, with a symbolic link to each entry of ~/.docker
//	                    (config.json, contexts, cli-plugins, ...) except buildx and .token_seed*. BuildKit's
//	                    registry auth writes its .token_seed file into this directory on each image pull
//	                    of a build. Links, not copies: config.json can hold registry credentials, and a
//	                    link puts no second copy of them on disk.
//	KOINON_PNPM_STORE   $TMPDIR/koinon-pnpm-store, the store of `make test-opencode-plugin`, shared by the
//	                    lanes of one machine. The web gate keeps the default store.
//	BUF_CACHE_DIR       $TMPDIR/koinon-buf-cache, the module cache of buf (the proto and generate gates).
//	                    buf locks its entries, so a shared cache is safe.
//
// Not moved here, on purpose: the envtest port locks (controller-runtime's
// os.UserCacheDir()/kubebuilder-envtest), which all lanes of a machine must share (envtestLockProblem
// says when the sandbox does not allow them, so those gates are notrun, not fail), and the envtest
// binaries, which `gates lane` finds once and passes as KOINON_ENVTEST_ASSETS.

// buildxState are the entries of the buildx directory that hold the builder selection.
var buildxState = []string{"current", "instances", "defaults", "certs"}

// gateStateEnv sets the tool-state variables in env; state is <gate log dir>/state. A buildx entry that
// cannot be copied is a warning on warn (buildx then uses the default builder of the Docker context).
func gateStateEnv(env map[string]string, state string, warn io.Writer) error {
	tmpdir := env["TMPDIR"]
	if tmpdir == "" {
		tmpdir = "/tmp"
	}
	if env["BUILDX_CONFIG"] == "" {
		docker := env["DOCKER_CONFIG"]
		if docker == "" {
			docker = env["HOME"] + "/.docker"
		}
		src, dst := docker+"/buildx", state+"/buildx"
		if err := os.MkdirAll(dst, 0o750); err != nil {
			return err
		}
		for _, f := range buildxState {
			// Replace, not merge: a builder removed with `docker buildx rm` must go from the copy too.
			_ = os.RemoveAll(dst + "/" + f)
			if _, err := os.Stat(src + "/" + f); err != nil {
				continue
			}
			if err := copyTree(src+"/"+f, dst+"/"+f); err != nil {
				_, _ = io.WriteString(warn, "lane-gates: warning: cannot copy "+src+"/"+f+"; buildx uses the default builder\n")
			}
		}
		env["BUILDX_CONFIG"] = dst
	}
	if env["DOCKER_CONFIG"] == "" {
		// Made again each run, so an entry removed from ~/.docker goes here too. A gate must not write
		// config.json (docker login, docker context use): the write goes through the link.
		src, dst := env["HOME"]+"/.docker", state+"/docker"
		_ = os.RemoveAll(dst)
		if err := os.MkdirAll(dst, 0o750); err != nil {
			return err
		}
		if st, err := os.Stat(src); err == nil && st.IsDir() {
			entries, err := os.ReadDir(src)
			if err != nil {
				return err
			}
			for _, e := range entries {
				n := e.Name()
				// The bash form's globs (* and .[!.]*) leave out a name that starts with "..".
				if n == "buildx" || strings.HasPrefix(n, ".token_seed") || strings.HasPrefix(n, "..") {
					continue
				}
				if err := os.Symlink(src+"/"+n, dst+"/"+n); err != nil {
					return err
				}
			}
		}
		env["DOCKER_CONFIG"] = dst
	}
	if env["KOINON_PNPM_STORE"] == "" {
		env["KOINON_PNPM_STORE"] = tmpdir + "/koinon-pnpm-store"
	}
	if env["BUF_CACHE_DIR"] == "" {
		env["BUF_CACHE_DIR"] = tmpdir + "/koinon-buf-cache"
	}
	return nil
}

// copyTree copies src to dst as `cp -R` does: directories recursively, a symbolic link as a link (not
// followed), a file with its mode.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			t, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(t, to) //nolint:gosec // to is under the run's own state directory, made afresh; the link is copied, not followed
		case info.IsDir():
			return os.MkdirAll(to, info.Mode().Perm()|0o700)
		default:
			b, err := os.ReadFile(p) //nolint:gosec // buildx client state of this user
			if err != nil {
				return err
			}
			return os.WriteFile(to, b, info.Mode().Perm()) //nolint:gosec // a copy keeps the mode of its source
		}
	})
}

// envtestLockDir is the directory of controller-runtime's envtest port locks (os.UserCacheDir).
// LANE_GATES_ENVTEST_LOCKDIR (test hook of hack/lane-gates-test.sh) replaces it.
func envtestLockDir(getenv func(string) string) string {
	if d := getenv("LANE_GATES_ENVTEST_LOCKDIR"); d != "" {
		return d
	}
	if runtime.GOOS == "darwin" {
		return getenv("HOME") + "/Library/Caches/kubebuilder-envtest"
	}
	cache := getenv("XDG_CACHE_HOME")
	if cache == "" {
		cache = getenv("HOME") + "/.cache"
	}
	return cache + "/kubebuilder-envtest"
}

// envtestLockProblem is a reason when the port lock directory exists but this process cannot write in
// it (a sandbox denial), else empty. A real file write, not access(2): macOS's sandbox denies at
// open(2), and access(2) does not see it. The port cache reads only port-* files, so the probe file
// never touches a lock.
func envtestLockProblem(getenv func(string) string) string {
	d := envtestLockDir(getenv)
	if _, err := os.Stat(d); err != nil {
		return ""
	}
	probe := d + "/.koinon-write-probe." + strconv.Itoa(os.Getpid())
	f, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // the probe file of this process
	if err == nil {
		_ = f.Close()
		_ = os.Remove(probe)
		return ""
	}
	return "sandbox denial: the envtest port locks in " + d + " are not writable; allow that directory in the sandbox"
}

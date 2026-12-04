#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Run the kind e2e (`make test-e2e-kind`, the go suite) of the committed HEAD in the pinned toolchain
# image on your local Docker. It works from a fork too.
#
#   hack/e2e-docker.sh [--out DIR] [--dry-run]
#
# This is for the dev loop, not merge evidence (ADR 0105): the merge queue's hosted `quickstart` is the
# one e2e proof. A run on a lab host over SSH is in the repository koinon-lab-playbook (private, maintainers only), not here.
# `go run ./hack/cmd/changes e2e` says whether a change needs an e2e run at all.
#
# The script runs the pinned toolchain image of hack/e2e-toolchain (the Go from go.mod and the kind, ko,
# helm and kubectl versions CI uses) against your Docker socket, so the result does not depend on what
# is installed on your machine. It exports the committed HEAD with `git archive` into a temporary
# directory (committed work only), runs the e2e there, and copies the timings, logs and diagnostics to
# --out. The exit status is the e2e's.
#
# ACCEPTED RISK: the e2e builds and runs the code under test as root, in a container that has your
# Docker socket and the host network (kind needs both). Run it only on a machine you would let that code
# run on. The Go module and build caches (Docker volumes koinon-e2e-gomod, koinon-e2e-gocache) are
# shared between runs, so one run's code can poison the next one's cache. Nothing secret is used: the
# e2e needs none (fake model, fake GitHub).
#
# Cleanup guarantees: kind's cluster (koinon-e2e-runner, a name no human uses) is removed, the run
# container killed, files handed back to you and the lock released when the e2e ends, and on Ctrl-C or
# TERM. A kill -9 or a power loss is not covered: the next run removes a stale cluster once it holds the
# lock.
#
# Locking: one e2e at a time per host. flock on /tmp/koinon-e2e.lock (override with KOINON_E2E_LOCK), or
# a directory lock (/tmp/koinon-e2e.lock.d) where flock does not exist (macOS).
#
# Environment:
#   KOINON_E2E_OUT          where results land (default .e2e-out/<run id>); --out overrides
#   KOINON_E2E_LOCK         lock file path
#   SUITE_LABEL=smoke       run only the smoke specs (steps 1-6 of the quickstart), about half the time
#
# The container uses --network host: kind publishes the API server on the Docker host's loopback and
# run.sh port-forwards there. That works on Linux Docker and OrbStack; Docker Desktop needs its
# host networking enabled. The Docker socket mounted into it is /var/run/docker.sock as the daemon
# sees it (the same on Linux, OrbStack and Docker Desktop), whatever DOCKER_HOST says here.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

LOCK=${KOINON_E2E_LOCK:-/tmp/koinon-e2e.lock}
CLUSTER=koinon-e2e-runner # dedicated: cleanup never touches a human's koinon-e1
out=${KOINON_E2E_OUT:-}
dry=0
# globals the EXIT trap uses
sha="" name="" src="" image="" run_pid="" lock_dir="" OUT_DIR=""

usage() { sed -n '4,/^set -e/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; }

while [[ $# -gt 0 ]]; do
  case $1 in
  --out) out=${2:?--out needs a directory}; shift ;;
  --dry-run) dry=1 ;;
  -h | --help) usage; exit 0 ;;
  *) echo "e2e-docker: unknown argument $1" >&2; exit 2 ;;
  esac
  shift
done

# ---- lock ----

# acquire_lock waits for the host-wide e2e lock. flock where it exists (fd 9, released when the
# process exits, whatever way); otherwise a directory with the owner's pid (stale ones are taken over).
acquire_lock() {
  if command -v flock >/dev/null 2>&1 && [[ -z ${KOINON_E2E_FORCE_MKDIR_LOCK:-} ]]; then
    exec 9>>"$LOCK"
    chmod 666 "$LOCK" 2>/dev/null || true # other users of the host lock it too
    if ! flock -n 9; then
      echo "waiting for the e2e lock (another e2e is running on $(hostname))"
      flock 9
      echo "got the e2e lock"
    fi
    return
  fi
  lock_dir="$LOCK.d"
  local waited=0
  until mkdir "$lock_dir" 2>/dev/null; do
    local owner
    owner=$(cat "$lock_dir/pid" 2>/dev/null || true)
    if [[ -n $owner ]] && ! kill -0 "$owner" 2>/dev/null; then rm -rf "$lock_dir"; continue; fi
    if [[ $waited == 0 ]]; then echo "waiting for the e2e lock (pid ${owner:-?} holds it)"; fi
    waited=1
    sleep 2
  done
  echo $$ >"$lock_dir/pid"
  [[ $waited == 0 ]] || echo "got the e2e lock"
}

release_lock() {
  if [[ -n $lock_dir ]]; then rm -rf "$lock_dir"; lock_dir=""; fi
}

# ---- toolchain container ----

# toolchain_image <src>: builds the image if this Dockerfile has none; sets $image.
toolchain_image() {
  local s=$1 gov want dsum
  gov=$(awk '/^go /{print $2; exit}' "$s/go.mod")
  want=$(sed -n 's/^ARG GO_VERSION=//p' "$s/hack/e2e-toolchain/Dockerfile")
  if [[ $gov != "$want" ]]; then
    echo "e2e-docker: go.mod wants Go $gov but hack/e2e-toolchain/Dockerfile pins $want (update GO_VERSION and GO_DIGEST)" >&2
    return 1
  fi
  dsum=$({ cat "$s/hack/e2e-toolchain/Dockerfile"; } | { sha256sum 2>/dev/null || shasum -a 256; } | cut -c1-12)
  image="koinon-e2e-toolchain:go${gov}-${dsum}"
  if ! docker image inspect "$image" >/dev/null 2>&1; then
    echo "== building the toolchain image $image" >&2
    docker build -q -t "$image" "$s/hack/e2e-toolchain" >&2
  fi
}

# remove_clusters removes the e2e's kind cluster's node containers (what `kind delete cluster` does,
# without needing kind on the host).
remove_clusters() {
  local id
  while IFS= read -r id; do docker rm -f -v "$id" >/dev/null 2>&1 || true; done \
    < <(docker ps -aq --filter "label=io.x-k8s.kind.cluster=$CLUSTER")
}

# fix_owner hands the run's files (written by root in the container) back to the invoking user.
# Runs from the EXIT trap, so also after the container was killed.
fix_owner() {
  [[ -n $image && -n $src ]] || return 0
  docker run --rm --entrypoint chown -v "$src:/work" -v "$OUT_DIR:/out" "$image" \
    -R "$(id -u):$(id -g)" /work /out >/dev/null 2>&1 || true
}

# run_e2e <src> <out> <container name>: make test-e2e-kind in the toolchain image; returns its status.
# The container runs in the background and we wait on it, so a TERM is handled at once.
run_e2e() {
  local s=$1 outdir=$2 cname=$3 rc=0
  OUT_DIR=$outdir
  toolchain_image "$s"
  echo "== running the e2e in $image"
  docker run --rm --name "$cname" --network host \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -v "$s:/work" -v "$outdir:/out" \
    -v koinon-e2e-gomod:/go/pkg/mod -v koinon-e2e-gocache:/root/.cache/go-build \
    -e OUT=/out -e "CLUSTER=$CLUSTER" -e KEEP=0 ${SUITE_LABEL:+-e "SUITE_LABEL=$SUITE_LABEL"} \
    "$image" make test-e2e-kind </dev/null 9>&- &
  run_pid=$!
  wait "$run_pid" || rc=$?
  run_pid=""
  return "$rc"
}

# kill_run stops the e2e container and its client process.
kill_run() {
  [[ -z $run_pid ]] || kill "$run_pid" 2>/dev/null || true
  [[ -z $name ]] || docker rm -f "$name" >/dev/null 2>&1 || true
}

# ---- client ----

report_results() { # <out> <status>
  echo
  echo "results in $1"
  if [[ -f $1/quickstart-timings.md ]]; then cat "$1/quickstart-timings.md"; fi
  [[ -d $1/diagnostics ]] && echo "diagnostics in $1/diagnostics"
  echo "e2e exit status $2"
}

warn_dirty() {
  if [[ -n $(git status --porcelain --untracked-files=no) ]]; then
    echo "warning: uncommitted changes are not tested; the e2e runs commit ${sha:0:12}" >&2
  fi
}

cleanup() {
  kill_run
  remove_clusters
  fix_owner
  [[ -z $src ]] || rm -rf "$src"
  release_lock
}

main() {
  local root id rc=0
  root=$(git rev-parse --show-toplevel)
  cd "$root"
  sha=$(git rev-parse HEAD)
  id="$(date +%Y%m%d-%H%M%S)-${sha:0:8}-$$"
  : "${out:=$root/.e2e-out/$id}"
  name="koinon-e2e-$id"
  warn_dirty
  if [[ $dry == 1 ]]; then
    echo "+ lock $LOCK, git archive $sha into a temporary directory, then run_e2e (docker run ... make test-e2e-kind)"
    return 0
  fi
  mkdir -p "$out"
  src=$(mktemp -d "${TMPDIR:-/tmp}/koinon-e2e.XXXXXX")
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  acquire_lock
  remove_clusters # ours alone (koinon-e2e-runner), and we hold the lock: stale
  git archive "$sha" | tar -x -C "$src"
  run_e2e "$src" "$out" "$name" || rc=$?
  report_results "$out" "$rc"
  return "$rc"
}

main

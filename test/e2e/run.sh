#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# E1 quickstart e2e on kind (plan item E1, ADR 0049). From nothing to an approved pull request:
#
#   1. prerequisites (not on the quickstart clock): kind/up.sh;
#   2. images: Koinon, the fake model server and the fake GitHub with ko, the OpenCode harness
#      with buildx, all pushed to the local registry (kind/registry.sh, localhost:5001, #45); the fakes deployed in
#      koinon-e2e-fakes. The build (kind/images.sh build) runs while step 1 creates the cluster: it needs the
#      registry, not the cluster;
#   3. the quickstart's shell commands (plan item DOC1, ADR 0108): the blocks of
#      test/e2e/commands/quickstart.e1, run by name through hack/docs-e1.sh. The docs site
#      (stateracloud/koinon-docs) shows the same commands and its CI compares its page with that file. They create the namespace,
#      (SUITE=go) declare the model provider with a labelled Secret and `helm install`
#      charts/koinon (the gVisor class, CNPG, the fakes as model and GitHub). SUITE=web adds the provider through
#      the Providers page instead, as quickstart step 4 does. Only three things differ from a
#      reader's run: values.yaml is test/e2e/kind/koinon-values.yaml, model-provider.yaml is
#      test/e2e/kind/model-provider.yaml (the fake model), and kubectl/helm are wrappers that add
#      the kind context;
#      hack/e2e-commands-check.sh fails when this script and the file disagree;
#   4. SUITE=go (default): the Go driver in test/e2e drives the quickstart steps through the API
#      and prints the wall clock of each step and the total from `helm install`.
#      SUITE=web: Playwright (web/e2e-real, old issue 50) drives the same install through the
#      browser: login, GitHub connection, agent, task, streamed reply, approval, terminal run.
#      The two suites each need a fresh install (the bootstrap password is one-time), so run one
#      per cluster.
#
# Only the kube context kind-$CLUSTER is used; every kubectl/helm call names it. The cluster is
# deleted at the end unless KEEP=1.
#
#   SUITE_LABEL=smoke runs only the Ginkgo specs with that label (SUITE=go; smoke is steps 1-6).
#   HARNESS_CACHE=<dir> imports the harness build's layer cache from <dir>/opencode (needs the docker-container driver).
#   HARNESS_PULL_REPO=<repo> pulls the harness image <repo>:<hack/harness-tag.sh tag> instead of building it.
#   BACKUP_RESTORE=1 (SUITE=go) adds test/e2e/backup-restore.sh after the driver: the command file
#   test/e2e/commands/backup-restore.e1 backs up the keys and the database, the install is
#   changed, then the file restores both and the script checks the install is the one that was backed up
#   (ADR 0085 decision 18, #90). The nightly run sets it; a pull request's run does not. After it the run
#   runs the home restore drill (test/e2e/home_restore_test.go, label home-restore; issue #1090 part 3): home
#   checkpoints on, a marker in an agent's home, idle stop, archive (the actor and its durable directory are deleted),
#   a restore refused with a wrong recorded digest, then a verified restore that reads the marker.
#   ESCAPE_MCP=1 (SUITE=go) also runs the leak guard escape case as a raw MCP client in the agent's own actor, inside a
#   task, in step 6b (KOINON_E2E_ESCAPE_SUBSTRATE=1, test/e2e/substrate_test.go; #1428). e2e-kind.yml sets it.
#   STORIES=1 (SUITE=go, no SUITE_LABEL) adds a second driver pass after the quickstart: the run-1 story suite
#   (test/e2e/stories_test.go, label stories; issue 992), through the generated clients with the fake model. `make
#   test-e2e-kind` sets it, and so does e2e-kind.yml on the schedule event and on a dispatch with stories=true
#   (the bisect); a pull request's, a push's and the merge queue's run leave it out (the quickstart pass always filters the label out). A red pass fails the script
#   after the escape and backup steps, unless STORIES_ADVISORY=1 (the schedule event sets it): then the script
#   exits as the other steps say, prints a warning and writes $OUT/stories-red, which the workflow turns into the
#   job output `stories` that the `stories issue` job reports (#1926). A dispatch with stories=true is not advisory. Its reports are
#   $OUT/stories-junit.xml and $OUT/stories-report.json, its log $OUT/stories.log.
#   The quickstart pass also runs the proof bench of ADR 0139 (label bench, test/e2e/bench_kind_test.go; issue #2003): it
#   checks the counters of the fake hosts, the fake private registry, the search for a planted value and the helpers
#   that stop, delay, kill and roll a copy (they reach the kind nodes with docker). The specs of the ADR's decisions
#   (label egress-0139) are skipped until their slice is built.
#   SUITE=go also writes $OUT/junit.xml and $OUT/report.json (Ginkgo's JUnit and JSON reports); CI uploads $OUT.
#   UPGRADE_FROM=<release tag> (SUITE=go, for example v0.1.0-rc.27) runs the N-1 to N upgrade e2e instead of the quickstart: it
#   installs that release from its published chart and images, seeds it with that tag's own quickstart driver, runs
#   `helm upgrade` to this build, and checks convergence (test/e2e/upgrade.sh, issue 519). It skips (exit 0) when the
#   tag, the chart, the images or registry.k8s.io cannot be reached; KOINON_REQUIRE=e2e-upgrade makes that a failure.
#   UPGRADE_STORIES=0 leaves out the run-1 story suite on the upgraded install.
#   The run installs Agent Substrate (the only driver, #1094) on the gVisor class (no KVM needed): kind/substrate.sh
#   builds the substrate overlay of the harness image and installs Substrate (`koinon-api substrate install --platform kind`,
#   gvisor class only); the values are kind/koinon-values.yaml. SUBSTRATE_SOURCE, SUBSTRATE_CACHE and GVISOR_MIRROR are
#   described in kind/substrate.sh.
#   CLUSTER=koinon-e1  SUITE=go|web  KEEP=0  SKIP_UP=0  SKIP_BUILD=0  OUT=<dir for logs and timings>
#
# The quickstart opens the API on localhost:8080 (the doc's port-forward block), so that port must be
# free. API_PORT=<n> changes the local end of the port-forward for the test only; the doc's block
# stays 8080.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

CLUSTER=${CLUSTER:-koinon-e1}
CTX="kind-${CLUSTER}"
NS=koinon
FAKES=koinon-e2e-fakes
# The fake public host of the agent environment stories (kind/fakes.yaml): an address that the URL policy of a "*"
# route allows (the PCP anycast address, see fakes.yaml) and a name under the reserved .example domain.
# environment_story_test.go names the same host.
FAKE_PUBLIC_HOST=public.koinon-e2e.example
FAKE_PUBLIC_IP=192.0.0.9
# The proof bench of ADR 0139 (issue #2003, test/e2e/bench/fakes.go names the same hosts): a second name of the fake
# public host (the download host of the private registry), and a public-looking name that resolves to the cluster
# address of the fake private registry.
FAKE_DOWNLOADS_HOST=downloads.koinon-e2e.example
FAKE_PRIVATE_HOST=private.koinon-e2e.example
KEEP=${KEEP:-0}
SUITE=${SUITE:-go}
case "$SUITE" in go | web) ;; *) echo "SUITE must be go or web" >&2; exit 2 ;; esac
SKIP_UP=${SKIP_UP:-0}
SKIP_BUILD=${SKIP_BUILD:-0}
# The quickstart's port-forward block (docs) uses 8080; run.sh checks that this port is free.
API_PORT=${API_PORT:-8080}
GH_PORT=${GH_PORT:-18090}
MCP_PORT=${MCP_PORT:-18091}
MODEL_PORT=${MODEL_PORT:-18092}
for port in "$API_PORT" "$GH_PORT" "$MCP_PORT" "$MODEL_PORT"; do
  if nc -z 127.0.0.1 "$port" 2>/dev/null; then echo "port $port is in use; run.sh port-forwards to it" >&2; exit 1; fi
done

root="$(cd "$(dirname "$0")/../.." && pwd)"
here="$root/test/e2e"
# UPGRADE_FROM=<tag>: the N-1 to N upgrade e2e (upgrade.sh, issue 519). Decide to skip before anything is built or started.
if [[ -n ${UPGRADE_FROM:-} ]]; then
  [[ $SUITE == go ]] || { echo "UPGRADE_FROM needs SUITE=go" >&2; exit 2; }
  export UPGRADE_FROM
  rc=0
  "$here/upgrade.sh" check || rc=$?
  if [[ $rc == 77 ]]; then
    # testenv semantics: KOINON_REQUIRE listing e2e-upgrade (or all) turns the skip into a failure.
    case ",${KOINON_REQUIRE:-}," in *,e2e-upgrade,* | *,all,*) echo "e2e-upgrade is required and cannot run (KOINON_REQUIRE=$KOINON_REQUIRE)" >&2; exit 1 ;; esac
    echo "upgrade e2e skipped (see SKIP above)"
    exit 0
  fi
  [[ $rc == 0 ]] || exit "$rc"
fi
OUT=${OUT:-$(mktemp -d "${TMPDIR:-/tmp}/run.XXXXXX")}
mkdir -p "$OUT"
K=(kubectl --context "$CTX")
cd "$root"

# The quickstart blocks call plain `kubectl` and `helm`. These wrappers (first on PATH for
# docs-e1.sh only) pin them to the kind context, so a stray current context is never touched.
mkdir -p "$OUT/bin" "$OUT/quickstart"
for tool in kubectl helm; do
  flag=--context; [[ $tool == helm ]] && flag=--kube-context
  printf '#!/usr/bin/env bash\nexec %s %s %s "$@"\n' "$(command -v "$tool")" "$flag" "$CTX" >"$OUT/bin/$tool"
  chmod +x "$OUT/bin/$tool"
done
# The doc's port-forward is a bare 8080 (or 8080:8080); with API_PORT set, only its local end changes.
if [[ $API_PORT != 8080 ]]; then
  cat >"$OUT/bin/kubectl" <<WRAP
#!/usr/bin/env bash
args=()
for a in "\$@"; do
  case \$a in 8080 | 8080:8080) a=$API_PORT:8080 ;; esac
  args+=("\$a")
done
exec $(command -v kubectl) --context $CTX "\${args[@]}"
WRAP
fi
# The quickstart's working directory: the repository's chart and the values file.
ln -sfn "$root/charts" "$OUT/quickstart/charts"
# The images live under this cluster's path on the shared registry (kind/imagerepo.sh), so the static
# localhost:5001 of the files below is rewritten to it.
IMAGE_REPO=$(CLUSTER="$CLUSTER" "$here/kind/imagerepo.sh")
values_src="$here/kind/koinon-values.yaml"
"$here/kind/values-rewrite.sh" "$values_src" "$IMAGE_REPO" >"$OUT/quickstart/values.yaml"
cp "$here/kind/model-provider.yaml" "$OUT/quickstart/model-provider.yaml"
# e1 runs one quickstart block by name; `e1 run <name>` is a plain command, so it can be backgrounded
# and killed (the block's last command is exec'd).
e1_env=(env "PATH=$OUT/bin:$PATH" "E1_WORKDIR=$OUT/quickstart" "E1_FILE=$root/test/e2e/commands/quickstart.e1")
e1() { "${e1_env[@]}" "$root/hack/docs-e1.sh" run "$1"; }

pids=()
followers=()
status=1
summary=()
step() { echo "== $(date -u +%H:%M:%SZ) $*"; ts=$(date +%s); }
done_step() {
  local d=$(( $(date +%s) - ts ))
  echo "-- $1: ${d}s"
  summary+=("| $1 | ${d} s |")
}

diagnostics() {
  local d="$OUT/diagnostics"
  mkdir -p "$d"
  "${K[@]}" get pods -A -o wide >"$d/pods.txt" 2>&1 || true
  "${K[@]}" get events -A --sort-by=.lastTimestamp >"$d/events.txt" 2>&1 || true
  for c in api reconciler agentd; do
    "${K[@]}" -n "$NS" logs "deploy/koinon-$c" --all-containers --tail=-1 >"$d/koinon-$c.log" 2>&1 || true
  done
  # koinon-mcp-gateway runs two replicas at least, and a request can reach any of them: every pod's log,
  # each line prefixed with its pod. These are the pods that run now. The log of each pod of the followed
  # components since the Helm install, also of a pod that a later step replaced, is in $OUT/pod-logs
  # (kind/follow-logs.sh, #1792).
  "${K[@]}" -n "$NS" logs -l app.kubernetes.io/component=mcp-gateway --all-containers --prefix --tail=-1 --max-log-requests=10 >"$d/koinon-mcp-gateway.log" 2>&1 || true
  "${K[@]}" -n "$NS" logs -l app.kubernetes.io/component=model-gateway --all-containers --prefix --tail=-1 --max-log-requests=10 >"$d/koinon-model-gateway.log" 2>&1 || true
  # The egress callout (ADR 0139 slice 1, #2002): its decisions, the log of atenet-egress, and the Envoy stats of the
  # callout cluster and the ext_proc filters (the metrics listener of atenet-egress, through the API server's proxy).
  "${K[@]}" -n "$NS" logs -l app.kubernetes.io/component=gateway-callout --all-containers --prefix --tail=-1 --max-log-requests=10 >"$d/koinon-gateway-callout.log" 2>&1 || true
  "${K[@]}" -n ate-system logs -l app=atenet-egress --all-containers --prefix --tail=-1 --max-log-requests=10 >"$d/atenet-egress.log" 2>&1 || true
  for p in $("${K[@]}" -n ate-system get pod -l app=atenet-egress -o name 2>/dev/null); do
    "${K[@]}" get --raw "/api/v1/namespaces/ate-system/pods/${p#pod/}:15090/proxy/stats/prometheus" >"$d/atenet-egress-stats-${p#pod/}.txt" 2>&1 || true
  done
  # The key-admin Jobs (the KEK's and the gateway recipient key's): they print key IDs and states, never a key.
  "${K[@]}" -n "$NS" logs -l app.kubernetes.io/component=key-admin --all-containers --prefix --tail=-1 --max-log-requests=10 >"$d/key-admin-jobs.log" 2>&1 || true
  for c in fakemodel fakegithub fakemcp fakegitea fakepublic fakeregistry; do
    "${K[@]}" -n "$FAKES" logs "deploy/$c" --tail=-1 >"$d/$c.log" 2>&1 || true
  done
  # Substrate: its control plane and the worker pools (the worker namespace is the chart's default, ate-workers).
  "${K[@]}" -n ate-system get pods -o wide >"$d/ate-system-pods.txt" 2>&1 || true
  "${K[@]}" -n ate-workers get pods,deploy,workerpools.ate.dev -o yaml >"$d/ate-workers.yaml" 2>&1 || true
  # The image cache, the provisioner and the Job that gives atelet the cache CA (the Substrate leg's own parts).
  for c in imagecache provisioner; do
    "${K[@]}" -n "$NS" logs "deploy/koinon-$c" --all-containers --tail=-1 >"$d/koinon-$c.log" 2>&1 || true
  done
  "${K[@]}" -n "$NS" logs -l app.kubernetes.io/component=imagecache-ca --all-containers --prefix --tail=-1 --max-log-requests=10 >"$d/koinon-imagecache-ca.log" 2>&1 || true
  for c in ate-api-server ate-controller atelet; do
    "${K[@]}" -n ate-system logs -l "app.kubernetes.io/name=$c" --all-containers --prefix --tail=-1 --max-log-requests=10 >"$d/$c.log" 2>&1 || true
  done
  docker exec "${CLUSTER}-control-plane" journalctl -u containerd --no-pager -n 200 >"$d/node-containerd.txt" 2>&1 || true
  local node="${CLUSTER}-control-plane"
  docker exec "$node" crictl ps -a >"$d/crictl-ps.txt" 2>&1 || true
  docker exec "$node" dmesg >"$d/node-dmesg.txt" 2>&1 || true
  echo "diagnostics in $d"
}

cleanup() {
  for p in ${pids[@]+"${pids[@]}"}; do kill "$p" 2>/dev/null || true; done
  # A log follower stops its follows on TERM and exits: wait, so the pod logs are whole before diagnostics.
  for p in ${followers[@]+"${followers[@]}"}; do wait "$p" 2>/dev/null || true; done
  # The image build has children (ko, go, docker): stop its whole process group, not only the bash.
  if [[ -n ${build_pid:-} ]]; then kill -- "-$build_pid" 2>/dev/null || true; fi
  if [[ $status -ne 0 ]]; then diagnostics; fi
  if [[ "$KEEP" != 1 ]]; then "$here/kind/down.sh" || true; fi
  # The admin kubeconfig of the substrate-install block (Substrate leg only).
  if [[ -n ${substrate_tools:-} ]]; then rm -rf "$substrate_tools"; fi
  echo "logs and timings in $OUT"
  exit "$status"
}
trap cleanup EXIT

t_all=$(date +%s)

# Building the images needs the Docker daemon and the local registry, not the cluster (images.sh build pushes to
# the registry, #45), so it runs while kind/up.sh creates the cluster (#572). The registry starts first, here;
# kind/up.sh starts it again, which is a no-op (registry.sh start is idempotent). With SKIP_UP=1 the cluster and
# the registry exist already and the build runs in line.
build_pid=""
if [[ "$SKIP_BUILD" != 1 && "$SKIP_UP" != 1 ]]; then
  step "local registry and pull-through caches (kind/registry.sh start), before the background build"
  "$here/kind/registry.sh" start 2>&1 | tee "$OUT/registry-start.log"
  done_step "Registry: started before the image build"
  t_build=$(date +%s)
  echo "== $(date -u +%H:%M:%SZ) images (kind/images.sh build), in the background while the cluster is created"
  # `set -m` gives the background job its own process group (pgid = its pid), portable to macOS where setsid is
  # missing; cleanup() kills that group.
  set -m
  CLUSTER="$CLUSTER" "$here/kind/images.sh" build >"$OUT/images-build.log" 2>&1 &
  build_pid=$!
  set +m
fi

if [[ "$SKIP_UP" != 1 ]]; then
  step "prerequisites (kind/up.sh)"
  CLUSTER="$CLUSTER" "$here/kind/up.sh" 2>&1 | tee "$OUT/up.log"
  done_step "Prerequisites: registry, kind, kube-network-policies, CNPG (the image build ran at the same time)"
fi

if [[ "$SKIP_BUILD" != 1 ]]; then
  if [[ -n $build_pid ]]; then
    step "images: wait for the build that ran during the prerequisites"
    wait "$build_pid" || { echo "image build failed:" >&2; cat "$OUT/images-build.log" >&2; exit 1; }
    cat "$OUT/images-build.log"
    echo "-- image build, started with the prerequisites: $(( $(date +%s) - t_build ))s since its start"
    done_step "Images: ko build and push, harness pull or buildx and push (9 images; started with the prerequisites, this is only the wait that was left)"
  else
    step "images (kind/images.sh): Koinon, the fakes and the OpenCode harness"
    CLUSTER="$CLUSTER" "$here/kind/images.sh"
    done_step "Images: ko build and push (8 binaries), OpenCode harness (pull or buildx) and push"
  fi
fi

# The substrate overlay of the harness image, pinned by digest in the values (#1192), then Substrate itself. The probe pods of
# the installer run the koinon-api image, so this comes after the images. Not on the quickstart clock (ADR 0049): a reader
# installs the prerequisites first.
step "Substrate: harness overlay and install (kind/substrate.sh)"
digest=$(OUT="$OUT" CLUSTER="$CLUSTER" "$here/kind/substrate.sh" harness | tail -n1)
[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "no digest for the substrate overlay (got '$digest')" >&2; exit 1; }
# The harness contract suite against the overlay image itself (it is the image the actors run), so the Substrate leg tests
# what it deploys. The suite starts its containers with its own entrypoint and needs no cluster.
step "Substrate: harness contract suite against the overlay image ($IMAGE_REPO/sandbox-substrate:e2e)"
(cd "$root" && KOINON_HARNESS_IMAGE_OPENCODE="$IMAGE_REPO/sandbox-substrate:e2e" make harness-suite)
# The actors of this run get the overlay with the e2e package clients on top (pip, uv and curl; #1748), so the agent
# environment story runs the real clients through the gateway. The contract suite above ran on the overlay alone: the
# clients are a test layer, never part of a harness image.
step "e2e package clients on the overlay (kind/images.sh clients)"
digest=$(CLUSTER="$CLUSTER" "$here/kind/images.sh" clients "$IMAGE_REPO/sandbox-substrate:e2e" | tail -n1)
[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "no digest for the e2e client layer (got '$digest')" >&2; exit 1; }
# The CIDR of the docker network "kind" (the kind registry's range): the image cache needs an egress rule for it. The network
# exists only after kind/up.sh, so the values file is written again here with the range filled in.
KIND_CIDR=$(docker network inspect kind --format '{{range .IPAM.Config}}{{println .Subnet}}{{end}}' | grep -E '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/' | head -n1 || true)
[[ -n $KIND_CIDR ]] || { echo "run.sh: no IPv4 subnet in docker network inspect kind" >&2; exit 1; }
"$here/kind/values-rewrite.sh" "$values_src" "$IMAGE_REPO" "$KIND_CIDR" >"$OUT/quickstart/values.yaml"
sed -i.bak "s#sha256:0\{64\}#$digest#" "$OUT/quickstart/values.yaml"
grep -q "$digest" "$OUT/quickstart/values.yaml" || { echo "the harness digest was not put into values.yaml" >&2; exit 1; }
# The quickstart's substrate-install block, with the kind values of its variables. The koinon-api build, its wrapper
# (gvisor class only) and the admin kubeconfig stay outside $OUT: CI uploads $OUT as an artifact (7 days).
substrate_tools=$(mktemp -d "${TMPDIR:-/tmp}/substrate-tools.XXXXXX")
# A plain command, so set -e stops the run when it fails.
TOOLS="$substrate_tools" OUT="$OUT" CLUSTER="$CLUSTER" "$here/kind/substrate.sh" tools >"$substrate_tools/vars"
mapfile -t substrate_vars <"$substrate_tools/vars"
# The block names the variables it needs; each must come back as NAME=<value>, so the list lives only in quickstart.e1.
for want in $(E1_FILE="$root/test/e2e/commands/quickstart.e1" "$root/hack/docs-e1.sh" show substrate-install | grep -oE '\$[A-Z_]+' | tr -d '$' | sort -u); do
  grep -qE "^$want=.+" "$substrate_tools/vars" || { echo "run.sh: substrate.sh tools gives no value for $want, which the substrate-install block needs" >&2; exit 1; }
done
step "quickstart: substrate-install (koinon-api substrate install --platform kind, gvisor class only)"
if grep -qxF '  egressCallout: {mode: callout}' "$values_src"; then
  # The kind values turn the egress callout on (ADR 0139 slice 1, #2002): the guide's block, with the flag that makes
  # atenet-egress ask it. The block itself stays the one that the guide shows, where the callout is off.
  block="$(E1_FILE="$root/test/e2e/commands/quickstart.e1" "$root/hack/docs-e1.sh" show substrate-install) --egress-callout callout"
  (cd "$OUT/quickstart" && env "PATH=$substrate_tools:$OUT/bin:$PATH" "${substrate_vars[@]}" bash -euo pipefail -c "$block") 2>&1 | tee "$OUT/substrate-install.log"
else
  "${e1_env[@]}" "PATH=$substrate_tools:$OUT/bin:$PATH" "${substrate_vars[@]}" "$root/hack/docs-e1.sh" run substrate-install 2>&1 | tee "$OUT/substrate-install.log"
fi
done_step "Substrate: harness overlay and its e2e client layer pushed, koinon-api substrate install --platform kind (gvisor)"

step "fakes ($FAKES)"
# The fake MCP server serves HTTPS (ADR 0120: a credential goes only over HTTPS). One throw-away CA and
# certificate per run, given to the fake as a Secret; the e2e suite registers the CA on each server record
# (caBundle), so the gateway trusts it for that server only. Nothing here is kept or in the tree.
# The fake Gitea (the clone through koinon-gateway's egress listener, #1086 part C2) has the same certificate;
# the Gitea connection names the CA, and the install's gateway.mcp.koinon.egress.caBundle gets it below.
FAKETLS="$OUT/faketls"
(cd "$root" && go run ./cmd/koinon-faketls -dir "$FAKETLS" \
  -hosts "fakemcp.$FAKES.svc,fakemcp.$FAKES.svc.cluster.local,fakemcp.$FAKES,fakemcp,fakegitea.$FAKES.svc,fakegitea.$FAKES.svc.cluster.local,$FAKE_PUBLIC_HOST,$FAKE_DOWNLOADS_HOST,$FAKE_PRIVATE_HOST,fakeregistry.$FAKES.svc,fakeregistry.$FAKES.svc.cluster.local,localhost,127.0.0.1")
"${K[@]}" get ns "$FAKES" >/dev/null 2>&1 || "${K[@]}" create ns "$FAKES"
for tls in fakemcp-tls fakegitea-tls fakepublic-tls fakeregistry-tls; do
  "${K[@]}" -n "$FAKES" create secret generic "$tls" --from-file=tls.crt="$FAKETLS/tls.crt" --from-file=tls.key="$FAKETLS/tls.key" \
    --dry-run=client -o yaml | "${K[@]}" apply -f -
done
# koinon-values.yaml holds the line `caBundle: "@E2E_EGRESS_CA@"`; it becomes a block with this run's CA. The restore
# drill fills the same line with the same function (test/e2e/kindvalues, #1487).
(cd "$root" && go run ./test/e2e/kindvalues/fill-egress-ca -values "$OUT/quickstart/values.yaml" -ca "$FAKETLS/ca.crt")
sed "s#localhost:5001#$IMAGE_REPO#g" "$here/kind/fakes.yaml" | "${K[@]}" apply -f -
"${K[@]}" -n "$FAKES" rollout restart deploy/fakemodel deploy/fakegithub deploy/fakemcp deploy/fakegitea deploy/fakepublic deploy/fakeregistry >/dev/null
"${K[@]}" -n "$FAKES" rollout status deploy/fakemodel deploy/fakegithub deploy/fakemcp deploy/fakegitea deploy/fakepublic deploy/fakeregistry --timeout=120s
# The fake public host (fakes.yaml): its names resolve in the cluster to the Service's external IP, an address
# outside every range that the gateway's URL policy refuses (agent environment stories, ADR 0129). The private name
# of the bench resolves to the cluster address of the fake private registry. A hosts block in the CoreDNS
# configuration, applied once; the restart makes it take effect now and not at the next reload.
corefile=$("${K[@]}" -n kube-system get configmap coredns -o jsonpath='{.data.Corefile}')
if [[ $corefile == *"$FAKE_PUBLIC_HOST"* && $corefile != *"$FAKE_PRIVATE_HOST"* ]]; then
  echo "run.sh: CoreDNS has the hosts block of an older run.sh, without $FAKE_PRIVATE_HOST; delete the cluster (kind delete cluster --name $CLUSTER) and run again" >&2
  exit 1
fi
registry_ip=$("${K[@]}" -n "$FAKES" get service fakeregistry -o jsonpath='{.spec.clusterIP}')
[[ -n $registry_ip ]] || { echo "run.sh: no cluster IP for the Service fakeregistry" >&2; exit 1; }
# A KEEP run after the Service fakeregistry was made again: the block of the earlier run names an old address.
if [[ $corefile == *"$FAKE_PRIVATE_HOST"* && $corefile != *" $registry_ip $FAKE_PRIVATE_HOST"* ]]; then
  echo "run.sh: CoreDNS gives $FAKE_PRIVATE_HOST an address that is not the cluster IP $registry_ip of the Service fakeregistry; delete the cluster (kind delete cluster --name $CLUSTER) and run again" >&2
  exit 1
fi
if [[ $corefile != *"$FAKE_PRIVATE_HOST"* ]]; then
  # The block is a variable of its own: a "}" in the replacement text of ${corefile/…/…} would end the expansion.
  hosts_block=$(printf 'ready\n    hosts {\n       %s %s %s\n       %s %s\n       fallthrough\n    }' \
    "$FAKE_PUBLIC_IP" "$FAKE_PUBLIC_HOST" "$FAKE_DOWNLOADS_HOST" "$registry_ip" "$FAKE_PRIVATE_HOST")
  corefile=${corefile/ready/"$hosts_block"}
  "${K[@]}" -n kube-system create configmap coredns --from-literal=Corefile="$corefile" --dry-run=client -o yaml | "${K[@]}" apply -f -
  "${K[@]}" -n kube-system rollout restart deploy/coredns >/dev/null
  "${K[@]}" -n kube-system rollout status deploy/coredns --timeout=120s
fi
done_step "Fakes deployed"

# The quickstart blocks (test/e2e/commands/quickstart.e1), as the docs show them. The Go suite declares the model
# provider with a labelled Secret (the docs' GitOps alternative): model-provider.yaml declares the
# fake model server instead of OpenRouter. The browser suite adds the same provider in the UI.
step "quickstart: namespace, model provider"
e1 namespace
if [[ $SUITE == go ]]; then
  e1 model-provider
  # Direct Anthropic and OpenAI providers on the same fake server (ADR 0069): not part of the quickstart.
  "${K[@]}" apply -f "$here/kind/model-provider-anthropic.yaml"
  "${K[@]}" apply -f "$here/kind/model-provider-openai.yaml"
fi
done_step "Namespace and model provider (quickstart blocks)"

# Build what the drivers need before the clock starts: compiling the Go driver (a cold build cache
# after a dependency change takes minutes) or installing the browser is not part of the quickstart
# a user follows.
case "$SUITE" in
go)
  step "build the quickstart driver (go test -c)"
  go test -c -o "$OUT/bin/e2e.test" ./test/e2e/
  done_step "Quickstart driver build"
  ;;
web)
  step "install the browser suite (pnpm, playwright)"
  # The web toolchain image (hack/e2e-toolchain/web.Dockerfile) has Chromium and its system packages
  # under PLAYWRIGHT_BROWSERS_PATH: then only check the browser (a no-op at the same Playwright
  # version), without --with-deps, which would run apt.
  if [[ -n ${PLAYWRIGHT_BROWSERS_PATH:-} ]] && compgen -G "$PLAYWRIGHT_BROWSERS_PATH/chromium-*" >/dev/null; then
    (cd web && pnpm install --frozen-lockfile && pnpm exec playwright install chromium)
  else
    (cd web && pnpm install --frozen-lockfile && pnpm exec playwright install --with-deps chromium)
  fi
  done_step "Browser suite install"
  ;;
esac

if [[ -n ${UPGRADE_FROM:-} ]]; then
  # The upgrade e2e replaces the install and the driver passes: it installs N-1 itself, seeds it, upgrades to this build.
  step "upgrade e2e from $UPGRADE_FROM (upgrade.sh)"
  OUT="$OUT" CLUSTER="$CLUSTER" FAKES="$FAKES" API_PORT="$API_PORT" GH_PORT="$GH_PORT" MCP_PORT="$MCP_PORT" MODEL_PORT="$MODEL_PORT" \
    "$here/upgrade.sh" 2>&1 | tee "$OUT/upgrade.log" || rc=$?
  if [[ ${rc:-0} == 77 ]]; then echo "upgrade e2e skipped (a prerequisite went away during the run)"; status=0; exit 0; fi
  [[ ${rc:-0} == 0 ]] || exit "$rc"
  done_step "Upgrade e2e: install N-1, seed, helm upgrade, converge, a new run"
  status=0
  printf '%s\n' "${summary[@]}"
  exit 0
fi

# The quickstart clock starts here (ADR 0049).
step "quickstart: helm install"
T0=$(date +%s)
e1 install
done_step "helm install --wait"

# Follow the log of each pod of these components for the rest of the run, one file a pod in $OUT/pod-logs (#1792):
# a later step can replace a pod, and diagnostics() reads only the pods that run at the end, and only on a failure.
# The egress listener is in koinon-mcp-gateway. reconciler and agentd log the "agent start phase" lines of the
# phase table (ADR 0132, #1334), which a green run needs too; the api log shows the requests that start an agent.
# hack/e2e-follow-logs-test.sh checks this list against the code and the chart: keep it one line of plain words.
followed_components=(api reconciler agentd mcp-gateway model-gateway)
for c in "${followed_components[@]}"; do
  KUBECTL="${K[*]}" "$here/kind/follow-logs.sh" "$OUT/pod-logs" "$NS" "app.kubernetes.io/component=$c" "koinon-$c" &
  pids+=($!)
  followers+=($!)
done

"${e1_env[@]}" "$root/hack/docs-e1.sh" run open >"$OUT/pf-api.log" 2>&1 &
pids+=($!)
"${K[@]}" -n "$FAKES" port-forward svc/fakegithub "$GH_PORT:8080" >"$OUT/pf-fakegithub.log" 2>&1 &
pids+=($!)
"${K[@]}" -n "$FAKES" port-forward svc/fakemcp "$MCP_PORT:8080" >"$OUT/pf-fakemcp.log" 2>&1 &
pids+=($!)
"${K[@]}" -n "$FAKES" port-forward svc/fakemodel "$MODEL_PORT:8080" >"$OUT/pf-fakemodel.log" 2>&1 &
pids+=($!)
for port in "$API_PORT" "$GH_PORT" "$MCP_PORT" "$MODEL_PORT"; do
  for _ in $(seq 60); do nc -z 127.0.0.1 "$port" 2>/dev/null && break; sleep 0.5; done
  nc -z 127.0.0.1 "$port" || { echo "port-forward to $port did not come up" >&2; exit 1; }
done

password=$(e1 password)
case "$SUITE" in
go)
  # The new admin password is named here so the quickstart pass and the stories pass agree on it, in either order.
  new_password="${KOINON_E2E_NEW_PASSWORD:-e2e-$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')}"
  # driver <label filter> <junit file> <json file> <log file> <go test timeout> [<ginkgo suite timeout>]: one pass of
  # the Ginkgo driver. Give the suite timeout a little below the go test timeout where the JUnit report must
  # survive a hang: Ginkgo then stops the suite itself and writes its reports; go test's own timeout kills the
  # process before Ginkgo writes them.
  # Worst cases (the job limit in e2e-kind.yml is 75 minutes on the schedule and on stories=true): set-up and image
  # builds about 10, quickstart pass 30, stories pass 15, backup and restore 5 (with
  # its restore specs), tear-down 5: 73 minutes. The stories pass measured about 4 minutes on kind (limit 15, about 3 times). Keep the sum below that limit when you change one of them.
  # The BACKUP_RESTORE step is the home restore drill (an idle
  # stop, an archive and two restores, about 15 minutes; spec limit 30, go test 35), which needs the 75-minute job limit too.
  driver() {
    KOINON_E2E_API_URL="http://127.0.0.1:$API_PORT" \
    KOINON_E2E_FAKEGITHUB_URL="http://127.0.0.1:$GH_PORT" \
    KOINON_E2E_FAKEMCP_URL="https://127.0.0.1:$MCP_PORT" \
    KOINON_E2E_FAKEMCP_CA="$FAKETLS/ca.crt" \
    KOINON_E2E_FAKEMODEL_URL="http://127.0.0.1:$MODEL_PORT" \
    KOINON_E2E_KUBECTL="$OUT/bin/kubectl" \
    KOINON_E2E_HELM="$OUT/bin/helm" \
    KOINON_E2E_CHART="$root/charts/koinon" \
    KOINON_E2E_FAKES="$FAKES" \
    KOINON_E2E_PASSWORD="$password" \
    KOINON_E2E_NEW_PASSWORD="$new_password" \
    KOINON_E2E_ESCAPE_SUBSTRATE="$([[ ${ESCAPE_MCP:-0} == 1 ]] && echo 1 || true)" \
    CLUSTER="$CLUSTER" \
    KOINON_E2E_T0="$T0" \
    KOINON_E2E_REPORT="$OUT/quickstart-timings.md" \
      bash -c 'cd "$1/test/e2e" && exec "$2" -test.timeout "$6" ${7:+-ginkgo.timeout="$7"} -ginkgo.v -ginkgo.junit-report="$4" -ginkgo.json-report="$5" -ginkgo.label-filter="$3"' _ "$root" "$OUT/bin/e2e.test" "$1" "$2" "$3" "$5" "${6:-}" 2>&1 | tee "$4"
  }
  # The quickstart pass leaves out the stories (label stories): they are not part of the queue's or a pull
  # request's run. The restore specs (label restore) run inside backup-restore.sh. SUITE_LABEL, when set, is the
  # whole filter (a developer's own choice).
  step "quickstart driver (go test ./test/e2e)"
  driver "${SUITE_LABEL:-!stories && !upgrade && !restore}" "$OUT/junit.xml" "$OUT/report.json" "$OUT/driver.log" 30m
  done_step "Quickstart driver"
  # The run-1 story suite (issue 992) is a second pass against the same install, before the escape and
  # backup steps change it. A red stories pass does not stop those steps; it fails the script at the end.
  # The stories run on after a red story (ContinueOnFailure, #1926), so a slow red night can reach the limit: the
  # suite timeout (13m) ends it before go test's (15m), and stories-junit.xml still names the red stories. The 2
  # minutes between them hold Ginkgo's cleanup after the timeout: the interrupted node and each cleanup node after it
  # (a story's DeferCleanup calls) get the default grace period of 30 s, so up to 4 of them, then the report.
  if [[ ${STORIES:-0} == 1 && -z ${SUITE_LABEL:-} ]]; then
    step "run-1 story suite (go test ./test/e2e, label stories)"
    if ! driver stories "$OUT/stories-junit.xml" "$OUT/stories-report.json" "$OUT/stories.log" 15m 13m; then
      if [[ ${STORIES_ADVISORY:-0} == 1 ]]; then
        echo "::warning::the run-1 story suite is red (advisory: the quickstart result is not changed); see stories.log"
        : >"$OUT/stories-red"
        # Keep the cluster evidence now: the cleanup trap collects it only when the run status is non-zero
        # (issue 1556). The run status does not change.
        diagnostics
      else
        stories_failed=1
      fi
    else
      # The workflow uploads this marker as the artifact `stories-green` (a manual bisect of a story regression,
      # STORIES_RED=1, reads it to find the newest nightly whose stories passed; CI no longer sets that: #1926) and
      # in `stories-result` (the `stories issue` job closes the stories-red issue on it).
      : >"$OUT/stories-green"
    fi
    done_step "Run-1 story suite"
  fi
  ;;
web)
  step "browser e2e (playwright, web/e2e-real)"
  # The first spec replaces the bootstrap password; the others sign in with this one (web/e2e-real/session.ts).
  # KOINON_E2E_FAKEMCP_CA is the fake MCP server's CA, which mcp-servers.spec.ts registers on the server record.
  (cd web && KOINON_API_URL="http://127.0.0.1:$API_PORT" \
    KOINON_E2E_FAKEGITHUB_URL="http://127.0.0.1:$GH_PORT" \
    KOINON_E2E_FAKEMCP_CA="$FAKETLS/ca.crt" \
    KOINON_E2E_PASSWORD="$password" \
    KOINON_E2E_NEW_PASSWORD="${KOINON_E2E_NEW_PASSWORD:-e2e-browser-$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')}" \
    KOINON_E2E_FAKEMODEL_URL="http://fakemodel.$FAKES.svc:8080/v1" \
    PLAYWRIGHT_OUTPUT_DIR="$OUT/playwright" \
    pnpm exec playwright test -c playwright.real.config.ts) 2>&1 | tee "$OUT/web.log"
  done_step "Browser e2e"
  echo "Browser e2e (Playwright, web/e2e-real) passed in $(( $(date +%s) - ts )) s; details in web.log." >"$OUT/quickstart-timings.md"
  ;;
esac

if [[ ${BACKUP_RESTORE:-0} == 1 ]]; then
  [[ $SUITE == go ]] || { echo "BACKUP_RESTORE=1 needs SUITE=go" >&2; exit 2; }
  # The database and keys drill (backup-restore.sh) runs first: it restores the install in place and does not depend on the
  # driver. The home restore drill (#1090 part 3: the agent home, through Koinon's checkpoint path) turns home checkpoints
  # on with helm upgrade, so it runs last.
  step "backup and restore (commands/backup-restore.e1)"
  # The drill runs the restore specs of the Go driver (label restore, #1335): they sign in as the quickstart's admin
  # and read the fake MCP server's request log through run.sh's forward. They open their own forward to koinon-api.
  OUT="$OUT" \
    KOINON_E2E_API_URL="http://127.0.0.1:$API_PORT" \
    KOINON_E2E_FAKEMCP_URL="https://127.0.0.1:$MCP_PORT" \
    KOINON_E2E_FAKEMCP_CA="$FAKETLS/ca.crt" \
    KOINON_E2E_PASSWORD="$password" \
    KOINON_E2E_NEW_PASSWORD="$new_password" \
    "$here/backup-restore.sh" 2>&1 | tee "$OUT/backup-restore.log"
  done_step "Backup, keys export, restore and verify"
  cat "$OUT/backup-restore/timings.md" >>"$OUT/quickstart-timings.md"
  step "home restore drill on Substrate (go test ./test/e2e, label home-restore)"
  driver home-restore "$OUT/home-restore-junit.xml" "$OUT/home-restore-report.json" "$OUT/home-restore.log" 35m
  done_step "Home restore drill (checkpoint, archive, refused wrong digest, verified restore)"
fi

status=${stories_failed:-0}
echo
echo "| Phase | Wall clock |"
echo "| --- | --- |"
printf '%s\n' "${summary[@]}"
echo "| **Whole script** | **$(( $(date +%s) - t_all )) s** |"
echo
echo "Quickstart steps (from helm install):"
cat "$OUT/quickstart-timings.md"

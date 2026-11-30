<!-- SPDX-License-Identifier: Apache-2.0 -->

# Dev loop with Tilt (plan item X1, ADR 0039)

`tilt up` builds the Koinon images and deploys `charts/koinon` into the namespace `koinon`, the same
chart a user installs, with the values in `hack/dev/`. It replaces the earlier kustomize manifests.
There are two profiles, picked by the kube context: **kind** (`kind-koinon-*`, the default for
everyone, no configuration) and **remote** (a cluster of your own, configured in a git-ignored file).

| | `kind` | `remote` |
| --- | --- | --- |
| Context | `kind-koinon-*` (`make dev-kind-up` makes `kind-koinon-dev`) | any context listed under `contexts` in `hack/dev/local.yaml` |
| Registry | `localhost:5001`, a local registry that `make dev-kind-up` starts; ko and `docker push` push there | yours (`registry` in local.yaml); Tilt pushes there |
| Sandbox runtime | gVisor at the dev tier (kind has no VM runtime) | `substrate.runtimeClassName` (for example `kata`) |
| Substrate | not installed by `make dev-kind-up`: install it as in [substrate-install.md](substrate-install.md) | the one already on the cluster (`substrate.*`) |
| Model | the fake model server (model `repo-helper`) | the provider manifest named by `modelProvider`, or add one in the UI |
| GitHub | the fake GitHub App API | not configured |
| Values | `hack/dev/values.yaml` + `values-kind.yaml` | `hack/dev/values.yaml` + local.yaml's keys and `values` files |

The Tiltfile refuses every other context, so a stray `tilt up` cannot touch another cluster.

## What Tilt runs

- `koinon-api`, `koinon-reconciler`, `koinon-agentd`: built with ko (`./cmd/...`) on every Go
  change, injected into the chart's pods. Each image also gets the tag `dev`, which the chart uses
  where Tilt cannot inject (the preflight Job's probe pods).
- `harness-<name>`: `make harness-<name>` (tag from `hack/harness-tag.sh`), then `docker push`
  (to the local registry on kind). The chart gets that tag, so a harness change rolls the reconciler. Only `opencode`
  exists in v0.1 (ADR 0059): `tilt up -- --harnesses=opencode`.
- `postgres` (CloudNativePG `Cluster` from the chart), `koinon-migrate-install` (`koinon-api
  migrate`), `koinon-preflight`, `koinon-ensure-secrets` (`koinon-api ensure-secrets`: the generated database and
  bootstrap-admin passwords, created once and never overwritten), `koinon-gateway` (standalone agentgateway), `koinon-config` (the
  rest of the chart's objects).
- `web-deps`, `web`: the Vite dev server for `web/` on http://localhost:5173, proxying the API.
  `tilt up -- --web=false` leaves it out.
- The API is port-forwarded to http://localhost:8080.

The chart's hooks are rendered by `helm template` but applied without hook semantics: the preflight,
ensure-secrets and migration Jobs are ordinary resources ordered with resource dependencies, and
their `hook-delete-policy` is ignored (the Jobs stay after they succeed). The chart renders no
password and no gateway config, so Tilt needs no workaround for `helm template`; the gateway's
config ConfigMap is created by the reconciler.

## kind

Needs Docker, kind, kubectl, helm, jq, Go, ko, Tilt and pnpm (versions in
[CONTRIBUTING.md](../../CONTRIBUTING.md#requirements)). Everything is pulled anonymously. If your
Docker config uses a credential helper that is locked or hangs (a Mac with a locked keychain), point
`DOCKER_CONFIG` at a directory with an empty `config.json` for the Koinon commands: the pulls are anonymous.

```sh
make dev-kind-up          # kind cluster kind-koinon-dev: kube-network-policies and CNPG (about 1 minute); then install Substrate
tilt up                   # the current context is kind-koinon-dev
# or, without the UI: tilt ci
make dev-kind-down        # delete the cluster
```

The cluster uses pod subnet 10.251.0.0/16 and Service subnet 10.250.0.0/16 (`test/e2e/kind/kind-config.yaml`, shared with the e2e),
not kind's defaults, which equal the ranges of many host clusters.

Another name: `DEV_KIND_CLUSTER=koinon-foo make dev-kind-up`
and a context named `kind-koinon-foo`. A fresh `tilt ci` takes about a minute with a warm Go cache.

### Local registry and cached images (#45)

`make dev-kind-up` and the kind e2e (`test/e2e/kind/up.sh`) start, next to the cluster, with
`test/e2e/kind/registry.sh`:

- `kind-registry` (`127.0.0.1:5001`): the push target. Koinon's images (ko, the OpenCode harness, the fakes)
  are pushed to `localhost:5001` and the node pulls them from it, so a layer the registry already has is
  not sent again. `kind load` copied every image into every node on every run. The registry is shared by
  every kind cluster on the Docker host, so the e2e and the drill push to `localhost:5001/<cluster>/...`
  (`test/e2e/kind/imagerepo.sh`): two runs next to each other (two lanes, or your `koinon-e1` and the
  e2e-remote runner) never overwrite each other's `:e2e` tags. The static `localhost:5001` in
  `test/e2e/kind/koinon-values.yaml`, `fakes.yaml` and the drill topology is rewritten to that path when a
  run uses it; `hack/dev/values-kind.yaml` (Tilt, unique tags) keeps `localhost:5001`. Every chart
  image still goes through `koinon.imageRef`. The ConfigMap `kube-public/local-registry-hosting` (KEP-1755)
  names it for tools that read it.
- `kind-proxy-ghcr-io` and `kind-proxy-registry-k8s-io`: pull-through caches of the two hosts the install
  pulls third-party images from (CloudNativePG, kube-network-policies,
  agentgateway). Each node's containerd (`/etc/containerd/certs.d/<host>/hosts.toml`) asks the cache
  first and falls back to the upstream, without rewriting the reference: names and digests are
  the ones production uses, and no admission policy list differs. They never hold a credential and publish no
  port. `KIND_PROXY_HOSTS="ghcr.io registry.k8s.io docker.io"` changes the list.

None of the three authenticates, and `kind-registry` accepts pushes from anything on the kind network, which
includes every pod (the nodes are on it). That is fine for a disposable dev or CI cluster and is why this
setup is not for anything else. An actor cannot connect to them: its egress policy allows the Koinon gateway and nothing else
(ADR 0120). No spec reaches them from an actor on kind; the escape case that did ran on the OpenShell driver
(removed in #1094, see `docs/dev/escape-substrate.md`). The platform's own pods can reach
them; nothing tests or prevents that.

The registries outlive the cluster (`make dev-kind-down` keeps them, so the next cluster starts warm).
`test/e2e/kind/registry.sh stop` removes them once no kind cluster is left on the host (another lane's run
may be using them; `--force` stops them anyway), and `KIND_PROXY_PURGE=1` also removes the cached blobs and
the pushed images. Each run overwrites its cluster's tags and a layer is stored once, so the push registry
grows only by layers no tag names any more; purge it now and then. Running `up.sh`
again reuses them. The registry port is `KIND_REGISTRY_PORT` (default 5001). The e2e sets the pull policy of
its images to `Always`, so a reused cluster never runs an older image under the same tag. A harness changed
on a reused cluster needs a new tag (the content tag of `hack/harness-tag.sh` does that).

In CI, `e2e-kind.yml` restores the caches' storage with `actions/cache` (key: a hash of the pin files) and
`main` saves it; a miss only costs the pulls. `test/e2e/run.sh` prints the seconds of every step (registry,
kind, each operator, images, push) and `quickstart-timings.md` collects them: compare a run before and after
on the same machine before quoting a gain.

## Remote cluster

For a cluster that is not kind (a dev cluster of your own, a VM runtime for the `vm` isolation tier):
you need a container registry the cluster can pull from, Agent Substrate
and the CloudNativePG operator on it (the install preflight names anything missing), and `docker login`
for the registry.

```sh
cp hack/dev/local.example.yaml hack/dev/local.yaml     # git-ignored; edit it
cp hack/dev/model-provider.example.yaml hack/dev/model-provider.local.yaml   # optional, git-ignored
tilt up --context my-dev-cluster
```

`local.yaml` names, and never holds, secrets:

| Key | Meaning |
| --- | --- |
| `contexts` | kube contexts this profile may deploy to (required) |
| `registry` | where Tilt pushes images and the cluster pulls them (`image.registry`; required) |
| `platform` | build platform of the nodes (default `linux/amd64`) |
| `imagePullSecret` | name of a pull Secret you created in `koinon` |
| `substrate.controlAddress`, `.routerAddress`, `.tokenAudience`, `.caSecret`, `.runtimeClassName` | the Substrate control plane and router addresses, the token audience, the CA Secret and the sandbox runtime class (the chart's `execution.substrate.*` and `execution.runtimeClassName`) |
| `modelProvider` | a manifest declaring the default org's model provider (ADR 0056) |
| `values` | extra chart values files, for the model endpoint's network policy and egress hosts |
| `namespaceLabels` | labels added to the `koinon` namespace |

The command line overrides the file (`--helm-set`, `--platform`).

Tilt builds for the platform you set; images are pushed with `docker push` (harnesses) and ko (Koinon).

A profile for your own cluster goes in `hack/dev/local.yaml`; it is not tracked.

## Logging in

The `koinon-ensure-secrets` Job generates the bootstrap admin password into the Secret
`koinon-bootstrap-admin` once and never overwrites it. Nothing is stored in the repository.

```sh
kubectl --context <your context> -n koinon get secret koinon-bootstrap-admin -o jsonpath='{.data.password}' | base64 -d
```

Log in as `admin`. Dev images do not embed the UI, so use the Vite
server on http://localhost:5173 (see [web.md](web.md)); the API itself is on http://localhost:8080.

## Overrides

`tilt up -- --help` lists the options: `--mode`, `--harnesses`, `--platform`,
`--helm-set key=value` (repeatable), `--web`.

## Troubleshooting

- `kube context ... is not a Koinon dev cluster`: switch to a `kind-koinon-*` context, or list the
  context under `contexts` in `hack/dev/local.yaml`.
- `ImagePullBackOff` with 401 on a remote cluster: the pull Secret named by `imagePullSecret` is
  missing or wrong. The Substrate worker namespace needs its own pull access to
  `harness-*` in your registry.
- `koinon-preflight` fails: it names the missing prerequisite (Agent Substrate, the
  RuntimeClass, CloudNativePG). Its Job is kept for `kubectl --context <your context> -n koinon logs job/koinon-preflight`.
- `tilt down` deletes the release objects including the database and its volume.

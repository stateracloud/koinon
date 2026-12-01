# test

End-to-end tests (kind), harness contract tests and the sandbox escape suite (ADR 0025).

- `e2e/`: the quickstart on kind (plan item E1). `make test-e2e-kind` (or `test/e2e/run.sh`)
  creates the kind cluster `koinon-e1` with the prerequisites (`e2e/kind/up.sh`: kube-network-policies,
  CNPG), installs Agent Substrate on the gVisor class (`e2e/kind/substrate.sh`), builds the images with ko and buildx into
  it, deploys the fake model server and the fake GitHub (`cmd/koinon-fakegithub`), runs
  `helm install`, and drives login, connection, agent, ticket, approval and pull request through
  the API, printing the wall clock of each step. It deletes the cluster unless `KEEP=1`. Without
  `KOINON_E2E_API_URL` the Go suite skips. CI: `.github/workflows/e2e-kind.yml` (manual).

- `harnesses/`: harness contract suite. Runs each harness image in Docker as the sandbox would and drives
  it over ACP against the fake model server. It needs the harness images, so `make test` (and CI's
  unit job) leave it out; `make test-harnesses` builds the images and then runs it. Needs Docker.
- `escape/`: sandbox escape suite (ADR 0025, plan item E2), in two parts:
  - `make test-admission` (label `admission`): the chart's ValidatingAdmissionPolicies, rendered
    with `helm template` and applied to a real API server from envtest. They fence the Substrate worker
    namespace and the platform's own objects (worker pods, the guest key, the audit writer). Runs in CI
    (`escape-admission` job); skipped without `KUBEBUILDER_ASSETS`.
  - `make test-escape-substrate` (label `substrate`): the live isolation specs of one Substrate tier on a cluster you
    point it at (`docs/dev/escape-substrate.md`). Not in CI.
  - Leak guard exfiltration: the Substrate form runs inside the kind e2e (`ESCAPE_MCP=1`, `test/e2e/substrate_test.go`,
    #1428), as a raw MCP client in the agent's own actor. `docs/dev/ci.md` has the details.

  Kata and gVisor isolation itself (the VM boundary, guest seccomp) is only exercised by the live Substrate specs, not in CI.

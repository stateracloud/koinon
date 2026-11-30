---
status: accepted
date: 2026-10-21
area: runtime-sandbox
tags: [flavors, harness]
decides: design.md#35
---
# 0035. v0.1 flavors: OpenCode, Hermes and pi over ACP

- Status: Accepted; amended by [0059](0059-v01-opencode-only.md) and [0112](0112-harness-definitions.md)
- Date: 2026-10-21
- Area: runtime-sandbox
- Tags: flavors, harness
- Decision: [design.md#35](../design.md)

## Context

A *flavor* selects the harness image an agent runs; everything else about the agent is the same
across flavors ([0009](0009-agent-runtime.md)). `agentd` drives the harness over the Agent Client
Protocol (ACP) ([0016](0016-harness-and-deployment.md)), so each flavor needs:

- an ACP server
- session persistence and reload ([0029](0029-run-level-resume.md))
- a configurable model endpoint, pointed at agentgateway
  ([0040](0040-agentgateway-model-and-mcp-gateway.md))
- support for instruction files for memory ([0033](0033-file-based-memory.md))

The project is open source and model-agnostic, so the v0.1 harnesses should be open source and work
with any model.

## Decision

- **v0.1 ships three flavors.** All are MIT-licensed and all are driven over ACP:
  - **OpenCode**, through `opencode acp`
  - **Hermes**, through `hermes acp`
  - **pi**, through the `pi-acp` adapter, which wraps pi's RPC mode
- **Claude Code and Codex come later**, using the `claude-agent-acp` and `codex-acp` adapters.
- **Flavor images** are built on the OpenShell base sandbox image
  ([0015](0015-agent-environment-and-browser.md)). OpenShell publishes no harness images, so Koinon
  builds them.
- **Each flavor ships a contract:**
  - the ACP command
  - the resume mode (`session/resume` or `session/load`), plus quirks
  - how the model base URL is configured
  - instruction file names
  - home exclude paths

  Flavor contract tests in CI check each contract ([0025](0025-testing-strategy.md)).

## Alternatives considered

- **Claude Code and Codex first** _(reconstructed)_: popular, but tied to one vendor's models.
  Claude Code's ACP adapter is Apache-2.0; the `codex-acp` license is unclear (GitHub shows
  NOASSERTION). Kept for later.
- **One flavor only, for example OpenCode** _(reconstructed)_: less work, but it would not prove
  that the flavor contract is general.
- **A Koinon-built harness** _(reconstructed)_: full control, but it duplicates mature open source
  agents.

## Consequences

- Positive:
  - Three independent harnesses keep the flavor interface honest.
  - All work with OpenAI-compatible endpoints through agentgateway.
  - All have permissive licenses.
- Negative, from the per-harness caveats:
  - **pi has no native ACP**: `pi-acp` is a third-party, "MVP-style" adapter (v0.0.34) with its own
    session map (`~/.pi/pi-acp/session-map.json`). It does not forward client-provided MCP servers
    to pi, so pi agents get MCP tools only through pi's own config, written by Koinon _(inferred)_.
  - **pi-acp offers `session/load` but not `session/resume`**, so resumes replay history.
  - **OpenCode requires the session's original `cwd`** on load, which Koinon must persist.
  - **Hermes's `resume_session` silently starts a new session** on an unknown ID; `agentd` must
    detect this.
  - Hermes is a general agent with a messaging gateway; Koinon uses only its ACP mode, and its
    gateway features stay disabled _(inferred)_.
- Follow-ups:
  - Flavor contract spec and a test harness, run against the fake model server.
  - Build and sign the three flavor images.
  - Consider contributing resume support to pi-acp upstream.

## Open questions

- Should Koinon fork or vendor pi-acp if upstream stalls?
- Is Hermes's broader tool set (messaging, self-improvement) disabled by config, or by OpenShell
  policy, or both?
- Which flavor does the v0.1 demo template use ([0036](0036-v01-demo.md))?

## Amendment (2026-10-26)

v0.1 ships OpenCode only; Hermes and pi are removed and come back, if at all, in a later release.
The flavor seam (descriptor table, template field, database column, API field) stays. See
[0059](0059-v01-opencode-only.md).

## Upstream verification

Checked 2026-10-21:

- **OpenCode** (anomalyco/opencode, MIT):
  - `opencode acp` speaks JSON-RPC over stdio, with load, resume, list and fork.
  - It accepts an OpenAI-compatible provider (`@ai-sdk/openai-compatible`, `baseURL`).
  - https://opencode.ai/docs/acp/
- **Hermes** (NousResearch/hermes-agent, MIT, v0.22.2): `hermes acp`, with load, resume and list,
  and `model.base_url` / `OPENAI_BASE_URL`. https://github.com/NousResearch/hermes-agent
- **pi** (earendil-works/pi, MIT): no ACP, `pi --mode rpc`, `models.json` `baseUrl`.
  https://github.com/earendil-works/pi
- **pi-acp** (svkozak/pi-acp, MIT, v0.0.34): `loadSession` and `list`, no resume, and MCP servers
  from the client aren't forwarded. https://zed.dev/acp/agent/pi
- **Later adapters:** `agentclientprotocol/claude-agent-acp` (Apache-2.0) and
  `zed-industries/codex-acp` (license unverified).

## Amendment (2026-11-11)

[0112](0112-harness-definitions.md) replaces the flavor concept: an agent selects a harness, and a harness definition
(built-in or custom) records how to obtain and run it. A harness is added by registering a definition,
not by a table entry and an image. The flavor contract of this ADR becomes the contract of ADR 0112,
decisions 5 to 9. The rename is groundwork before the core release; the rest is built after it.

## Amendment (2026-11-20)

The harness images are built on plain `docker.io/library/ubuntu` (24.04), pinned by digest, not on
`nvcr.io/nvidia/base/ubuntu` (#1182). The NVIDIA image holds only Ubuntu 24.04 content, but NVIDIA names
no licence for it and its NGC terms may not allow public redistribution. We chose it only because it was
OpenShell's default, and OpenShell leaves in v0.1 ([#1094](https://github.com/stateracloud/koinon/issues/1094)).
The image adds an `apt-get upgrade` from the pinned Ubuntu snapshot and keeps the `ca-bootstrap` stage (plain
Ubuntu has no CA bundle). No apt call of the build reaches the live archive (#1577): `ca-bootstrap` fetches the
pinned `ca-certificates` .deb from the snapshot with `ADD --checksum` and unpacks it with `dpkg-deb`, and the `dl`
stage installs curl from the snapshot. `hack/ubuntu-snapshot-bump.sh` moves the .deb checksum with the snapshot
and the pin. The image sets its own title, vendor, description and licenses labels; the
licenses label points to the notices in `/usr/share/doc/koinon-tools`. See
[0015](0015-agent-environment-and-browser.md).

## Amendment (2026-11-30)

A harness build does not call `snapshot.ubuntu.com` any more (#1578). The apt layer that the 2026-11-20 amendment
describes is built once into a base image, `ghcr.io/stateracloud/koinon/harness-base`, from
`harnesses/base/Dockerfile`. A second target, `harness-base-fetch`, adds `curl` for the download stages. The
`harness-base` workflow builds them only when `UBUNTU_SNAPSHOT` or another input of the base changes. The workflow
signs each digest with cosign (keyless, from `main`). The harness `Dockerfile` has no apt step: it starts `FROM` the
digest in `ARG BASE` (and `ARG FETCH_BASE`), and `ARG BASE_SNAPSHOT` must equal the snapshot of the base, which the
build checks. The base is the only place that holds the `name=version` pins and the `ca-bootstrap` stage, and its
`UBUNTU_SNAPSHOT` is the source of the snapshot ID. The harness `Dockerfile` repeats the ID and the sha256 of the base
file (`BASE_SNAPSHOT`, `BASE_SOURCE`) only to check the base against them. `hack/ubuntu-snapshot-bump.sh` edits `harnesses/base/Dockerfile`. A build with no network to
`*.ubuntu.com` now passes. The gain: the harness build no longer fails when the snapshot service fails, and a
reviewer can verify the base with `cosign verify` and its digest. A snapshot bump publishes first: the `ubuntu-snapshot`
workflow does not open a pull request that changes the base alone. It starts the `harness-base` workflow on `main` with
the new snapshot as an input. That workflow applies the bump on its runner, builds and signs the base from `main`
(the signature identity stays `refs/heads/main` only), and then opens one pull request that carries the bump and the
new digests together. So `harness-apt-base.sh check --strict` passes on that pull request and no gate is waived. The
cost: a security update goes through a publish before review, and the image registry becomes a build input. The base must pass the age
check of [0079](0079-dependency-cooldown.md): its Ubuntu base image and its snapshot ID are checked, and its own
timestamps are the snapshot date.

## Links

- [0016 Execution backend and agentd](0016-harness-and-deployment.md), [0029 Run-level resume](0029-run-level-resume.md)
- [0037 Tooling](0037-tooling.md) (ACP Go SDK), [0040 agentgateway](0040-agentgateway-model-and-mcp-gateway.md)

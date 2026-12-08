<!-- SPDX-License-Identifier: Apache-2.0 -->

# Gateway load tests

- Status: Accepted (issue 280, part of #1334; ADR 0097 step 2)
- Area: engineering-process
- Tags: testing, mcp, models, budgets

The load suite measures `koinon-gateway` under concurrent calls, on its two paths: the MCP path
(`internal/mcpgateway`) and the model path (`internal/modelgateway`). Each path has a direct run with no
gateway, with the same calls to the same fake server, so the gateway's overhead is the difference.
It runs in the cloud only. It is not a CI job, and `make test` does not run it.

agentgateway is removed (ADR 0132). The agentgateway rows of the MCP baseline below are the frozen
2026-11 baseline: they are the comparison of the two drivers that issue 280 asked for, and they are not
measured again. The model path has one driver, `koinon-gateway`.

## Use this page when

You change the gateway (`internal/mcpgateway`, `internal/modelgateway`, `internal/cmd/koinongateway`) and
want to know what it costs in latency and throughput. Or you record a new baseline.

## What the suite does

MCP path (fake MCP server `cmd/koinon-fakemcp`):

| Scenario | What it measures |
|---|---|
| `direct` (no gateway) | The fake MCP server alone. A gateway's overhead is its numbers minus these. |
| `tools/call` | N sessions each call one tool in a loop (closed loop). N is 1, 16, 64 and 256. |
| `stream 20x500ms` | 64 calls at once, each held open for 10 s with 20 progress notifications. |
| `drain after SIGTERM` | Calls of 1 s run while the process gets SIGTERM. The gateway must serve for `--shutdown-delay`, then refuse. No call that started before the delay ends may fail, so `firstError` must come after the delay. |
| `restart under load` (agentgateway, frozen) | Calls of 1 s ran while the container was stopped (SIGTERM) and started again. `stall` (the longest time with no successful call) is the outage. |

Model path (fake model server `cmd/koinon-fakemodel`, OpenAI chat completions):

| Scenario | What it measures |
|---|---|
| `direct` (no gateway) | The fake model server alone, with the same calls. |
| `chat/completions` | N callers each make a non-streaming call in a loop (closed loop). N is 1, 16, 64 and 256. Each call has the usage of 1000 input and 100 output tokens. |
| `stream 24x500ms` | 64 streams at once, each of 24 SSE events 500 ms apart (about 11.5 s). The notes give the events received against the events expected, and the time to the first event (p50, p99). The spec asserts no failed stream and every event forwarded. |
| `drain after SIGTERM (stream 12x250ms)` | 32 callers hold streams of about 2.75 s while the process gets SIGTERM at 4 s, with `--shutdown-delay` 2 s. The model path has its own drain rule (`internal/cmd/koinongateway/main.go`): after the delay it answers new calls with 503 `draining`, lets the streams in flight finish (up to `--drain-timeout`), and exports their usage records after the listener closes. The spec asserts that no call that started before the drain fails, and that koinon-api gets one usage record per served call. |
| `budget agent-N` | N callers at once use one key. The key's limit is 3.5 calls ($0.01575 at $0.0045 a call). The calls take 100 ms, so many are in flight. The notes give the calls served, the calls past the limit, and the spend over the limit. The spec asserts the bound below. |
| `budget org-64` | 64 callers at once use 4 keys of one org (16 each). Every key has the same limit of 3.5 calls, as `ledger.AgentLimit` pushes an org's remainder to each key of the org. |

The budget bound. The gateway charges a call when it ends and refuses a key once its counter has
reached the limit (`internal/modelgateway/budget.go`). So "a limit can be overshot by up to one
in-flight response per concurrent call" (`gateway.Limit`, ADR 0097 decision 5). In calls: a key serves
at most ceil(limit) calls, plus one call for each of its other callers that is in flight when the call
that reaches the limit is charged: ceil(limit) + N - 1. In money: the spend past the limit is less than
N calls. The spec asserts, for each key, that it serves at least ceil(limit) calls (it spends its
limit) and at most this bound, that every failed call is a budget refusal (429 `budget_exceeded`), and
that koinon-api gets one usage record for each served call. For an org, the bound is the sum of the
bounds of its keys: the gateway has no org counter, so an org can spend its remainder once on each key
before the ledger records the spend.

A worker that gets an error closes its session (MCP) and opens a new one for its next call, as a client
does. The open is part of that call's time and its error. A failed call is not in the latency numbers.

The `tools/call` and `chat/completions` runs have a 2 s warm-up that is not counted (the stream, drain and
budget runs have none). The numbers are: calls (successful ones), errors, error rate (errors over calls
plus errors), calls per second (successful calls over the run length), and p50, p95, p99 and max latency
(nearest rank).

Not in the suite:

- **Replica restart with a second replica.** The suite stops one replica. A second replica behind a
  Service needs a cluster.
- **The Anthropic Messages route.** The model scenarios use chat completions. The two routes share the
  handler, the budget stop and the usage tap; only the tap's event parser differs.

## Run it

You need a Linux machine, Docker and Go. The script refuses to run on macOS. Other work on the machine
changes every number: start a baseline when the 1-minute load average is low (below 1 on 4 cores).

```sh
make load-gateway                          # the full run: 15 s per level, 4 levels, both paths (about 8 min)
make load-gateway LOAD_ARGS=--quick        # 3 s, levels 1 and 16: checks that the suite runs
KOINON_LOAD_DURATION=30s hack/load-gateway.sh --out /tmp/load
```

The script writes `environment.txt` (the machine, and the load average before and after the run),
`results.jsonl`, `report.md` and `run.log` to `load-results/<time>/` (not committed). Every number depends
on the machine: say which one you used, and give the load average with the numbers.

How it is built:

- `koinon-fakemcp -load-tools` (one process, built by the test) is the MCP server. It has the extra tool
  `stream_progress`. The gateway injects its credential (`X-Api-Key`) on every call.
- `koinon-fakemodel -scripts <dir>` (one process, built by the test) is the model server, with the load
  scripts of `internal/gateway/loadtest/fakemodel.go`. A stream's events are spaced by the script fault
  `eventInterval`.
- `koinon-gateway` runs in the test process (`run`, as `main` calls it) and follows a State stream from
  that process. The State server of the test also receives the usage export and counts the records by
  key. All calls go over the loopback.
- The MCP replicas run with the caps on tool calls in flight (#1359) off, as in the 2026-11 baseline:
  the suite measures the gateway, not the cap. The model replicas run the model path only.

Files: `internal/gateway/loadtest` (harness, the fake servers, the direct runs),
`internal/cmd/koinongateway/load_test.go` (MCP path) and `internal/cmd/koinongateway/model_load_test.go`
(model path). The driver tests have the build tag `load` and the Ginkgo label `load`. The unit tests of
the harness (`loadtest_test.go`) have neither and run in `make test`: they are fast and need no Docker.

## Cloud VM notes

- The load generator, the fake servers and the gateway share the VM's cores. Throughput is the sum, not
  the gateway alone. Read the `direct` rows to see the share of the generator.
- The fake model server keeps a list of every request it gets (for `/_fake/requests`). In a long run
  the list grows by some hundred MB; it is part of the direct numbers.
- agentgateway (frozen rows only): the cloud VM kernel has no IPv6, so the suite set `IPV6_ENABLED=false`.

## Baseline: model path (2026-12)

Run of 2026-12-08: commit `f7db1d63` with this change, 15 s per level, 2 s warm-up. Machine: cloud VM,
Linux 6.18, 4 vCPU (Intel Xeon 2.10 GHz), 15.7 GiB, Go 1.27.4, Docker 29.9.3. Load average at the start:
0.98, 1.66, 1.85 (1, 5, 15 min); at the end 3.11, 4.29, 3.15 (the suite itself uses the 4 cores).

| driver | scenario | conc. | calls | errors | calls/s | p50 | p95 | p99 |
|---|---|--:|--:|--:|--:|--:|--:|--:|
| direct | chat/completions | 1 | 48208 | 0 | 3214 | 0.30 ms | 0.44 ms | 0.58 ms |
| direct | chat/completions | 16 | 385690 | 0 | 25712 | 0.42 ms | 1.63 ms | 3.98 ms |
| direct | chat/completions | 64 | 434504 | 0 | 28957 | 1.54 ms | 6.82 ms | 10.79 ms |
| direct | chat/completions | 256 | 306274 | 0 | 20410 | 8.42 ms | 34.34 ms | 55.24 ms |
| koinon-gateway | chat/completions | 1 | 21334 | 0 | 1422 | 0.52 ms | 1.10 ms | 5.93 ms |
| koinon-gateway | chat/completions | 16 | 40810 | 0 | 2720 | 4.40 ms | 15.50 ms | 24.17 ms |
| koinon-gateway | chat/completions | 64 | 91514 | 0 | 6099 | 8.36 ms | 25.49 ms | 40.28 ms |
| koinon-gateway | chat/completions | 256 | 102782 | 0 | 6837 | 33.19 ms | 80.30 ms | 114.61 ms |

Long streams (64 streams of 24 events, 500 ms apart): direct 4608 of 4608 events, first event p50
4.50 ms, p99 7.37 ms; `koinon-gateway` 4608 of 4608 events, first event p50 2.09 ms, p99 29.40 ms. No
stream failed. The stream length (11.52 s) is the same through the gateway.

Drain (32 callers, streams of 2.75 s, SIGTERM at 4 s, `--shutdown-delay` 2 s): the drain starts at
6.0 s. The streams in flight then finish at about 8.3 s, and the first failed call starts at 8.3 s (a new
call after the listener closed). No call that started before the drain failed. koinon-api got a usage
record for each of the 96 served calls.

Budget overshoot (limit 3.5 calls = $0.01575; a call costs $0.0045 and takes 100 ms):

| case | callers | served | past the limit | bound (calls) | spend | over the limit |
|---|--:|--:|--:|--:|--:|--:|
| agent-1 | 1 | 4 | 0 | 4 | $0.0180 | $0.0023 |
| agent-16 | 16 | 16 | 12 | 19 | $0.0720 | $0.0563 |
| agent-64 | 64 | 64 | 60 | 67 | $0.2880 | $0.2723 |
| agent-256 | 256 | 256 | 252 | 259 | $1.1520 | $1.1363 |
| org-64 (4 keys) | 64 | 68 | 64 | 76 | $0.3060 | $0.2903 |

"Past the limit" is the calls after the ceil(3.5) = 4 calls that reach the limit. Every run is within
the bound of `gateway.Limit` and ADR 0097. Every failed call was a budget refusal, and koinon-api got
one usage record per served call.

How to read this:

- The model path has no errors at any level. Its overhead over the direct call is 0.2 ms at p50 with
  one caller. At 16 to 256 callers the gateway and the generator share the 4 cores, so the throughput of
  the gateway is about a quarter to a third of the direct run.
- The time to the first event of a stream does not grow through the gateway at p50. At p99 it adds
  about 22 ms with 64 streams. Every event is forwarded.
- The overshoot is close to the bound, not close to zero: when N calls start at the same time, all N
  pass the check before the first one is charged. With one caller the spend stops after the call that
  reaches the limit (less than one call over it). For an org, each key gets the org's remainder, so 4
  keys spend it about 4 times. The call reservation of ADR 0097 step 3 removes this overshoot.

## Baseline: MCP path (2026-11, frozen)

First run: commit `64e9f063`, 15 s per level, 2 s warm-up. Machine: cloud VM, Linux 6.18, 4 vCPU (Intel Xeon
2.10 GHz), 15.7 GiB, Go 1.27.4, Docker 29.10.0. The load generator, the fake server and `koinon-gateway`
share these 4 cores. agentgateway is the pinned image (`sha256:60216aaf...`). The client keeps a pool of
idle connections for all sessions. (With the default pool of 2 idle connections per host, the client
opens a new connection for nearly every call, and agentgateway shows transport errors from port
exhaustion.) agentgateway is removed (ADR 0132): its rows are not measured again.

| driver | scenario | conc. | calls | errors | calls/s | p50 | p95 | p99 |
|---|---|--:|--:|--:|--:|--:|--:|--:|
| direct | tools/call | 1 | 29654 | 0 | 1977 | 0.44 ms | 0.87 ms | 1.45 ms |
| direct | tools/call | 16 | 73175 | 0 | 4878 | 2.69 ms | 7.57 ms | 10.51 ms |
| direct | tools/call | 64 | 87682 | 0 | 5845 | 9.43 ms | 25.06 ms | 34.78 ms |
| direct | tools/call | 256 | 99925 | 0 | 6662 | 34.86 ms | 88.27 ms | 129.92 ms |
| agentgateway | tools/call | 1 | 13729 | 0 | 915 | 0.99 ms | 1.64 ms | 2.31 ms |
| agentgateway | tools/call | 16 | 49532 | 0 | 3302 | 4.12 ms | 10.36 ms | 14.61 ms |
| agentgateway | tools/call | 64 | 61934 | 0 | 4129 | 14.17 ms | 32.88 ms | 44.90 ms |
| agentgateway | tools/call | 256 | 61400 | 0 | 4093 | 55.05 ms | 140.80 ms | 192.59 ms |
| koinon-gateway | tools/call | 1 | 11674 | 0 | 778 | 1.05 ms | 2.62 ms | 5.69 ms |
| koinon-gateway | tools/call | 16 | 29590 | 0 | 1973 | 6.11 ms | 20.42 ms | 27.57 ms |
| koinon-gateway | tools/call | 64 | 27400 | 0 | 1827 | 29.72 ms | 76.35 ms | 89.47 ms |
| koinon-gateway | tools/call | 256 | 17165 | 3556 (17.2 %) | 1144 | 140.62 ms | 416.00 ms | 542.84 ms |

Latency is for successful calls. Throughput is successful calls per second.

Long streams (64 calls, 10 s, 20 progress notifications each): direct 3840 of 3840 notifications
arrive; agentgateway 3840 of 3840; `koinon-gateway` 0 of 3840. `koinon-gateway` does not forward MCP
progress notifications yet. The calls themselves finish with no error.

Disturbance runs (32 workers, calls of 1 s):

- `koinon-gateway` drain: the first failed call starts at 6.0 s, which is the SIGTERM (4 s) plus `--shutdown-delay` (2 s). No call that started earlier failed. The drain is correct.
- agentgateway restart: callers wait for the new process. Failed calls started at 4.0 s to 4.1 s (the stop), and no call succeeded for 2.1 s (the outage, measured by `stall`, in a solo run of this scenario).

How to read this:

- At 256 sessions `koinon-gateway` drops calls ("the MCP server did not answer"). agentgateway and the
  direct run have none. The limit is in `koinon-gateway`, on this 4-core VM.
- At 1 to 64 sessions neither gateway has errors. agentgateway is faster than `koinon-gateway` at every
  level. At 256 sessions agentgateway has 3.6 times the throughput of `koinon-gateway`, which also drops
  calls.
- A stream run is three rounds of 64 calls of 10 s. calls/s divides by the real length of the run.

The 2026-12 run (same machine, same load as the model path above) measured the MCP path of
`koinon-gateway` again. It is for comparison with later runs; the frozen table above stays as it is.

| driver | scenario | conc. | calls | errors | calls/s | p50 | p95 | p99 |
|---|---|--:|--:|--:|--:|--:|--:|--:|
| direct | tools/call | 1 | 29129 | 0 | 1942 | 0.51 ms | 0.67 ms | 0.89 ms |
| direct | tools/call | 16 | 177543 | 0 | 11835 | 1.04 ms | 3.44 ms | 5.42 ms |
| direct | tools/call | 64 | 196654 | 0 | 13108 | 3.76 ms | 12.04 ms | 17.30 ms |
| direct | tools/call | 256 | 206565 | 0 | 13761 | 12.92 ms | 42.72 ms | 60.27 ms |
| koinon-gateway | tools/call | 1 | 10815 | 0 | 721 | 1.28 ms | 1.97 ms | 4.45 ms |
| koinon-gateway | tools/call | 16 | 35398 | 0 | 2356 | 5.66 ms | 15.59 ms | 23.46 ms |
| koinon-gateway | tools/call | 64 | 57538 | 0 | 3833 | 13.81 ms | 36.13 ms | 55.20 ms |
| koinon-gateway | tools/call | 256 | 37678 | 4326 (10.3 %) | 2508 | 67.19 ms | 227.21 ms | 408.33 ms |

The streams still get 0 of 3840 progress notifications through `koinon-gateway`, and the drain is still
correct (the first failed call starts at 6.0 s).

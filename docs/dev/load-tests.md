<!-- SPDX-License-Identifier: Apache-2.0 -->

# Gateway load tests

- Status: Accepted (issue 280, part of #1334; ADR 0097 step 2)
- Area: engineering-process
- Tags: testing, mcp, models, budgets

The load suite measures `koinon-gateway` under concurrent calls, on its two paths: the MCP path
(`internal/mcpgateway`) and the model path (`internal/modelgateway`). Each path has a direct run with no
gateway, with the same calls to the same fake server, so the gateway's overhead is the difference.
It runs in the cloud only. It is not a CI job, and `make test` does not run it.

The rows of the MCP baseline below marked "previous driver" are the previous third-party gateway driver,
removed in v0.1 (ADR 0132). They are the frozen 2026-11 baseline: they are the comparison of the two drivers
that issue 280 asked for, and they are not measured again. The model path has one driver, `koinon-gateway`.

## Use this page when

You change the gateway (`internal/mcpgateway`, `internal/modelgateway`, `internal/cmd/koinongateway`) and
want to know what it costs in latency and throughput. Or you record a new baseline.

## What the suite does

MCP path (fake MCP server `cmd/koinon-fakemcp`):

| Scenario | What it measures |
|---|---|
| `direct` (no gateway) | The fake MCP server alone. A gateway's overhead is its numbers minus these. |
| `tools/call` | N sessions each call one tool in a loop (closed loop). N is 1, 16, 64 and 256. |
| `stream 20x500ms` | 64 calls at once, each held open for 10 s with 20 progress notifications. Through `koinon-gateway` the spec asserts no failed call and every notification forwarded (#1744). |
| `drain after SIGTERM` | Calls of 1 s run while the process gets SIGTERM. The gateway must serve for `--shutdown-delay`, then refuse. No call that started before the delay ends may fail, so `firstError` must come after the delay. |
| `restart under load` (previous driver, frozen) | Calls of 1 s ran while the container was stopped (SIGTERM) and started again. `stall` (the longest time with no successful call) is the outage. |

Model path (fake model server `cmd/koinon-fakemodel`, OpenAI chat completions):

| Scenario | What it measures |
|---|---|
| `direct` (no gateway) | The fake model server alone, with the same calls. |
| `chat/completions` | N callers each make a non-streaming call in a loop (closed loop). N is 1, 16, 64 and 256. Each call has the usage of 1000 input and 100 output tokens. |
| `stream 24x500ms` | 64 streams at once, each of 24 SSE events 500 ms apart (about 11.5 s). The notes give the events received against the events expected, and the time to the first event (p50, p99). The spec asserts no failed stream and every event forwarded. |
| `drain after SIGTERM (stream 12x250ms)` | 32 callers hold streams of about 2.75 s while the process gets SIGTERM at 4 s, with `--shutdown-delay` 2 s. The model path has its own drain rule (`internal/cmd/koinongateway/main.go`): after the delay it answers new calls with 503 `draining`, lets the streams in flight finish (up to `--drain-timeout`), and exports their usage records after the listener closes. The spec asserts that no call that started before the drain fails, and that koinon-api gets one usage record per served call. |
| `budget agent-N` | N callers at once use one key. The key's limit is 3.5 calls ($0.01575 at $0.0045 a call). The calls take 100 ms, so many are in flight. The notes give the calls served, the calls past the limit, and the spend over the limit. The spec asserts the bound below. |
| `budget org-64` | 64 callers at once use 4 keys of one org (16 each). Every key has the same limit of 3.5 calls, as `ledger.AgentLimit` pushes an org's remainder to each key of the org. |
| `restarts` | One key with the 3.5-call limit spends it on replica A (4 calls, then refused), and A stops (SIGTERM and drain). Replica B starts on the same config. The gateway's counters are in memory, so B starts them at zero and serves the key again: the restart window of `internal/modelgateway/budget.go` (lines 29-33). While B runs, the test, as the ledger, pushes the limit net of the 4 recorded calls (0) under a new generation. Once B has applied it, B refuses the key: the spend carries over through the ledger. The spec measures no throughput. |
| `usage export to the ledger (200 calls/s, 2 replicas)` | Two model-path replicas serve 200 calls per second for one minute. Their usage records go to the real OTLP receiver and the ledger on Postgres (a container). The agent has 50,000 earlier entries in its daily window, as a busy org has. The spec asserts that no replica drops a record from its queue, and that after both replicas stop the ledger has one entry per served call (#1877). |

The budget bound. The gateway charges a call when it ends and refuses a key once its counter has
reached its share of the limit (`internal/modelgateway/budget.go`). The share is the limit divided by the number
of model path copies (`--model-copies`; ADR 0097, amendment of 2026-12-11). The load suite runs one copy at a
time, so its share is the whole limit. So "a limit can be overshot by up to one in-flight response per
concurrent call", for all copies together (`gateway.Limit`, ADR 0097 decision 5). In calls: a key serves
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

- **Two replicas at the same time.** The `restarts` spec starts the new replica after the old one stops.
  Two replicas behind a Service need a cluster.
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

The script writes `environment.txt` (the machine, and the load average before, every 30 s during, and after the run),
`results.jsonl`, `report.md` and `run.log` to `load-results/<time>/` (not committed). Every number depends
on the machine: say which one you used, and give the load average with the numbers. The suite alone keeps the 1-minute load at about 2 to 5 on 4 cores; a higher load means other work ran too. When a spec fails, the script exits 1, and `environment.txt` and `report.md` say `FAILED`: such numbers are not a baseline.

How it is built:

- `koinon-fakemcp -load-tools` (one process, built by the test) is the MCP server. It has the extra tool
  `stream_progress`. The gateway injects its credential (`X-Api-Key`) on every call. The gateway reads no
  plaintext credential (ADR 0097 decision 12), so the test seals the credential to a gateway key that it makes
  (`sealCredential` in `load_test.go`). The replicas run no key loader (it needs a database), so the test gives
  them that key (`loadCredentialKeys`, in a build with the tag `load` only). Each call opens the sealed
  credential, as in a deployment. The `tools/call` and stream specs fail when a call fails (#1828).
- The MCP replicas run no key loader and no leak guard (both need a database). So the MCP numbers do not
  include the cost of the guard and of its audit rows.
- The `tools/call` spec accepts no error at any level. Before #1858, `koinon-gateway` dropped calls at 256
  sessions (4.8 % in a run of 2026-12-10; 17.2 % and 12.8 % in the baselines below). See
  [tools/call at 256 sessions (2026-12-14)](#toolscall-at-256-sessions-2026-12-14).
- `koinon-fakemodel -scripts <dir>` (one process, built by the test) is the model server, with the load
  scripts of `internal/gateway/loadtest/fakemodel.go`. A stream's events are spaced by the script fault
  `eventInterval`.
- `koinon-gateway` runs in the test process (`run`, as `main` calls it) and follows a State stream from
  that process. The State server of the test also receives the usage export and counts the records by
  key. All calls go over the loopback.
- The MCP replicas run with the caps on tool calls in flight (#1359) off, as in the 2026-11 baseline:
  the suite measures the gateway, not the cap. A real deployment cannot do this: the command refuses a
  cap below 1 (`--max-calls`, `--max-calls-per-org`), and the default caps (32 in all, 8 per org) refuse
  the calls of one org over 8 at the same time. So the MCP rows show the gateway without its cap, not a
  deployment. The model replicas run the model path only, with its caps (#1836: `--model-max-calls`,
  `--model-max-mib`) set too high to reach. A deployment has 20 calls and 96 MiB for each copy by default, so
  the levels above 20 callers show the gateway without its cap.

Files: `internal/gateway/loadtest` (harness, the fake servers, the direct runs),
`internal/cmd/koinongateway/load_test.go` (MCP path) and `internal/cmd/koinongateway/model_load_test.go`
(model path). The driver tests have the build tag `load` and the Ginkgo label `load`. The unit tests of
the harness (`loadtest_test.go`) have neither and run in `make test`: they are fast and need no Docker.

## Cloud VM notes

- The load generator, the fake servers and the gateway share the VM's cores. Throughput is the sum, not
  the gateway alone. Read the `direct` rows to see the share of the generator.
- The fake model server keeps a list of every request it gets (for `/_fake/requests`). In a long run
  the list grows by some hundred MB; it is part of the direct numbers.
- Previous driver (frozen rows only): the cloud VM kernel has no IPv6, so the suite set `IPV6_ENABLED=false`.

## Baseline: model path (2026-12)

Run of 2026-12-08: commit `68c6bf97`, 15 s per level, 2 s warm-up. Machine: cloud VM, Linux 6.18,
4 vCPU (Intel Xeon 2.10 GHz), 15.7 GiB, Go 1.27.4, Docker 29.9.3. Load average (1 min) at the start 0.45;
during the run 1.8 to 5.2 (every 30 s in `environment.txt`; the suite itself loads the 4 cores); at the
end 1.64. An earlier run of the same day, with other work on the machine, had a third of these
throughputs at 16 callers: compare runs only at a low load.

| driver | scenario | conc. | calls | errors | calls/s | p50 | p95 | p99 |
|---|---|--:|--:|--:|--:|--:|--:|--:|
| direct | chat/completions | 1 | 50151 | 0 | 3343 | 0.29 ms | 0.42 ms | 0.54 ms |
| direct | chat/completions | 16 | 429024 | 0 | 28601 | 0.37 ms | 1.43 ms | 3.76 ms |
| direct | chat/completions | 64 | 477694 | 0 | 31845 | 1.43 ms | 5.99 ms | 9.76 ms |
| direct | chat/completions | 256 | 485697 | 0 | 32374 | 6.02 ms | 21.00 ms | 32.25 ms |
| koinon-gateway | chat/completions | 1 | 24730 | 0 | 1649 | 0.58 ms | 0.79 ms | 1.29 ms |
| koinon-gateway | chat/completions | 16 | 121008 | 0 | 8066 | 1.56 ms | 4.88 ms | 7.78 ms |
| koinon-gateway | chat/completions | 64 | 141734 | 0 | 9447 | 5.67 ms | 14.45 ms | 19.01 ms |
| koinon-gateway | chat/completions | 256 | 121019 | 0 | 8058 | 30.57 ms | 57.28 ms | 74.91 ms |

Long streams (64 streams of 24 events, 500 ms apart): direct 4608 of 4608 events, first event p50
1.69 ms, p99 5.85 ms; `koinon-gateway` 4608 of 4608 events, first event p50 4.26 ms, p99 10.36 ms. No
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
| agent-64 | 64 | 66 | 62 | 67 | $0.2970 | $0.2813 |
| agent-256 | 256 | 258 | 254 | 259 | $1.1610 | $1.1453 |
| org-64 (4 keys) | 64 | 64 | 60 | 76 | $0.2880 | $0.2723 |

"Past the limit" is the calls after the ceil(3.5) = 4 calls that reach the limit. Every run is within
the bound of `gateway.Limit` and ADR 0097. Every failed call was a budget refusal, and koinon-api got
one usage record per served call.

How to read this:

- The model path has no errors at any level. Its overhead over the direct call is 0.3 ms at p50 with
  one caller and 1.2 ms with 16. At 16 to 256 callers the gateway and the generator share the 4 cores, so
  the throughput of the gateway is about a quarter to a third of the direct run. Unlike the MCP path, it
  drops no call at 256 callers.
- The time to the first event of a stream grows by about 2.6 ms at p50 and 4.5 ms at p99 with 64
  streams. Every event is forwarded.
- The overshoot is close to the bound, not close to zero: when N calls start at the same time, all N
  pass the check before the first one is charged. With one caller the spend stops after the call that
  reaches the limit (less than one call over it). For an org, each key gets the org's remainder, so 4
  keys spend it about 4 times. The call reservation of ADR 0097 step 3 removes this overshoot.

## Baseline: MCP path (2026-11, frozen)

First run: commit `64e9f063`, 15 s per level, 2 s warm-up. Machine: cloud VM, Linux 6.18, 4 vCPU (Intel Xeon
2.10 GHz), 15.7 GiB, Go 1.27.4, Docker 29.10.0. The load generator, the fake server and `koinon-gateway`
share these 4 cores. The previous driver (defined at the top of this page) ran as its pinned image
(`sha256:60216aaf...`). The client keeps a pool of
idle connections for all sessions. (With the default pool of 2 idle connections per host, the client
opens a new connection for nearly every call, and the previous driver shows transport errors from port
exhaustion.) Its rows are not measured again.

| driver | scenario | conc. | calls | errors | calls/s | p50 | p95 | p99 |
|---|---|--:|--:|--:|--:|--:|--:|--:|
| direct | tools/call | 1 | 29654 | 0 | 1977 | 0.44 ms | 0.87 ms | 1.45 ms |
| direct | tools/call | 16 | 73175 | 0 | 4878 | 2.69 ms | 7.57 ms | 10.51 ms |
| direct | tools/call | 64 | 87682 | 0 | 5845 | 9.43 ms | 25.06 ms | 34.78 ms |
| direct | tools/call | 256 | 99925 | 0 | 6662 | 34.86 ms | 88.27 ms | 129.92 ms |
| previous driver | tools/call | 1 | 13729 | 0 | 915 | 0.99 ms | 1.64 ms | 2.31 ms |
| previous driver | tools/call | 16 | 49532 | 0 | 3302 | 4.12 ms | 10.36 ms | 14.61 ms |
| previous driver | tools/call | 64 | 61934 | 0 | 4129 | 14.17 ms | 32.88 ms | 44.90 ms |
| previous driver | tools/call | 256 | 61400 | 0 | 4093 | 55.05 ms | 140.80 ms | 192.59 ms |
| koinon-gateway | tools/call | 1 | 11674 | 0 | 778 | 1.05 ms | 2.62 ms | 5.69 ms |
| koinon-gateway | tools/call | 16 | 29590 | 0 | 1973 | 6.11 ms | 20.42 ms | 27.57 ms |
| koinon-gateway | tools/call | 64 | 27400 | 0 | 1827 | 29.72 ms | 76.35 ms | 89.47 ms |
| koinon-gateway | tools/call | 256 | 17165 | 3556 (17.2 %) | 1144 | 140.62 ms | 416.00 ms | 542.84 ms |

Latency is for successful calls. Throughput is successful calls per second.

Long streams (64 calls, 10 s, 20 progress notifications each): direct 3840 of 3840 notifications
arrive; previous driver 3840 of 3840; `koinon-gateway` 0 of 3840. `koinon-gateway` does not forward MCP
progress notifications yet. The calls themselves finish with no error. (Changed by #1744: see
[Progress through koinon-gateway](#progress-through-koinon-gateway-2026-12-10).)

Disturbance runs (32 workers, calls of 1 s):

- `koinon-gateway` drain: the first failed call starts at 6.0 s, which is the SIGTERM (4 s) plus `--shutdown-delay` (2 s). No call that started earlier failed. The drain is correct.
- Previous driver restart: callers wait for the new process. Failed calls started at 4.0 s to 4.1 s (the stop), and no call succeeded for 2.1 s (the outage, measured by `stall`, in a solo run of this scenario).

How to read this:

- At 256 sessions `koinon-gateway` drops calls ("the MCP server did not answer"). The previous driver and the
  direct run have none. The limit is in `koinon-gateway`, on this 4-core VM.
- At 1 to 64 sessions neither gateway has errors. The previous driver is faster than `koinon-gateway` at every
  level. At 256 sessions the previous driver has 3.6 times the throughput of `koinon-gateway`, which also drops
  calls.
- A stream run is three rounds of 64 calls of 10 s. calls/s divides by the real length of the run.

The 2026-12 run (same machine, same load as the model path above) measured the MCP path of
`koinon-gateway` again. It is for comparison with later runs; the frozen table above stays as it is.

| driver | scenario | conc. | calls | errors | calls/s | p50 | p95 | p99 |
|---|---|--:|--:|--:|--:|--:|--:|--:|
| direct | tools/call | 1 | 29012 | 0 | 1934 | 0.51 ms | 0.66 ms | 0.87 ms |
| direct | tools/call | 16 | 177109 | 0 | 11805 | 1.06 ms | 3.37 ms | 5.28 ms |
| direct | tools/call | 64 | 206733 | 0 | 13781 | 3.60 ms | 10.71 ms | 15.13 ms |
| direct | tools/call | 256 | 187810 | 0 | 12515 | 14.55 ms | 49.61 ms | 72.75 ms |
| koinon-gateway | tools/call | 1 | 12192 | 0 | 813 | 1.21 ms | 1.49 ms | 2.03 ms |
| koinon-gateway | tools/call | 16 | 59376 | 0 | 3958 | 3.44 ms | 8.68 ms | 12.47 ms |
| koinon-gateway | tools/call | 64 | 67243 | 0 | 4480 | 12.10 ms | 31.21 ms | 45.07 ms |
| koinon-gateway | tools/call | 256 | 44814 | 6566 (12.8 %) | 2982 | 57.80 ms | 173.82 ms | 302.08 ms |

The streams still get 0 of 3840 progress notifications through `koinon-gateway`, and the drain is still
correct (the first failed call starts at 6.0 s).

## Progress through koinon-gateway (2026-12-10)

Since #1744 (ADR 0097, amendment of 2026-12-10), a `tools/call` with a progress token gets an event stream with
the progress of its upstream call. A reduced run measured the MCP specs of `koinon-gateway` only: 15 s per level,
no direct run, no new baseline. Machine: cloud VM, Linux 6.18, 4 vCPU (Intel Xeon 2.30 GHz), 15.7 GiB, Go 1.27.4,
Docker 29.9.3. Load average (1 min) 6.5 at the start (other work ran on the machine) and 3.7 at the end.

| driver | scenario | conc. | calls | errors | calls/s | p50 | p95 | p99 |
|---|---|--:|--:|--:|--:|--:|--:|--:|
| koinon-gateway | stream 20x500ms | 64 | 192 | 0 | 6 | 10027.19 ms | 10044.89 ms | 10046.66 ms |

The streams get 3840 of 3840 progress notifications through `koinon-gateway` (before: 0 of 3840). No call failed.
The stream length (10 s) is the same as direct. The drain spec, whose calls now also stream, still passed: the
first failed call started at 6.0 s.

The run is reduced for one more reason: on main, the MCP specs of this suite fail every call. The suite gives the
fake target a plain credential file, and since ADR 0097 decision 12.5 step 3 the gateway opens only credentials
sealed to its key. The `tools/call` spec does not check errors, so it passes with all calls failed. For this run
the target had no credential (the fake server ran with an empty `-value`), as a local change that is not
committed. The stream spec now checks errors, so it fails until the suite seals the credential to the replica's
key.

This is a gap of the load suite: a full run of its MCP specs needs the fake MCP credential sealed first. That fix
is part 3 of [#1828](https://github.com/stateracloud/koinon/issues/1828). Until then, the numbers above are from
the reduced run only.

## tools/call at 256 sessions (2026-12-14)

All sessions of the load test call one target as one agent, so they share one upstream MCP session. Before
#1858, a connection inspected at most 64 inbound replies at the same time. At 256 sessions more replies came at
the same time, so the gateway ended the upstream session, and all calls on it failed ("the MCP server did not
answer"). Now a reply to a `tools/call` of the gateway is always inspected. The call caps (#1359) bound the number
of these replies. Every other reply and a request from the target keep the bound of 64.

A reduced run measured the `tools/call` spec of `koinon-gateway` only: 15 s per level, no direct run, no new
baseline. Machine: cloud VM, Linux 6.18, 4 vCPU (Intel Xeon 2.30 GHz), 15.7 GiB, Go 1.27.5, Docker 29.9.3.

| driver | scenario | conc. | calls | errors | calls/s | p50 | p95 | p99 |
|---|---|--:|--:|--:|--:|--:|--:|--:|
| koinon-gateway | tools/call | 1 | 9998 | 0 | 666 | 1.42 ms | 2.00 ms | 2.56 ms |
| koinon-gateway | tools/call | 16 | 40061 | 0 | 2670 | 5.18 ms | 12.51 ms | 17.73 ms |
| koinon-gateway | tools/call | 64 | 44613 | 0 | 2971 | 18.06 ms | 47.07 ms | 66.99 ms |
| koinon-gateway | tools/call | 256 | 40178 | 0 | 2670 | 76.51 ms | 222.73 ms | 293.95 ms |

On the same machine before the fix, two runs at 256 sessions failed 5.3 % and 5.5 % of about 31000 calls.

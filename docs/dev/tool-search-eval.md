<!-- SPDX-License-Identifier: Apache-2.0 -->

# Recall eval of search_tools

- Status: Accepted (#1921; ADR 0132, amendment of 2026-12-14 for #1918)
- Area: engineering-process
- Tags: testing, mcp

The eval measures how well `search_tools` finds the right tool on a progressive tool surface. It indexes the tool
lists of real MCP servers and runs a fixed set of queries. For each query it checks the rank of the tool that the
query wants.

## Run it

```bash
make eval-tool-search
```

The target prints recall@1, recall@5 and the mean reciprocal rank (in the first 20), recall@5 for each target, and
each query whose tool was not in the first 5. It runs in about 2 s and needs no network.

The same spec runs in the normal suite of `internal/mcpgateway`. There it fails when recall@5 goes below the
floor (`recallFloor` in `internal/mcpgateway/toolsearch_eval_test.go`, now 0.85). Measured: 91 of 104 queries find
their tool in the first 5. The floor fails below 89 of 104, so a refresh of the corpus has a margin of 2 queries.
The floor is a guard against a change that makes the ranker worse. It is not a target.

## What it indexes

445 tools, with the target prefix that `tools/list` gives (`<target>_<tool>`):

| Target | Tools | Source |
| --- | --- | --- |
| `acme-github` | 158 | GitHub MCP server (MIT) |
| `acme-kubernetes` | 89 | Kubernetes MCP server (Apache-2.0) |
| `acme-grafana` | 117 | Grafana MCP server (Apache-2.0); names and descriptions only |
| `acme-playwright` | 72 | Playwright MCP server (Apache-2.0) |
| `github`, `koinon`, `environment`, `acme-agents` | 9 | Koinon's own tool servers, read from their code |

The snapshots are in `internal/mcpgateway/testdata/toolsearch-eval/servers`. Their README gives the repository,
the commit, the capture date and the rule of each capture. The licence texts are in `licenses/` next to them.
Only names, descriptions and input schemas are kept.

The queries are in `queries.json` in the same directory: 104 queries, each with the one tool that it wants. They
are written for this eval, as an agent states a task ("show the logs of a pod", "who is on call right now"). No
query is copied from another eval. A query names what the agent wants to do, not the tool name.

Each query has a kind. A query is `lexical` when each word of it that the index keeps (stop words out, plurals
folded) is also a word of the wanted tool's name or description. Otherwise it is `paraphrase`. A lexical query is
the easy case for a word ranker. The spec computes the kind and fails when `queries.json` gives another, so the
tag stays true when a query or a tool changes. 25 queries are lexical and 79 are paraphrase.

## Results (2026-12-14)

| Measure | Value |
| --- | --- |
| recall@1 | 0.615 |
| recall@5 | 0.875 |
| MRR (first 20) | 0.732 |

| Kind | Queries | recall@5 |
| --- | --- | --- |
| lexical | 25 | 0.960 (24) |
| paraphrase | 79 | 0.848 (67) |

The overall recall@5 is an upper bound for an agent's queries: a quarter of the set is lexical, and the lexical set
is the easy case. The paraphrase number is the closer estimate.

Recall@5 by target: `acme-github` 0.857, `acme-grafana` 0.864, `acme-kubernetes` 0.850, `acme-playwright` 0.900,
and 1.0 for the built-in targets (7 queries).

13 queries miss the first 5. The report gives, for each miss, the query words that the tool's name and
description do not have. There are two kinds of miss.

Ranking misses (4): the tool has each word of the query, or all but one, and other tools still rank above it.

- "list the namespaces of the cluster" wants `namespaces_list` (rank 11), which has each word.
- "list the open pull requests of a repository" wants `list_pull_requests` (rank 10); only "open" is not in it.
- "list all pods in the default namespace" wants `pods_list_in_namespace` (rank 6); only "default" is not in it.
- "add labels to an issue" wants `update_issue_labels` (rank 6); only "add" is not in it.

Two parts of the ranker cause these. A word of the tool name weighs no more than a word of the description or of
an argument. And the index also takes the names and descriptions of the arguments, so a tool with a large input
schema is a long document: the length normalisation of BM25 lowers its score. A tool that repeats a query word in
its arguments (`kiali_list_traces` for "namespace") then ranks above the tool whose name is the query.

Vocabulary gaps (9): the query uses other words than the tool for two or more of its words.

- "open a web page in the browser" wants `browser_navigate` ("navigate to a URL"); not in the first 20.
- "run javascript in the page" wants `browser_evaluate` ("evaluate a JavaScript expression"); not in the first 20.
- "who is on call right now" wants `get_current_oncall_users`: "on call" is not "oncall", and nothing says "current".
- "ask someone to review my pull request" wants `request_pull_request_reviewers`.
- The others: "read the contents of README.md", "search for repositories about kubernetes operators", "which api
  resource kinds does the cluster serve", "add an annotation to mark a deployment on the graphs" and "find a
  distributed trace in tempo".

## Decision

The ranker stays BM25 alone, the lexical ranker, unless later numbers say otherwise (ADR 0132, the #1918
amendment, note of #1921). Recall@5 is 0.875 over 104 queries (0.848 for the 79 paraphrase queries), above the
floor of 0.85.

- An embedding ranker needs an embedding model in or beside koinon-gateway: a new dependency, memory and CPU on
  each copy, or a call to a provider for each search. The eval shows a gap of about one query in eight at
  recall@5. That does not justify the cost now.
- A miss is not a dead end. The agent sees the results and can search again in other words, or ask for more than 5.
- The harness spec `test/harnesses/progressive_test.go` runs OpenCode with a progressive agent and the fake
  model: the agent finds a tool with `search_tools` and calls it with `call_tool`, and the audit has a row for each
  step.
- Open measurement: how often a real model needs a second search. It needs a run with a real model, and a grant for
  its cost. If that rate is high, it is a reason to look at a hybrid ranker again.
- The ranking misses can be fixed inside BM25, with more weight for the words of the tool name or less length
  normalisation for argument text. Such a change is measured with this eval before and after; it is not part of
  #1921.

## Change the eval

- Add a query: add an object with `query`, `want` (the full tool name) and `kind` (`lexical` or `paraphrase`) to
  `queries.json`. The spec refuses a `want` that no server lists, and a `kind` that is not the computed one.
- Add a server: add `servers/<target>.json` with `source`, `license` and `tools`, its licence text in
  `licenses/`, and a line in the README there. Take only MIT or Apache-2.0 sources. A target name has no `_`.
- Change the ranker: run `make eval-tool-search` before and after, and put both numbers in the pull request.

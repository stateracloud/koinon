# Recall eval corpus of search_tools

Corpus of the recall eval (`toolsearch_eval_test.go`, #1921). How to run it and what the results are:
`docs/dev/tool-search-eval.md`.

## Files

- `servers/<target>.json`: the tool list of one MCP server. `source` names where it came from, `license` its
  licence, `tools` the tools (`name`, `description`, `inputSchema`). The eval gives each tool the target prefix
  `<target>_`.
- `licenses/<target>.LICENSE`: the licence text of the source, copied unchanged. No source has a NOTICE file.
- `queries.json`: the queries. Each has a `query`, the tool it `want`s, with its target prefix, and its `kind`:
  `lexical` or `paraphrase` (`docs/dev/tool-search-eval.md` gives the rule). The queries were written for this
  eval; none was copied from another eval.

Only names, descriptions and input schemas are kept. No code of the sources is in this folder.

## Sources

All were captured on 2026-12-14.

| File | Repository | Commit | Licence | Tools |
| --- | --- | --- | --- | --- |
| `acme-github.json` | https://github.com/github/github-mcp-server | `0395fa5ce3c0bf2c2cfd7be17ce562f2ac2565f1` | MIT | 158 |
| `acme-kubernetes.json` | https://github.com/containers/kubernetes-mcp-server | `03b16cad4595e79c4c2bd5e6e1c121b37dd26744` | Apache-2.0 | 89 |
| `acme-playwright.json` | https://github.com/microsoft/playwright-mcp | `6d2551e5868811e31f022f841de0edd282483dd2` | Apache-2.0 | 72 |
| `acme-grafana.json` | https://github.com/grafana/mcp-grafana | `0e803f6bc2948536adbe2303e5cc1b6d6c0630ff` | Apache-2.0 | 117 |

## Capture rules

- GitHub: the tool snapshots in `pkg/github/__toolsnaps__/*.snap`. One tool per name; where a tool has variant
  snapshots, the file named after the tool is used.
- Kubernetes: the union of the tool lists in `pkg/mcp/testdata/toolsets-*tools*.json`, one tool per name.
- Playwright: the tool list in `README.md` (the repository writes it from the tool code). Each listed parameter
  becomes a property of the input schema; a parameter that is not marked optional is required.
- Grafana: the `mcpgrafana.MustTool` calls in `tools/*.go`, name and description. The input schemas are built
  from Go types at run time, so each tool has the schema `{"type":"object"}`. 29 tools were left out because
  their description is not one string literal: `agento11y_manage_*`, `alerting_*`, `error_tracking_*`, the
  Pyroscope tools, `ask_assistant` and `get_chart_options`.

The Koinon built-in tools are not in this folder. The eval reads them from the code of their servers.

## Change the corpus

To take a newer snapshot, capture again with the same rules, update the commit and the date in this README,
and copy the licence text again. Then run `make eval-tool-search` and update the results in
`docs/dev/tool-search-eval.md`. When a tool that a query wants is gone, the eval fails and names the query.

# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: the alerts of the spend ledger (issue #683).
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, has, lacks, ...).

pr=(--set metrics.prometheusRule.enabled=true --api-versions monitoring.coreos.com/v1/PrometheusRule --show-only templates/prometheusrule.yaml)

# Silent ingest: model requests pass the gateway and the ledger records none.
has "ledger silent ingest alert" 'alert: KoinonLedgerIngestSilent$' "${pr[@]}"
has "ledger silent ingest alert counts only requests that send a record" 'koinon_gateway_model_requests_total\{result=~"ok\|failed\|canceled"\}\[15m\]' "${pr[@]}"
has "ledger silent ingest alert reads the ledger counter" 'koinon_api_ledger_records_ingested_total\[15m\]' "${pr[@]}"

# A stale key reload: always rendered.
has "key reload alert" 'alert: KoinonKeyReloadStale$' "${pr[@]}"
has "key reload alert reads the age of the last good reload and skips a process with no key source" 'time\(\) - min\(koinon_kek_last_good_reload_timestamp_seconds > 0\) > 600$' "${pr[@]}"

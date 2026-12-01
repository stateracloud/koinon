# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: the alerts of the spend ledger and the gateway config (issue #683).
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, has, lacks, ...).

pr=(--set metrics.prometheusRule.enabled=true --api-versions monitoring.coreos.com/v1/PrometheusRule --show-only templates/prometheusrule.yaml)

# Silent ingest: model requests pass the gateway and the ledger records none. Only the koinon model driver has the series.
has "ledger silent ingest alert with the koinon model driver" 'alert: KoinonLedgerIngestSilent$' "${pr[@]}" --set gateway.model.driver=koinon
has "ledger silent ingest alert counts only requests that send a record" 'koinon_gateway_model_requests_total\{result=~"ok\|failed\|canceled"\}\[15m\]' "${pr[@]}" --set gateway.model.driver=koinon
has "ledger silent ingest alert reads the ledger counter" 'koinon_api_ledger_records_ingested_total\[15m\]' "${pr[@]}" --set gateway.model.driver=koinon
lacks "no ledger silent ingest alert with the agentgateway model driver" 'KoinonLedgerIngestSilent' "${pr[@]}" --set gateway.model.driver=agentgateway

# A rejected gateway config and a stale key reload: always rendered, with either model driver.
has "gateway config rejected alert" 'alert: GatewayConfigRejected$' "${pr[@]}" --set gateway.model.driver=agentgateway
has "gateway config rejected alert reads the reconciler gauge" 'max\(koinon_reconciler_gateway_config_rejected\) == 1$' "${pr[@]}" --set gateway.model.driver=agentgateway
has "key reload alert with the koinon model driver" 'alert: KoinonKeyReloadStale$' "${pr[@]}" --set gateway.model.driver=koinon
has "key reload alert reads the age of the last good reload and skips a process with no key source" 'time\(\) - min\(koinon_kek_last_good_reload_timestamp_seconds > 0\) > 600$' "${pr[@]}"

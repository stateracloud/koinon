# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: the usage export alerts (issue #1878), and promtool tests of the chart's alert rules.
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, has, fail, ...) and $out.

pr=(--set metrics.prometheusRule.enabled=true --api-versions monitoring.coreos.com/v1/PrometheusRule --show-only templates/prometheusrule.yaml)

has "usage records dropped alert" 'alert: KoinonUsageRecordsDropped$' "${pr[@]}"
has "usage export backlog alert" 'alert: KoinonUsageExportBacklog$' "${pr[@]}"
has "ledger ingest lag alert" 'alert: KoinonLedgerIngestLagging$' "${pr[@]}"

# promtool test rules: each test file in hack/chart-check.d/alert-rules/ reads rules.yaml, the groups of the
# rendered PrometheusRule (its spec, one level less indented). promtool compares annotations exactly, so the
# annotations are left out and a test names only labels. promtool is the pinned release binary
# (PROMETHEUS_VERSION in hack/versions.env), fetched once into the user cache; PROMTOOL=<path> picks another.
alert_rules_promtool() {
	if [[ -n ${PROMTOOL:-} ]]; then
		echo "$PROMTOOL"
		return
	fi
	local os arch sum
	case $(uname -s)/$(uname -m) in
	Linux/x86_64) os=linux arch=amd64 sum=$PROMETHEUS_SHA256_AMD64 ;;
	Linux/aarch64 | Linux/arm64) os=linux arch=arm64 sum=$PROMETHEUS_SHA256_ARM64 ;;
	Darwin/x86_64) os=darwin arch=amd64 sum=$PROMETHEUS_DARWIN_SHA256_AMD64 ;;
	Darwin/arm64) os=darwin arch=arm64 sum=$PROMETHEUS_DARWIN_SHA256_ARM64 ;;
	*) return 0 ;;
	esac
	local name="prometheus-${PROMETHEUS_VERSION}.${os}-${arch}"
	local tgz="${XDG_CACHE_HOME:-$HOME/.cache}/koinon/$name.tar.gz"
	hack/fetch-pinned.sh "https://github.com/prometheus/prometheus/releases/download/v${PROMETHEUS_VERSION}/$name.tar.gz" "$sum" "$tgz" >&2 || return 1
	tar -xzf "$tgz" -C "$out" "$name/promtool" || return 1
	echo "$out/$name/promtool"
}

if ! promtool=$(alert_rules_promtool); then
	fail "promtool: cannot fetch or unpack prometheus $PROMETHEUS_VERSION"
elif [[ -z $promtool ]]; then
	fail "promtool: no pinned promtool for $(uname -s)/$(uname -m); set PROMTOOL=<path> to promtool $PROMETHEUS_VERSION"
else
	rules_dir="$out/alert-rules"
	mkdir -p "$rules_dir"
	cp hack/chart-check.d/alert-rules/*.yaml "$rules_dir/"
	render "${pr[@]}" | awk '
		started && /^[^ ]/ { started = 0 }
		started {
			line = substr($0, 3)
			if (skip) {
				match(line, /^ */)
				if (RLENGTH > skip_indent) next
				skip = 0
			}
			if (line ~ /^ *annotations:/) {
				match(line, /^ */)
				skip = 1
				skip_indent = RLENGTH
				next
			}
			print line
		}
		/^spec:$/ { started = 1 }
	' >"$rules_dir/rules.yaml"
	hit -E '^groups:$' "$rules_dir/rules.yaml" || fail "promtool: the rendered PrometheusRule has no groups"
	(cd "$rules_dir" && "$promtool" test rules ./*.test.yaml) || fail "promtool test rules (hack/chart-check.d/alert-rules/)"
fi

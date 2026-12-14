# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: the probes of both koinon-gateway Deployments (#1885, ADR 0132 decision 6).
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, fail, ...).
#
# The State freshness lease relies on the readiness probe: a copy whose lease ran out leaves the Service
# within staterev.ReadinessProbeWindow (periodSeconds x failureThreshold + timeoutSeconds). The probe must
# match staterev, which `go run ./hack/cmd/probevalues` prints. The liveness probe is pinned here: it is less
# strict than readiness, so a pod that is only busy is not restarted.

# probe prints "periodSeconds timeoutSeconds failureThreshold successThreshold" of the probe kind
# (readinessProbe or livenessProbe) in the rendered template, with "-" for a field it does not set.
probe() {
	local template=$1 kind=$2 out
	out=$(render --show-only "templates/$template.yaml")
	awk -v kind="$kind:" '
		$1 == kind { on = 1; indent = index($0, kind); next }
		on && index($0, $1) <= indent { on = 0 }
		on && $1 == "periodSeconds:" { p = $2 }
		on && $1 == "timeoutSeconds:" { t = $2 }
		on && $1 == "failureThreshold:" { f = $2 }
		on && $1 == "successThreshold:" { s = $2 }
		END { printf "%s %s %s %s\n", p ? p : "-", t ? t : "-", f ? f : "-", s ? s : "-" }
	' <<<"$out"
}

if ! lease=$(go run ./hack/cmd/probevalues); then
	fail "probevalues must print the readiness probe of staterev"
else
	for template in gateway-koinon-model gateway-koinon-mcp; do
		got=$(probe "$template" readinessProbe)
		[[ $got == "$lease -" ]] ||
			fail "$template: the readinessProbe (periodSeconds timeoutSeconds failureThreshold successThreshold) is '$got'; staterev needs '$lease -' (ADR 0132 decision 6)"
		got=$(probe "$template" livenessProbe)
		[[ $got == "10 5 6 1" ]] ||
			fail "$template: the livenessProbe (periodSeconds timeoutSeconds failureThreshold successThreshold) is '$got'; want '10 5 6 1', less strict than readiness"
	done
fi

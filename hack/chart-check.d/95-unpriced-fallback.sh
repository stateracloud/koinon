# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: the fallback price for unpriced models (ADR 0056, amendment of 2026-12-10; #1876).
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, has, lacks, ...).

# Unset, the chart passes no flag, and koinon-api keeps its default (the highest rates of the default list).
lacks "no fallback price flag by default" 'unpriced-fallback-price'

# Set, koinon-api gets the price as one flag value, in the key order its parser documents.
fb=(--set-string prices.unpricedFallback.input=3 --set-string prices.unpricedFallback.output=15 --set prices.unpricedFallback.maxOutput=64000)
has "the fallback price is passed" '"--unpriced-fallback-price", "input=3,output=15,max_output=64000"' "${fb[@]}"
has "the optional rates are passed" \
	'"--unpriced-fallback-price", "input=3,output=15,cache_read=0.3,cache_write=3.75,reasoning=15,max_output=64000"' "${fb[@]}" \
	--set-string prices.unpricedFallback.cacheRead=0.3 --set-string prices.unpricedFallback.cacheWrite=3.75 \
	--set-string prices.unpricedFallback.reasoning=15
has "a rate given as a number is passed as written" '"--unpriced-fallback-price", "input=2.5,output=10,max_output=8192"' \
	--set prices.unpricedFallback.input=2.5 --set prices.unpricedFallback.output=10 --set prices.unpricedFallback.maxOutput=8192

# The schema refuses what koinon-api refuses at start: a rate of zero, a missing input, output or
# max_output, a max_output below one, and a key it does not know.
refused() {
	local what=$1
	shift
	if render "$@" >/dev/null 2>&1; then fail "$what must not render"; fi
}
refused "a zero input rate" --set-string prices.unpricedFallback.input=0 --set-string prices.unpricedFallback.output=15 --set prices.unpricedFallback.maxOutput=64000
refused "a zero output rate written as 0.00" --set-string prices.unpricedFallback.input=3 --set-string prices.unpricedFallback.output=0.00 --set prices.unpricedFallback.maxOutput=64000
refused "a zero cache_read rate" "${fb[@]}" --set-string prices.unpricedFallback.cacheRead=0
refused "a zero rate given as a number" --set prices.unpricedFallback.input=0 --set-string prices.unpricedFallback.output=15 --set prices.unpricedFallback.maxOutput=64000
refused "a negative rate" --set-string prices.unpricedFallback.input=-3 --set-string prices.unpricedFallback.output=15 --set prices.unpricedFallback.maxOutput=64000
refused "a rate that is not a number" --set-string prices.unpricedFallback.input=cheap --set-string prices.unpricedFallback.output=15 --set prices.unpricedFallback.maxOutput=64000
refused "a missing max_output" --set-string prices.unpricedFallback.input=3 --set-string prices.unpricedFallback.output=15
refused "a max_output of zero" --set-string prices.unpricedFallback.input=3 --set-string prices.unpricedFallback.output=15 --set prices.unpricedFallback.maxOutput=0
refused "a missing input" --set-string prices.unpricedFallback.output=15 --set prices.unpricedFallback.maxOutput=64000
refused "a missing output" --set-string prices.unpricedFallback.input=3 --set prices.unpricedFallback.maxOutput=64000
refused "an unknown key" "${fb[@]}" --set-string prices.unpricedFallback.batch=1

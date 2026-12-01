# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154,SC2046,SC2206,SC2015
# Chart assertions: execution.driver (ADR 0119, #1088). Sourced in order by hack/chart-check.sh; it
# uses that script's helpers (render, has, lacks, ...).

sub=(--set gateway.model.driver=koinon --set gateway.mcp.driver=koinon --set execution.substrate.controlAddress=api.ate-system.svc:443
	--set execution.substrate.routerAddress=atenet-router.ate-system.svc:443 --set execution.substrate.tokenAudience=ateapi
	--set execution.substrate.allowUnhardened=true --set execution.substrate.defaultTier=dev)

# Substrate is the default (#1093): the shipped values render with no flag at all, with the Substrate
# addresses of a default install and the gvisor pool tier (hardened, never vm).
# allowUnhardened is false by default and the render names it (the maintainer decides when it goes).
if render_default >/dev/null 2>"$out/def.err"; then fail "the shipped defaults must not render without allowUnhardened"; fi
hit 'allowUnhardened' "$out/def.err" || fail "the default-install error must name execution.substrate.allowUnhardened"
default_out=$(render_default --set execution.substrate.allowUnhardened=true)
hit 'runtimeClassName: "kata"' <<<"$default_out" || fail "the default runtime class is kata"
hit 'controlAddress: "api.ate-system.svc:443"' <<<"$default_out" || fail "the default control address is the ateapi certificate name"
hit 'audience: "api.ate-system.svc"' <<<"$default_out" || fail "the default token audience is the one ate-setup accepts"
hit 'defaultTier: "hardened"' <<<"$default_out" || fail "the default tier fits the default gvisor pool (not vm)"
hit -e '- name: gvisor' <<<"$default_out" || fail "the default worker pool is gvisor"
# The OpenShell driver is gone (ADR 0119, #1094): its values fail the render instead of switching in silence.
if render --set execution.driver=openshell >/dev/null 2>"$out/os.err"; then fail "execution.driver=openshell must not render"; fi
if render --set openshell.address=openshell.openshell.svc:8080 >/dev/null 2>&1; then fail "the removed openshell values must fail the schema"; fi
if render --set sandboxObserver.enabled=true >/dev/null 2>&1; then fail "the removed sandboxObserver values must fail the schema"; fi

# Substrate: the reconciler config and agentd's env carry the addresses and the token file, and both
# components project the ServiceAccount token with the ateapi audience.
has "the runtime class in the reconciler config" 'runtimeClassName: "kata"' "${sub[@]}" --show-only templates/config.yaml
has "substrate control address in the reconciler config" 'controlAddress: "api.ate-system.svc:443"' "${sub[@]}" --show-only templates/config.yaml
has "substrate token file in the reconciler config" 'tokenFile: "/var/run/koinon/substrate/token"' "${sub[@]}" --show-only templates/config.yaml
lacks "no execution driver env: Substrate is the only driver" 'KOINON_EXECUTION_DRIVER' "${sub[@]}" --show-only templates/deployments.yaml
env_is KOINON_SUBSTRATE_ROUTER_ADDRESS '"atenet-router.ate-system.svc:443"' "${sub[@]}"
env_is KOINON_SUBSTRATE_ROUTER_CERT_FILE '"/etc/koinon/substrate-router/credential-bundle.pem"' "${sub[@]}"
env_is KOINON_SUBSTRATE_ROUTER_CA_FILE '"/etc/koinon/substrate-router/router-ca.pem"' "${sub[@]}"
env_is KOINON_SUBSTRATE_TOKEN_FILE '"/var/run/koinon/substrate/token"' "${sub[@]}"
has "the ateapi token is a projected ServiceAccount token with the configured audience" 'audience: "ateapi"' "${sub[@]}" --show-only templates/deployments.yaml
lacks "no component gets an OpenShell address" 'KOINON_OPENSHELL' "${sub[@]}" --show-only templates/deployments.yaml
has "the install preflight Job runs the Substrate checks (#1089; details in 95-preflight.sh)" '--substrate-namespace' "${sub[@]}" --show-only templates/preflight.yaml
lacks "the install preflight Job has no driver flag" '--driver' "${sub[@]}" --show-only templates/preflight.yaml
# The router leg (#1446): the router serves TLS on 443 and wants a client certificate with an allowed SPIFFE ID. Only
# koinon-agentd gets the pod certificate and the router CA: the allow-list holds the agentd ServiceAccount and no other
# Koinon pod, because any allowed ID can reach any actor. The reconciler makes no router call and gets none.
deployment_doc() { # <name> <helm args...>: the rendered Deployment of one component
	local want=$1
	shift
	render --show-only templates/deployments.yaml "$@" | awk -v want="$want" '
		/^---$/ { if (buf ~ ("\n  name: " want "\n")) printf "%s", buf; buf = "" }
		{ buf = buf $0 "\n" }
		END { if (buf ~ ("\n  name: " want "\n")) printf "%s", buf }'
}
agentd_doc=$(deployment_doc koinon-agentd "${sub[@]}")
for want in 'podidentity.podcert.ate.dev/identity' 'keyType: ECDSAP256' 'credentialBundlePath: credential-bundle.pem' \
	'servicedns.podcert.ate.dev/identity' 'podcert.ate.dev/canarying: live' 'path: router-ca.pem' 'mountPath: /etc/koinon/substrate-router'; do
	grep -Fq -- "$want" <<<"$agentd_doc" || fail "koinon-agentd must project the router identity with substrate: missing $want"
done
for other in koinon-reconciler koinon-api; do
	doc=$(deployment_doc "$other" "${sub[@]}")
	[ -n "$doc" ] || fail "the $other Deployment must render"
	if grep -Eq 'podCertificate|substrate-router|ROUTER_CERT_FILE' <<<"$doc"; then fail "$other must not get the router identity: only agentd is on the router allow-list"; fi
done
has "a router server name is passed to agentd" 'KOINON_SUBSTRATE_ROUTER_SERVER_NAME' "${sub[@]}" --set execution.substrate.routerServerName=atenet-router.ate-system.svc --show-only templates/deployments.yaml
lacks "no router server name by default" 'KOINON_SUBSTRATE_ROUTER_SERVER_NAME' "${sub[@]}" --show-only templates/deployments.yaml
# The guest API signing key (#1309): the ensure-secrets Job makes it once, the reconciler config and
# agentd's env name the file, and both components mount the Secret. No sandbox template sees it.
has "the guest key file is in the reconciler config" 'guestKeyFile: "/secrets/substrate-guest-key/key"' "${sub[@]}" --show-only templates/config.yaml
env_is KOINON_SUBSTRATE_GUEST_KEY_FILE '"/secrets/substrate-guest-key/key"' "${sub[@]}"
has "the guest key Secret is mounted by name" 'name: koinon-substrate-guest-key' "${sub[@]}" --show-only templates/deployments.yaml
has "the ensure-secrets Job makes the guest key" '\\"kind\\":\\"ed25519-key\\"' "${sub[@]}" --show-only templates/ensure-secrets.yaml
lacks "an existing guest key Secret is not made" 'ed25519-key' "${sub[@]}" --set execution.substrate.guestKey.existingSecret=my-guest-key --show-only templates/ensure-secrets.yaml
has "an existing guest key Secret is mounted" 'name: my-guest-key' "${sub[@]}" --set execution.substrate.guestKey.existingSecret=my-guest-key --show-only templates/deployments.yaml
# Guest key rotation (#1362): a next key and retired keys go in the same projected volume. The driver
# signs with the current key and the template names the next one, so a rotation breaks no sandbox.
has "the next guest key file is in the reconciler config" 'guestNextKeyFile: "/secrets/substrate-guest-key/next"' "${sub[@]}" --set execution.substrate.guestKey.next.enabled=true --show-only templates/config.yaml
lacks "no next guest key by default" 'guestNextKeyFile: "/' "${sub[@]}" --show-only templates/config.yaml
env_is KOINON_SUBSTRATE_GUEST_NEXT_KEY_FILE '"/secrets/substrate-guest-key/next"' "${sub[@]}" --set execution.substrate.guestKey.next.enabled=true
has "the next guest key Secret is mounted" 'name: koinon-substrate-guest-key-next' "${sub[@]}" --set execution.substrate.guestKey.next.enabled=true --show-only templates/deployments.yaml
has "the ensure-secrets Job makes the next guest key" 'koinon-substrate-guest-key-next' "${sub[@]}" --set execution.substrate.guestKey.next.enabled=true --show-only templates/ensure-secrets.yaml
lacks "an existing next guest key Secret is not made" 'koinon-substrate-guest-key-next' "${sub[@]}" --set execution.substrate.guestKey.next.existingSecret=my-next --show-only templates/ensure-secrets.yaml
has "an existing next guest key Secret is mounted" 'name: my-next' "${sub[@]}" --set execution.substrate.guestKey.next.existingSecret=my-next --show-only templates/deployments.yaml
has "a retired guest key Secret is mounted" 'name: old-guest-key' "${sub[@]}" --set 'execution.substrate.guestKey.retired[0]=old-guest-key' --show-only templates/deployments.yaml
env_is KOINON_SUBSTRATE_GUEST_RETIRED_KEY_FILE '"/secrets/substrate-guest-key/retired-0"' "${sub[@]}" --set 'execution.substrate.guestKey.retired[0]=old-guest-key'
if render "${sub[@]}" --set execution.substrate.guestKey.existingSecret=same --set execution.substrate.guestKey.next.existingSecret=same >/dev/null 2>"$out/next.err"; then fail "the next guest key Secret must differ from the current one"; fi
has "a CA Secret is mounted and named" 'KOINON_SUBSTRATE_CA_FILE' "${sub[@]}" --set execution.substrate.caSecret=ate-ca --show-only templates/deployments.yaml

# The trust in ateapi's certificate (#1551). With caSecret empty, the reconciler, agentd and the provisioner mount the
# ClusterTrustBundle of Substrate's servicedns signer (no public root signs ateapi's certificate); a set caSecret
# replaces it. The volume, the mount, the config and the env agree on /etc/koinon/substrate-ca/ca.crt.
cavol() { awk '/^        - name: substrate-ca$/{p=1; print; next} p && /^        - name: /{p=0} p'; }
for comp in reconciler agentd; do
	d=$(render "${sub[@]}" --show-only templates/deployments.yaml | awk -v c="name: koinon-$comp\$" '/^kind: Deployment/{p=0} $0 ~ "^  "c{p=1} p')
	grep -Fq 'mountPath: /etc/koinon/substrate-ca' <<<"$d" || fail "substrate: $comp does not mount the CA"
	v=$(cavol <<<"$d")
	grep -Fq 'signerName: servicedns.podcert.ate.dev/identity' <<<"$v" || fail "substrate: $comp CA is not the servicedns ClusterTrustBundle"
	grep -Fq 'podcert.ate.dev/canarying: live' <<<"$v" || fail "substrate: $comp CA bundle must select the live bundles"
	grep -Fq 'path: ca.crt' <<<"$v" || fail "substrate: $comp CA bundle must be the file ca.crt"
	if grep -Eq 'secret:|secretName' <<<"$v"; then fail "substrate: $comp CA volume must hold no Secret by default"; fi
	vs=$(render "${sub[@]}" --set execution.substrate.caSecret=ate-ca --show-only templates/deployments.yaml | awk -v c="name: koinon-$comp\$" '/^kind: Deployment/{p=0} $0 ~ "^  "c{p=1} p' | cavol)
	grep -Fq 'secretName: ate-ca' <<<"$vs" || fail "substrate: caSecret must be the $comp CA volume"
	if grep -Fq 'clusterTrustBundle' <<<"$vs"; then fail "substrate: a set caSecret must replace the ClusterTrustBundle in $comp"; fi
done
env_is KOINON_SUBSTRATE_CA_FILE '/etc/koinon/substrate-ca/ca.crt' "${sub[@]}"
has "the reconciler config names the CA file by default" 'caFile: /etc/koinon/substrate-ca/ca.crt' "${sub[@]}" --show-only templates/config.yaml
prov=$(render "${sub[@]}" --show-only templates/substrate-provisioner.yaml)
grep -Fq -- '--substrate-ca-file=/etc/koinon/substrate-ca/ca.crt' <<<"$prov" || fail "substrate: the provisioner gets no CA file"
grep -Fq 'signerName: servicedns.podcert.ate.dev/identity' <<<"$prov" || fail "substrate: the provisioner CA is not the ClusterTrustBundle"
provs=$(render "${sub[@]}" --set execution.substrate.caSecret=ate-ca --show-only templates/substrate-provisioner.yaml)
grep -Fq 'secretName: ate-ca' <<<"$provs" || fail "substrate: caSecret must be the provisioner CA volume"
if grep -Fq 'clusterTrustBundle' <<<"$provs"; then fail "substrate: a set caSecret must replace the ClusterTrustBundle in the provisioner"; fi
# The preflight hook checks the same trust: with caSecret empty it needs a live ClusterTrustBundle of the signer and
# may list ClusterTrustBundles; with caSecret set it does neither (#1551).
has "preflight checks the ClusterTrustBundle trust by default" '--substrate-trust-bundle-ca' "${sub[@]}" --show-only templates/preflight.yaml
has "preflight may list ClusterTrustBundles by default" 'clustertrustbundles' "${sub[@]}" --show-only templates/preflight.yaml
lacks "preflight skips the trust check with a caSecret" '--substrate-trust-bundle-ca' "${sub[@]}" --set execution.substrate.caSecret=ate-ca --show-only templates/preflight.yaml
lacks "preflight needs no ClusterTrustBundle access with a caSecret" 'clustertrustbundles' "${sub[@]}" --set execution.substrate.caSecret=ate-ca --show-only templates/preflight.yaml
"$HELM" template koinon "$CHART" --namespace koinon "${sub[@]}" >/dev/null 2>&1 || fail "substrate must render with no OpenShell value"
if render --set execution.substrate.controlAddress= >/dev/null 2>"$out/sub.err"; then fail "substrate without addresses must not render"; fi
grep -q 'controlAddress' "$out/sub.err" || fail "the missing-address error must name execution.substrate.controlAddress"
if render --set execution.driver=nomad >/dev/null 2>&1; then fail "an unknown driver must not render"; fi
# Substrate is refused until the overlay image has a recorded run in a real actor (#1087).
if render "${sub[@]}" --set execution.substrate.allowUnhardened=false >/dev/null 2>"$out/sub.err"; then fail "substrate without allowUnhardened must not render"; fi
grep -q 'allowUnhardened' "$out/sub.err" || fail "the unhardened error must name execution.substrate.allowUnhardened"
env_is KOINON_SUBSTRATE_ALLOW_UNHARDENED '"true"' "${sub[@]}"

# Golden snapshots are off by default and an admin turns them on (#1492).
has "golden snapshots are off by default" 'goldenSnapshots: false' "${sub[@]}" --show-only templates/config.yaml
has "an admin turns golden snapshots on" 'goldenSnapshots: true' "${sub[@]}" --set execution.substrate.goldenSnapshots=true --show-only templates/config.yaml

# The tiers reach both components: the driver starts no guest process without one (#1088).
env_is KOINON_SUBSTRATE_DEFAULT_TIER '"dev"' "${sub[@]}"
has "the default tier is in the reconciler config" 'defaultTier: "dev"' "${sub[@]}" --show-only templates/config.yaml
# kata=vm needs a microvm pool: the chart refuses the vm tier on the default gvisor pool (ADR 0075, 44-substrate-worker.sh).
tiers=(--set execution.substrate.runtimeClassTiers.kata=vm --set execution.substrate.runtimeClassTiers.gvisor=hardened --set execution.substrate.workerPool.sandboxClass=microvm)
env_is KOINON_SUBSTRATE_RUNTIME_CLASS_TIERS '"gvisor=hardened,kata=vm"' "${sub[@]}" "${tiers[@]}"
has "the class tiers are in the reconciler config" '- "kata=vm"' "${sub[@]}" "${tiers[@]}" --show-only templates/config.yaml
# The class the reconciler puts on every sandbox (execution.runtimeClassName) always has a tier (#1245).
has "the requested class gets the default tier" '- "kata=dev"' "${sub[@]}" --show-only templates/config.yaml
env_is KOINON_SUBSTRATE_RUNTIME_CLASS_TIERS '"kata=dev"' "${sub[@]}"
env_is KOINON_SUBSTRATE_RUNTIME_CLASS_TIERS '"gvisor=hardened,kata=vm"' "${sub[@]}" "${tiers[@]}" --set execution.substrate.defaultTier=dev
env_is KOINON_SUBSTRATE_RUNTIME_CLASS_TIERS '"gvisor=hardened,kata=dev"' "${sub[@]}" --set execution.substrate.runtimeClassTiers.gvisor=hardened
if render "${sub[@]}" --set execution.substrate.defaultTier= --set execution.substrate.runtimeClassTiers.gvisor=hardened >/dev/null 2>"$out/sub.err"; then fail "class tiers without the requested class and without a default tier must not render"; fi
grep -q 'execution.runtimeClassName' "$out/sub.err" || fail "the missing-class error must name execution.runtimeClassName"
if render "${sub[@]}" --set execution.substrate.defaultTier= >/dev/null 2>"$out/sub.err"; then fail "substrate without a tier must not render"; fi
grep -q 'defaultTier' "$out/sub.err" || fail "the missing-tier error must name execution.substrate.defaultTier"
render "${sub[@]}" --set execution.substrate.defaultTier= "${tiers[@]}" >/dev/null 2>&1 || fail "class tiers alone must render"
if render "${sub[@]}" --set execution.substrate.runtimeClassTiers.kata=root >/dev/null 2>&1; then fail "an unknown tier must not render"; fi

# The gateway NetworkPolicy admits the model port from Substrate's namespace. Kubernetes mode is refused (issue #1489).
has "the gateway policy admits Substrate's namespace" 'kubernetes.io/metadata.name: ate-system' "${sub[@]}" --show-only templates/networkpolicy.yaml
lacks "the gateway policy has no openshell.ai/managed-by peer" 'openshell.ai/managed-by' "${sub[@]}" --show-only templates/networkpolicy.yaml
if render "${sub[@]}" --set gateway.mode=kubernetes --set gateway.mcp.driver=agentgateway >/dev/null 2>&1; then fail "kubernetes gateway mode must not render (issue #1489)"; fi
has "the Substrate peer selector is configurable" 'kubernetes.io/metadata.name: substrate-x' "${sub[@]}" --set execution.substrate.namespace=substrate-x --set execution.substrate.gatewayClientNamespaceSelector.matchLabels.kubernetes\\.io/metadata\\.name=substrate-x --show-only templates/networkpolicy.yaml
# Substrate needs every harness image pinned by digest (#1192): the reconciler refuses to start
# without one, so the substrate CI values carry a digest and the config renders it.
# The default repository is the overlay with the guest server and launcher (#1087).
has "the substrate CI values pin the harness image by digest, and it is the substrate overlay" 'image: .*/sandbox-substrate:[^@ ]+@sha256:[0-9a-f]{64}' -f "$CHART/ci/substrate-values.yaml" --show-only templates/config.yaml
has "a repository set for the harness is used as it is with substrate" 'image: .*/my-sandbox:' "${sub[@]}" --set harnesses.opencode.image.repository=my-sandbox --set harnesses.opencode.image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 --show-only templates/config.yaml

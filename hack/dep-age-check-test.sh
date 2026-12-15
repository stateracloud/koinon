#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline tests (no network) of expand_vars in hack/dep-age-check.sh: the version a file keeps in a
# variable is what gets dated. Covers the shell, Dockerfile and YAML `NAME: value` forms (plain,
# quoted, trailing comment, list item), and that a name defined with two different values or not at
# all is left unexpanded (so dating it fails closed) instead of the first definition winning (old issue 549).

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -uo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)

# The parent run: builds the Go form once, runs this script once per form, then compares the logs.
if [[ -z ${DEP_AGE_FORM:-} ]]; then
	read -ra forms <<<"${DEP_AGE_FORMS:-bash go}"
	ptmp=$(mktemp -d "${TMPDIR:-/tmp}/dep-age-parity.XXXXXX") || exit 1
	trap 'rm -rf "$ptmp"' EXIT
	go build -C "$repo" -o "$ptmp/depcheck" ./hack/cmd/depcheck || { echo "FAIL: cannot build hack/cmd/depcheck"; exit 1; }
	declare -A pid
	for f in "${forms[@]}"; do
		LC_ALL=C DEP_AGE_FORM=$f DEP_AGE_BIN=$ptmp DEP_AGE_PARITY=$ptmp/parity.$f "$0" >"$ptmp/log.$f" 2>&1 &
		pid[$f]=$!
	done
	rc=0
	for f in "${forms[@]}"; do
		frc=0
		wait "${pid[$f]}" || frc=$?
		sed "s/^/[$f] /" "$ptmp/log.$f"
		((frc == 0)) || rc=1
	done
	if ((${#forms[@]} == 2)); then
		if cmp -s "$ptmp/parity.${forms[0]}" "$ptmp/parity.${forms[1]}"; then
			echo "dep-age-check-test: parity: $(grep -c '^== rc=' "$ptmp/parity.${forms[0]}") calls agree (exit code, output)"
		else
			echo "FAIL: the bash and the Go form differ (- ${forms[0]}, + ${forms[1]}):"
			diff -u "$ptmp/parity.${forms[0]}" "$ptmp/parity.${forms[1]}" | head -80
			rc=1
		fi
	fi
	exit "$rc"
fi
: "${DEP_AGE_BIN:?run without DEP_AGE_FORM}"
: "${DEP_AGE_PARITY:?run without DEP_AGE_FORM}"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/dep-age-check-test.XXXXXX") || exit 1
trap 'rm -rf "$tmp"' EXIT
fail=0

# dep_age <args>: the form under test, in the working directory (a fixture repository that holds the script).
dep_age() {
	case $DEP_AGE_FORM in
	bash) hack/dep-age-check.sh "$@" ;;
	go) "$DEP_AGE_BIN/depcheck" age "$@" ;;
	*)
		echo "DEP_AGE_FORM '$DEP_AGE_FORM' is not bash or go" >&2
		exit 2
		;;
	esac
}
calls=0
log_call() { # log_call <rc> <stdout file> <stderr file>: one entry of the parity log, the streams apart; dates, ages and commit ids are neutral
	calls=$((calls + 1))
	{
		echo "== rc=$1 call=$calls"
		sed -E -e 's/[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:]{8}Z/TIME/g' -e 's/age=-?[0-9.]+d/age=Nd/g' -e 's/changes since [0-9a-f]+/changes since HASH/' -e 's/age [0-9.-]+, minimum/age N, minimum/' "$2"
		echo "-- stderr"
		sed -E -e 's/[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:]{8}Z/TIME/g' -e 's/changes since [0-9a-f]+/changes since HASH/' "$3"
	} >>"$DEP_AGE_PARITY"
	cat "$3" >>"$2" # the cases below look for their text in both streams
}

if [[ $DEP_AGE_FORM == bash ]]; then

# Only the pure helpers: the script itself needs git and the network for a full check.
eval "$(sed -n \
	'/^image_location() {/,/^}/p; /^expand_vars() {/,/^}/p; /^pm_pin() {/,/^}/p; /^snapshot_pin() {/,/^}/p; /^check_snapshot() {/,/^}/p; /^age_days() {/,/^}/p; /^report() {/,/^}/p; /^dockerfile_specs=/p; /^mise_pin() {/,/^}/p; /^oci_annotation_created() {/,/^}/p; /^lock_pkg() {/,/^}/p' \
	"$repo/hack/dep-age-check.sh")"

# The URLs are assembled from parts so that no release-asset URL literal appears in this file:
# dep-age-check scans every changed file, this one included, and would try to date a fixture.
scheme="https:/" host="github.com" path="o/r/releases/download"
# shellcheck disable=SC2016 # a literal ${NAME} for expand_vars
url="$scheme/$host/$path/"'v${TOOL_VERSION}/x'
want() { # want <name> <file content> <expected url>
	local f="$tmp/f" got
	printf '%s\n' "$2" >"$f"
	got=$(expand_vars "$f" "$url")
	if [[ $got == "$3" ]]; then echo "ok   $1"; else echo "FAIL $1: got '$got', want '$3'"; fail=1; fi
}
expanded="$scheme/$host/$path/v1.2.3/x"

want "shell NAME=value" 'TOOL_VERSION=1.2.3' "$expanded"
want "Dockerfile ARG" 'ARG TOOL_VERSION=1.2.3' "$expanded"
want "YAML plain" '  TOOL_VERSION: 1.2.3' "$expanded"
want "YAML double quoted" '  TOOL_VERSION: "1.2.3"' "$expanded"
want "YAML single quoted" "  TOOL_VERSION: '1.2.3'" "$expanded"
want "YAML trailing comment" '  TOOL_VERSION: 1.2.3 # newest at least 3 days old' "$expanded"
want "YAML list item" '      - TOOL_VERSION: 1.2.3' "$expanded"
want "the same value twice is fine" 'TOOL_VERSION=1.2.3
  TOOL_VERSION: 1.2.3' "$expanded"
want "two different values stay unexpanded" 'TOOL_VERSION=1.2.3
  TOOL_VERSION: 9.9.9' "$url"
want "an undefined name stays unexpanded" 'OTHER_VERSION=1.2.3' "$url"
want "a longer name is not the name" 'MY_TOOL_VERSION: 9.9.9' "$url"

pins() { # pins <name> <line> <expected "package version" or empty>
	local got
	got=$(pm_pin "$2")
	if [[ $got == "$3" ]]; then echo "ok   $1"; else echo "FAIL $1: got '$got', want '$3'"; fail=1; fi
}
pins "packageManager pin" '  "packageManager": "pnpm@12.18.0",' "pnpm 12.18.0"
pins "packageManager pin with hash" '  "packageManager": "pnpm@12.18.0+sha512.abc"' "pnpm 12.18.0"
pins "Dockerfile PNPM_VERSION" 'ARG PNPM_VERSION=12.18.0' "pnpm 12.18.0"
pins "other ARG is not a pin" 'ARG NODE_VERSION=24.1.0' ""
pins "unrelated JSON line" '  "version": "0.0.0",' ""

# The Ubuntu snapshot ARG (issue 33): the line is recognised, and its own timestamp is its age.
snap() { # snap <name> <line> <expected ISO time or empty>
	local got
	got=$(snapshot_pin "$2")
	if [[ $got == "$3" ]]; then echo "ok   $1"; else echo "FAIL $1: got '$got', want '$3'"; fail=1; fi
}
snap "snapshot ARG" 'ARG UBUNTU_SNAPSHOT=20261027T000000Z' "2026-10-27T00:00:00Z"
snap "snapshot ARG, indented" '  ARG UBUNTU_SNAPSHOT=20261108T123456Z  ' "2026-11-08T12:34:56Z"
snap "not a snapshot ARG" 'ARG OTHER_SNAPSHOT=20261027T000000Z' ""
snap "malformed snapshot ID" 'ARG UBUNTU_SNAPSHOT=2026-10-27' ""
snap "snapshot ID without the Z" 'ARG UBUNTU_SNAPSHOT=20261027T000000' ""

# report/age_days end to end: an old snapshot passes, one younger than 3 days (or from the future) fails.
fails_is() { # fails_is <n> <ok message> <FAIL message>
	if [[ $fails -eq $1 ]]; then echo "$2"; else echo "$3"; fail=1; fi
}
# shellcheck disable=SC2034 # globals read by the eval-ed report()
fails=0 checked=0 WAIVER='' MIN_AGE_DAYS=3
check_snapshot "2026-10-27T00:00:00Z" 20261027T000000Z >/dev/null
fails_is 0 "ok   an old snapshot passes" "FAIL an old snapshot was rejected"
young=$(date -u -d '1 day ago' +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -v-1d +%Y-%m-%dT%H:%M:%SZ)
check_snapshot "$young" young >/dev/null
fails_is 1 "ok   a snapshot 1 day old fails" "FAIL a snapshot 1 day old passed"
check_snapshot "2099-01-01T00:00:00Z" future >/dev/null
fails_is 2 "ok   a snapshot from the future fails" "FAIL a future snapshot passed"
# shellcheck disable=SC2034
WAIVER=someone
check_snapshot "$young" young >/dev/null
fails_is 2 "ok   the waiver turns a young snapshot into WAIVED" "FAIL the waiver did not apply"

# The Dockerfile pathspecs must select every Dockerfile, named ones included.
# shellcheck disable=SC2154 # defined by the eval above
selected=$(git -C "$repo" ls-files -- "${dockerfile_specs[@]}")
for want_file in hack/e2e-toolchain/Dockerfile hack/e2e-toolchain/web.Dockerfile; do
	if grep -qxF "$want_file" <<<"$selected"; then echo "ok   dockerfile specs select $want_file"; else echo "FAIL dockerfile specs miss $want_file"; fail=1; fi
done

# #537: OCI chart artifacts date from org.opencontainers.image.created; nothing dated fails closed.
ann() { # ann <name> <json> <want first line or empty>
	local got
	got=$(oci_annotation_created "$2" | head -1)
	if [[ $got == "$3" ]]; then echo "ok   $1"; else echo "FAIL $1: got '$got', want '$3'"; fail=1; fi
}
ann "helm chart annotation" \
	'{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","annotations":{"org.opencontainers.image.created":"2026-11-03T19:22:02Z"},"config":{"mediaType":"application/vnd.cncf.helm.config.v1+json","digest":"sha256:abc","size":1}}' \
	"2026-11-03T19:22:02Z"
ann "index descriptor annotation" \
	'{"schemaVersion":2,"manifests":[{"digest":"sha256:abc","annotations":{"org.opencontainers.image.created":"2026-01-02T03:04:05Z"}}]}' \
	"2026-01-02T03:04:05Z"
ann "no created annotation" \
	'{"schemaVersion":2,"config":{"mediaType":"application/vnd.cncf.helm.config.v1+json","digest":"sha256:abc","size":1}}' \
	""

# A found image reference that cannot be dated must FAIL (report unknown), never exit without a line.
# Stub the network helpers and exercise check_image offline (#537). Digests are assembled so this
# file never contains a literal name@sha256:<64 hex> that the live dep-age scan would try to date.
fake_digest=sha256:$(printf 'a%.0s' {1..64})
fake_chart_ref="ghcr.io/example/helm-chart@$fake_digest"

run_check_image() { # run_check_image <manifest-json> [ref] -> stdout of check_image + counters
	local manifest=$1
	local ref=${2:-$fake_chart_ref}
	local frag=$tmp/check_image_frag.sh
	cat >"$frag" <<EOF
#!/usr/bin/env bash
set -euo pipefail
MIN_AGE_DAYS=3
WAIVER=
fails=0
checked=0
report() {
	local what=\$1 age=\$2 src=\$3 note=\${4:-} status=OK
	checked=\$((checked + 1))
	[[ \$age == unknown ]] && status=FAIL
	[[ \$status == FAIL ]] && fails=\$((fails + 1))
	printf '%s %s age=%s %s\\n' "\$status" "\$what" "\$age" "\$src"
	return 0
}
age_days() { echo 9.9; }
image_manifest() { printf 'host=%s repo=%s\\n' "\$1" "\$2" >&2; printf '%s' $(printf '%q' "$manifest"); }
image_blob() { printf '%s' '{"name":"chart","version":"0.0.0"}'; }
image_registry_published() { return 1; }
EOF
	sed -n \
		'/^image_location() {/,/^}/p; /^oci_annotation_created() {/,/^}/p; /^consider_created() {/,/^}/p; /^check_image() {/,/^}/p' \
		"$repo/hack/dep-age-check.sh" >>"$frag"
	{
		printf 'check_image %q\n' "$ref"
		# Literal $checked/$fails for the frag; expand when the frag runs.
		cat <<'FRAGTAIL'
echo "checked=$checked"
echo "fails=$fails"
FRAGTAIL
	} >>"$frag"
	bash "$frag" 2>&1
}

out=$(run_check_image '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.cncf.helm.config.v1+json","digest":"sha256:dead","size":1},"layers":[]}') || true
if grep -q '^FAIL ' <<<"$out" && grep -q 'checked=1' <<<"$out" && grep -q 'fails=1' <<<"$out"; then
	echo "ok   undatable image reference fails closed (checked=1)"
else
	echo "FAIL undatable image reference: $out"
	fail=1
fi

out=$(run_check_image '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","annotations":{"org.opencontainers.image.created":"2026-01-01T00:00:00Z"},"config":{"mediaType":"application/vnd.cncf.helm.config.v1+json","digest":"sha256:dead","size":1},"layers":[]}') || true
if grep -q '^OK ' <<<"$out" && grep -q 'annotation' <<<"$out" && grep -q 'checked=1' <<<"$out" && grep -q 'fails=0' <<<"$out"; then
	echo "ok   OCI chart annotation dates the reference"
else
	echo "FAIL OCI chart annotation: $out"
	fail=1
fi

# An oci:// chart reference is read like an image reference, and docker.io names reach the Hub API.
out=$(run_check_image '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","annotations":{"org.opencontainers.image.created":"2026-01-01T00:00:00Z"},"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:dead","size":1},"layers":[]}' "oci://docker.io/alpine@$fake_digest") || true
if grep -q '^OK ' <<<"$out" && grep -qF 'host=registry-1.docker.io repo=library/alpine' <<<"$out"; then
	echo "ok   oci:// prefix is stripped and docker.io/alpine resolves through image_location"
else
	echo "FAIL oci:// prefix: $out"
	fail=1
fi

# mise_pin (ADR 0124): the pins that dep-age-check dates in mise.toml.
mpin() { # mpin <name> <line> <expected output, lines joined by |>
	local got
	got=$(mise_pin "$2" | paste -sd'|' -)
	if [[ $got == "$3" ]]; then echo "ok   $1"; else echo "FAIL $1: got '$got', want '$3'"; fail=1; fi
}
mpin "mise aqua pin" '"aqua:koalaman/shellcheck" = "0.11.0"' "koalaman/shellcheck 0.11.0"
mpin "mise aqua pin, trailing comment" '"aqua:rhysd/actionlint" = "1.7.12" # lint' "rhysd/actionlint 1.7.12"
mpin "mise github pin" '"github:zizmorcore/zizmor" = "1.32.0"' "zizmorcore/zizmor 1.32.0"
mpin "mise version, plain min_version" 'min_version = "2026.11.10"' "jdx/mise 2026.11.10"
mpin "mise version, hard and soft" 'min_version = { hard = "2026.11.9", soft = "2026.11.10" }' "jdx/mise 2026.11.9|jdx/mise 2026.11.10"
mpin "a tool by short name cannot be dated" 'shellcheck = "0.11.0"' "UNDATABLE shellcheck"
mpin "an inline table cannot be dated" '"aqua:koalaman/shellcheck" = { version = "0.11.0" }' "UNDATABLE aqua:koalaman/shellcheck"
mpin "a table header is no pin" '[tools]' ""
mpin "a comment is no pin" '# "aqua:koalaman/shellcheck" = "0.11.0"' ""

# image_location: Docker Hub names reach registry-1.docker.io whatever their prefix (docker.io serves a web page).
loc() { # loc <name> <expected "host repo">
	local got
	got=$(image_location "$1")
	if [[ $got == "$2" ]]; then echo "ok   image_location $1"; else echo "FAIL image_location $1: got '$got', want '$2'"; fail=1; fi
}
loc registry "registry-1.docker.io library/registry"
loc docker.io/library/registry "registry-1.docker.io library/registry"
loc docker.io/registry "registry-1.docker.io library/registry"
loc index.docker.io/bitnami/redis "registry-1.docker.io bitnami/redis"
loc bitnami/redis "registry-1.docker.io bitnami/redis"
loc ghcr.io/o/r "ghcr.io o/r"
loc localhost:5001/x "localhost:5001 x"
loc docker.io/alpine "registry-1.docker.io library/alpine"
loc index.docker.io/alpine "registry-1.docker.io library/alpine"
loc alpine "registry-1.docker.io library/alpine"
loc docker.io/myorg/app "registry-1.docker.io myorg/app"

else
	echo "skip the helper-function tests (the bash form's functions; hack/cmd/depcheck has them as Ginkgo specs)"
fi

# A mise.toml tool that is not an aqua: or github: pin fails closed (no network needed).
w=$(mktemp -d "$tmp/mise.XXXXXX") || exit 1
mkdir -p "$w/hack"
cp "$repo/hack/dep-age-check.sh" "$w/hack/"
(
	cd "$w" || exit 1
	git init -q -b main . && git config user.name t && git config user.email t@example.invalid
	echo base >README.txt && git add -A && git commit -q -m base
	printf '[tools]\nshellcheck = "0.11.0"\n' >mise.toml && git add -A && git commit -q -m add
)
rc=0
(cd "$w" && dep_age HEAD~1 >"$w/out" 2>"$w/err") || rc=$?
log_call "$rc" "$w/out" "$w/err"
if [[ $rc -eq 1 ]] && grep -q 'mise.toml shellcheck' "$w/out"; then
	echo "ok   dep-age-check: a mise.toml tool without aqua: or github: fails"
else
	echo "FAIL dep-age-check mise.toml (rc $rc)"; cat "$w/out"; fail=1
fi

if [[ $DEP_AGE_FORM == bash ]]; then
# pnpm lockfiles (ADR 0079): the package keys of a lockfile and the per-project exact-version exemptions.
lockpkg() { # lockpkg <name> <line> <expected "package version" or empty>
	local got
	got=$(lock_pkg "$2")
	if [[ $got == "$3" ]]; then echo "ok   $1"; else echo "FAIL $1: got '$got', want '$3'"; fail=1; fi
}
lockpkg "lock plain key" "  typescript@5.9.3:" "typescript 5.9.3"
lockpkg "lock scoped quoted key" "  '@opencode/plugin@2.2.6':" "@opencode/plugin 2.2.6"
lockpkg "lock snapshot key with peers" "  '@a/b@1.0.0(c@2.0.0)(d@3.0.0)':" "@a/b 1.0.0"
lockpkg "lock prerelease" "  foo@1.0.0-rc.1:" "foo 1.0.0-rc.1"
lockpkg "lock importer entry is not a key" "      '@a/b':" ""
lockpkg "lock dependency line is not a key" "    foo: 1.0.0" ""
lockpkg "lock git or tarball key is not dated" "  foo@https://example.invalid/foo.tgz:" ""
lockpkg "lock section header" "packages:" ""
fi

# A lockfile in a nested project is checked,  (no network: a stub curl).
w=$(mktemp -d "$tmp/lock.XXXXXX") || exit 1
mkdir -p "$w/hack" "$w/stub" "$w/plugins/sub"
cp "$repo/hack/dep-age-check.sh" "$w/hack/"
cat >"$w/stub/curl" <<'STUB'
#!/usr/bin/env bash
# The registry answers: 1.0.0 was published now, 2.0.0 long ago.
now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
printf '{"time":{"1.0.0":"%s","2.0.0":"2020-01-01T00:00:00Z"}}' "$now"
STUB
chmod +x "$w/stub/curl"
(
	cd "$w" || exit 1
	git init -q -b main . && git config user.name t && git config user.email t@example.invalid
	echo base >README.txt && git add -A && git commit -q -m base
	printf "lockfileVersion: '9.0'\n\npackages:\n\n  old@2.0.0:\n    resolution: {integrity: x}\n" >plugins/sub/pnpm-lock.yaml
	git add -A && git commit -q -m old
)
run_lock() { # run_lock <name> <lock lines to add> <workspace yaml or empty> <expected rc> <expected output pattern> [waiver]
	local rc=0
	(
		cd "$w" || exit 1
		git reset -q --hard HEAD
		printf '%b' "$2" >>plugins/sub/pnpm-lock.yaml
		if [[ -n $3 ]]; then printf '%b' "$3" >plugins/sub/pnpm-workspace.yaml; fi
		git add -A && git commit -q --allow-empty -m "case"
		# the stub answers for the bash form as curl on the PATH, and for the Go form as its fetch hook
		DEP_AGE_WAIVER="${6:-}" PATH="$w/stub:$PATH" DEPCHECK_FETCH_STUB="$w/stub/curl" dep_age HEAD~1 >"$w/out" 2>"$w/err"
	) || rc=$?
	log_call "$rc" "$w/out" "$w/err"
	if [[ $rc -eq $4 ]] && grep -q -- "$5" "$w/out"; then echo "ok   dep-age-check lockfile: $1"; else echo "FAIL dep-age-check lockfile: $1 (rc $rc, want $4)"; cat "$w/out"; fail=1; fi
}
run_lock "an old version in a nested lockfile passes" "\n  older@2.0.0:\n" "" 0 "npm older 2.0.0"
run_lock "a young version in a nested lockfile fails" "\n  young@1.0.0:\n" "" 1 "FAIL.*npm young 1.0.0"
run_lock "an exclude entry in the project's workspace file does not exempt" "\n  young@1.0.0:\n" "minimumReleaseAgeExclude:\n  - young@1.0.0\n" 1 "FAIL.*npm young 1.0.0"
run_lock "the waiver label exempts a young version" "\n  young@1.0.0:\n" "" 0 "WAIVED.*npm young 1.0.0" someone
run_lock "an exemption of another version does not pass" "\n  young@1.0.0:\n" "minimumReleaseAgeExclude:\n  - young@1.0.1\n" 1 "FAIL.*npm young 1.0.0"

# Offline cases (no network): the same fixture for both forms, so they must agree on every line, the banner,
# the WARN lines, the fail-closed lines and the summary included.
# The only request an offline case may make: the release of the mise version (an old one). Any other request fails.
mkdir -p "$tmp/offline-stub"
cat >"$tmp/offline-stub/curl" <<'STUB'
#!/usr/bin/env bash
[[ "$*" == *"repos/jdx/mise/releases/tags/v2026.12.13"* ]] || exit 22
printf '{"published_at":"2020-01-01T00:00:00Z"}'
STUB
chmod +x "$tmp/offline-stub/curl"
offline() { # offline <name> <expected rc> <expected patterns, one per line, all must match> <waiver> <path=content>...: files added on top of a base commit
	local name=$1 want=$2 pat=$3 waiver=$4 d rc=0 kv p ok=1
	shift 4
	d=$(mktemp -d "$tmp/off.XXXXXX") || exit 1
	mkdir -p "$d/hack"
	cp "$repo/hack/dep-age-check.sh" "$d/hack/"
	(
		cd "$d" || exit 1
		git init -q -b main . && git config user.name t && git config user.email t@example.invalid
		echo base >README.txt && git add -A && git commit -q -m base
		for kv in "$@"; do
			mkdir -p "$(dirname "${kv%%=*}")"
			printf '%b' "${kv#*=}" >"${kv%%=*}"
		done
		git add -A && git commit -q --allow-empty -m change
	)
	(cd "$d" && DEP_AGE_WAIVER=$waiver PATH="$tmp/offline-stub:$PATH" DEPCHECK_FETCH_STUB="$tmp/offline-stub/curl" dep_age HEAD~1 >"$d/out" 2>"$d/err") || rc=$?
	log_call "$rc" "$d/out" "$d/err"
	while IFS= read -r p; do [[ -z $p ]] || grep -qF -- "$p" "$d/out" || ok=0; done <<<"$pat"
	if [[ $rc -eq $want && $ok -eq 1 ]]; then echo "ok   dep-age-check: $name"; else echo "FAIL dep-age-check: $name (rc $rc, want $want)"; cat "$d/out"; fail=1; fi
}
marker="dep-age"": github="
offline "a change with nothing to date passes" 0 "0 versions checked; none younger than 3 days" "" "README.txt=more\n"
offline "a versions.env tool without an entry fails closed" 1 "FAIL    NEWTOOL 1.0.0 (no entry in tool_repo of hack/dep-age-check.sh)" "" "hack/versions.env=NEWTOOL_VERSION=1.0.0\n"
offline "the waiver turns the unknown tool into WAIVED" 0 "WAIVED  NEWTOOL 1.0.0" someone "hack/versions.env=NEWTOOL_VERSION=1.0.0\n"
offline "a snapshot from the future fails, an old one passes" 1 "OK      ubuntu snapshot 20200101T000000Z" "" "hack/x/Dockerfile=ARG UBUNTU_SNAPSHOT=20200101T000000Z\nARG UBUNTU_SNAPSHOT=20991231T000000Z\n"
# The Verify case of #1696 without the network: a pin one day old fails with the same line in both forms.
yesterday=$(date -u -d '1 day ago' +%Y%m%dT000000Z 2>/dev/null || date -u -v-1d +%Y%m%dT000000Z)
offline "a tab-indented pin and mise version are read as bash does" 0 "WARN    test/e2e/kind/up.sh: OTHER_VERSION has no entry
OK      github jdx/mise v2026.12.13" "" "test/e2e/kind/up.sh=\tOTHER_VERSION=1.0.0\n" "mise.toml=\tmin_version = \"2026.12.13\"\t\n"
offline "a snapshot pinned one day ago is too young" 1 "FAIL    ubuntu snapshot $yesterday" "" "hack/y/Dockerfile=ARG UBUNTU_SNAPSHOT=$yesterday\\n"
offline "a platform pin without an entry warns" 0 "WARN    test/e2e/kind/up.sh: OTHER_VERSION has no entry in pin_repo" "" "test/e2e/kind/up.sh=OTHER_VERSION=1.0.0\n"
offline "a marker without a version warns" 0 "WARN    release/v.yaml: dep-age marker without a version on the line: foo: none # ${marker}o/foo" "" "release/v.yaml=foo: none # ${marker}o/foo\n"
offline "mise.toml: an inline table cannot be dated" 1 "FAIL    mise.toml aqua:koalaman/shellcheck (not an aqua: or github: pin)" "" "mise.toml=[tools]\n\"aqua:koalaman/shellcheck\" = { version = \"0.11.0\" }\n"
offline "docs and markdown are not scanned for markers or images" 0 "0 versions checked" "" "docs/a.txt=1.0.0 # ${marker}o/docs\n" "n.md=1.0.0 # ${marker}o/md\n"

[[ $fail -eq 0 ]] && echo "dep-age-check tests passed"
exit "$fail"

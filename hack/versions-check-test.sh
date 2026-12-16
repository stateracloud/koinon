#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests of hack/versions-check.sh on a copy of the real tree's inputs: the clean copy passes, and
# each kind of drift (Dockerfile ARG, checksum, setup-helm input, golangci-lint input, a second
# literal in a workflow or a script, the CONTRIBUTING table, a malformed file) fails.
#
# Parity (ADR 0118, group port; #1696): the cases run against the bash form (hack/versions-check.sh) and the Go
# form (`depcheck versions`, hack/cmd/depcheck), one run of this script for each. Each check logs its exit code
# and its output; the two logs must agree. VERSIONS_CHECK_FORMS="bash" or "go" runs one form only (no parity
# check then). Both forms run with LC_ALL=C: the Go form sorts file names by bytes, the bash form by locale.
# shellcheck disable=SC2016 # the fixtures edit literal workflow text

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -uo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)

# The parent run: builds the Go form once, runs this script once per form, then compares the logs.
if [[ -z ${VERSIONS_CHECK_FORM:-} ]]; then
	read -ra forms <<<"${VERSIONS_CHECK_FORMS:-bash go}"
	ptmp=$(mktemp -d "${TMPDIR:-/tmp}/versions-check-parity.XXXXXX") || exit 1
	trap 'rm -rf "$ptmp"' EXIT
	go build -C "$repo" -o "$ptmp/depcheck" ./hack/cmd/depcheck || { echo "FAIL: cannot build hack/cmd/depcheck"; exit 1; }
	declare -A pid
	for f in "${forms[@]}"; do
		LC_ALL=C VERSIONS_CHECK_FORM=$f VERSIONS_CHECK_BIN=$ptmp VERSIONS_CHECK_PARITY=$ptmp/parity.$f "$0" >"$ptmp/log.$f" 2>&1 &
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
			echo "versions-check-test: parity: $(grep -c '^== rc=' "$ptmp/parity.${forms[0]}") calls agree (exit code, output)"
		else
			echo "FAIL: the bash and the Go form differ (- ${forms[0]}, + ${forms[1]}):"
			diff -u "$ptmp/parity.${forms[0]}" "$ptmp/parity.${forms[1]}" | head -80
			rc=1
		fi
	fi
	exit "$rc"
fi
: "${VERSIONS_CHECK_BIN:?run without VERSIONS_CHECK_FORM}"
: "${VERSIONS_CHECK_PARITY:?run without VERSIONS_CHECK_FORM}"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/versions-check-test.XXXXXX") || exit 1
trap 'rm -rf "$tmp"' EXIT
# ko-config.sh names the fixture's path in its messages; the Go form cleans a doubled slash of TMPDIR
norm="s#$tmp/w\\.[A-Za-z0-9]+#W#g;s#${tmp//\/\//\/}/w\\.[A-Za-z0-9]+#W#g"
calls=0
log_call() { # log_call <rc> <stdout file> <stderr file>: one entry of the parity log, the streams apart
	calls=$((calls + 1))
	{
		echo "== rc=$1 call=$calls"
		sed -E "$norm" "$2"
		echo "-- stderr"
		sed -E "$norm" "$3"
	} >>"$VERSIONS_CHECK_PARITY"
	cat "$3" >>"$2" # the cases below look for their text in both streams
}

fail=0
check() { # check <name> <expected rc> <rc>
	if [[ $2 == "$3" ]]; then echo "ok   $1"; else echo "FAIL $1 (rc $3, want $2)"; fail=1; fi
}

fresh() { # a copy of the inputs, echoes its path
	local w
	w=$(mktemp -d "$tmp/w.XXXXXX") || exit 1
	mkdir -p "$w/hack/e2e-toolchain" "$w/.github/workflows" "$w/test/e2e"
	cp "$repo/hack/versions.env" "$repo/hack/govulncheck.sh" "$w/hack/"
	cp "$repo/hack/e2e-toolchain/Dockerfile" "$w/hack/e2e-toolchain/"
	cp "$repo"/.github/workflows/*.yml "$w/.github/workflows/"
	cp "$repo/CONTRIBUTING.md" "$repo/.goreleaser.yaml" "$w/"
	mkdir -p "$w/hack/base-images"
	cp "$repo/hack/base-images/Dockerfile" "$w/hack/base-images/"
	mkdir -p "$w/test/e2e/kind/clients"
	cp "$repo/test/e2e/kind/clients/Dockerfile" "$w/test/e2e/kind/clients/"
	mkdir -p "$w/hack/sub"
	printf '#!/usr/bin/env bash\nko_base_setup\nko build --bare ./cmd/x\n' >"$w/hack/sub/build.sh"
	echo "$w"
}
run() { # run <dir>: the form under test on that tree; its output is in <dir>/out
	local rc=0
	case $VERSIONS_CHECK_FORM in
	bash) VERSIONS_CHECK_ROOT=$1 "$repo/hack/versions-check.sh" >"$1/out" 2>"$1/err" || rc=$? ;;
	go) (cd "$repo" && VERSIONS_CHECK_ROOT=$1 "$VERSIONS_CHECK_BIN/depcheck" versions) >"$1/out" 2>"$1/err" || rc=$? ;; # from the repo: the tool finds ko-config.sh in the working directory's checkout
	*)
		echo "VERSIONS_CHECK_FORM '$VERSIONS_CHECK_FORM' is not bash or go" >&2
		exit 2
		;;
	esac
	log_call "$rc" "$1/out" "$1/err"
	return "$rc"
}
subst() { # subst <file> <from> <to>: first occurrence, portable (no sed -i)
	local f=$1 content
	content=$(cat "$f")
	[[ $content == *"$2"* ]] || { echo "test setup: '$2' not in $f" >&2; exit 1; }
	printf '%s\n' "${content/"$2"/$3}" >"$f"
}
flip_digest() { # flip_digest <file> <image ref without digest>: change the last hex digit of its pin
	local f=$1 pin
	pin=$(grep -o -m1 -- "$2@sha256:[0-9a-f]*" "$f") || { echo "test setup: '$2@sha256:' not in $f" >&2; exit 1; }
	subst "$f" "$pin" "${pin%?}$([[ ${pin: -1} == 0 ]] && echo 1 || echo 0)"
}
strip_digest() { # strip_digest <file> <image ref without digest>: the pin becomes a plain tag reference
	local f=$1 pin
	pin=$(grep -o -m1 -- "$2@sha256:[0-9a-f]*" "$f") || { echo "test setup: '$2@sha256:' not in $f" >&2; exit 1; }
	subst "$f" "$pin" "$2"
}
expect_fail() { # expect_fail <name> <dir> <message fragment>
	local rc=0
	run "$2" || rc=$?
	check "$1: exit 1" 1 "$rc"
	grep -qF -- "$3" "$2/out" || { echo "FAIL $1: output lacks '$3'"; cat "$2/out"; fail=1; }
}

w=$(fresh)
rc=0
run "$w" || rc=$?
check "the repository's own tree is consistent" 0 "$rc"

w=$(fresh)
subst "$w/hack/e2e-toolchain/Dockerfile" "ARG KIND_VERSION=" "ARG KIND_VERSION=x"
expect_fail "Dockerfile kind version drift" "$w" "ARG KIND_VERSION"

w=$(fresh)
subst "$w/hack/e2e-toolchain/Dockerfile" "ARG KO_SHA256_arm64=4" "ARG KO_SHA256_arm64=5"
expect_fail "Dockerfile ko arm64 checksum drift" "$w" "KO_SHA256_arm64"

w=$(fresh)
subst "$w/hack/e2e-toolchain/Dockerfile" "ARG KUBECTL_VERSION=v" "ARG KUBECTL_VERSION=vX"
expect_fail "Dockerfile kubectl drift" "$w" "KUBECTL_VERSION"

w=$(fresh)
subst "$w/.github/workflows/ci.yml" "version: v4.3.1" "version: v4.3.2"
expect_fail "setup-helm version drift" "$w" "azure/setup-helm"

w=$(fresh)
subst "$w/.github/workflows/ci.yml" "version: v2.15.0" "version: v2.15.1"
expect_fail "golangci-lint input drift" "$w" "golangci-lint-action"

w=$(fresh)
subst "$w/.github/workflows/e2e-kind.yml" "    steps:" "    env:
      KIND_VERSION: v0.1.0
    steps:"
expect_fail "a workflow env entry repeats a versions.env name" "$w" "KIND_VERSION is set outside"

w=$(fresh)
printf 'KO_VERSION=0.1.0\n' >"$w/test/e2e/x.sh"
expect_fail "a script assigns a versions.env name" "$w" "KO_VERSION is set outside"

w=$(fresh)
subst "$w/CONTRIBUTING.md" "| Helm | v4.3.1 |" "| Helm | v4.3.0 |"
expect_fail "CONTRIBUTING table drift" "$w" "'Helm' row"

w=$(fresh)
subst "$w/hack/govulncheck.sh" '"golang.org/x/vuln/cmd/govulncheck@${GOVULNCHECK_VERSION}"' 'golang.org/x/vuln/cmd/govulncheck@v1.9.0'
expect_fail "a govulncheck version literal in the wrapper script" "$w" "literal govulncheck/gofumpt"

w=$(fresh)
printf 'go run mvdan.cc/gofumpt@v0.12.0 -l x\n' >"$w/hack/x.sh"
expect_fail "a gofumpt version literal in a script" "$w" "literal govulncheck/gofumpt"

w=$(fresh)
subst "$w/.github/workflows/release.yml" '"github.com/google/go-containerregistry/cmd/crane@${CRANE_VERSION}"' 'github.com/google/go-containerregistry/cmd/crane@v0.22.1'
expect_fail "a crane version literal in a workflow" "$w" "literal govulncheck/gofumpt/crane"

w=$(fresh)
printf 'GOFUMPT_VERSION=v0.1.0\n' >"$w/hack/x.sh"
expect_fail "a script assigns GOFUMPT_VERSION" "$w" "GOFUMPT_VERSION is set outside"

w=$(fresh)
printf 'BAD_VERSION="1.0"\n' >>"$w/hack/versions.env"
expect_fail "a quoted value" "$w" "not <TOOL>_VERSION"

w=$(fresh)
printf 'X_SHA256_AMD64=abc\n' >>"$w/hack/versions.env"
expect_fail "a short checksum" "$w" "not a sha256"

w=$(fresh)
printf 'BASH_ENV=evil.sh\n' >>"$w/hack/versions.env"
expect_fail "a name the workflow loader would pass to \$GITHUB_ENV as BASH_ENV" "$w" "not <TOOL>_VERSION"

# the downloads go through hack/fetch-pinned.sh now, so the rule is fed a line of its own
w=$(fresh)
printf '      - run: echo "${X_SHA256_AMD64} f" | sha256sum -c -\n' >>"$w/.github/workflows/ci.yml"
expect_fail "sha256sum -c line with one space" "$w" "two spaces"

w=$(fresh)
printf '      - run: echo "${X_SHA256_AMD64}f" | sha256sum -c -\n' >>"$w/.github/workflows/e2e-kind.yml"
expect_fail "sha256sum -c line with no space" "$w" "two spaces"

w=$(fresh)
subst "$w/CONTRIBUTING.md" "| Helm | v4.3.1 |" "| Helm | v4.3.10 |"
expect_fail "CONTRIBUTING row with a longer version" "$w" "'Helm' row"

# the loader prints no line outside the name rule, even from a hostile file
w=$(fresh)
mkdir -p "$w/hack"
cp "$repo/hack/versions-env.sh" "$w/hack/"
printf 'BASH_ENV=evil.sh\nPATH=/x\nFOO_VERSION=1.0\n' >>"$w/hack/versions.env"
out=$("$w/hack/versions-env.sh")
check "versions-env.sh keeps FOO_VERSION" 0 "$(grep -c '^FOO_VERSION=1.0$' <<<"$out" | sed 's/^1$/0/')"
check "versions-env.sh drops BASH_ENV and PATH" 0 "$(grep -cE '^(BASH_ENV|PATH)=' <<<"$out" || true)"

# The mise trial (ADR 0124): fixtures built from the tree's own versions.env. No mise binary is needed.
mise_fixture() { # mise_fixture <dir>: a mise.toml and a mise.lock that agree with <dir>/hack/versions.env
	local d=$1 t repo v sha pair
	{
		echo 'min_version = "2026.11.10"'
		echo
		echo '[tools]'
		for pair in SHELLCHECK:koalaman/shellcheck ACTIONLINT:rhysd/actionlint ZIZMOR:zizmorcore/zizmor HADOLINT:hadolint/hadolint GITLEAKS:gitleaks/gitleaks; do
			t=${pair%%:*} repo=${pair#*:}
			v=$(sed -n "s/^${t}_VERSION=//p" "$d/hack/versions.env")
			echo "\"aqua:$repo\" = \"$v\""
		done
	} >"$d/mise.toml"
	: >"$d/mise.lock"
	for pair in SHELLCHECK:koalaman/shellcheck ACTIONLINT:rhysd/actionlint ZIZMOR:zizmorcore/zizmor HADOLINT:hadolint/hadolint GITLEAKS:gitleaks/gitleaks; do
		t=${pair%%:*} repo=${pair#*:}
		v=$(sed -n "s/^${t}_VERSION=//p" "$d/hack/versions.env")
		sha=$(sed -n "s/^${t}_SHA256_AMD64=//p" "$d/hack/versions.env")
		{
			printf '[[tools."aqua:%s"]]\nversion = "%s"\nbackend = "aqua:%s"\n\n' "$repo" "$v" "$repo"
			printf '[tools."aqua:%s"."platforms.linux-x64"]\nchecksum = "sha256:%s"\nurl = "https://example.invalid/x64"\n\n' "$repo" "$sha"
			printf '[tools."aqua:%s"."platforms.linux-arm64"]\nchecksum = "sha256:%064d"\nurl = "https://example.invalid/arm64"\n\n' "$repo" 1
			printf '[tools."aqua:%s"."platforms.macos-arm64"]\nchecksum = "sha256:%064d"\nurl = "https://example.invalid/mac"\n\n' "$repo" 2
		} >>"$d/mise.lock"
	done
}

w=$(fresh)
rc=0
run "$w" || rc=$?
check "no mise files: nothing to compare" 0 "$rc"

w=$(fresh)
mise_fixture "$w"
rc=0
run "$w" || rc=$?
check "mise.toml and mise.lock agree with versions.env" 0 "$rc"

w=$(fresh)
mise_fixture "$w"
rm "$w/mise.lock"
expect_fail "mise.toml without mise.lock" "$w" "mise.lock is missing"

w=$(fresh)
mise_fixture "$w"
subst "$w/mise.toml" '"aqua:rhysd/actionlint" = "' '"aqua:rhysd/actionlint" = "9.'
expect_fail "mise.toml version drift" "$w" "mise.toml: rhysd/actionlint"

w=$(fresh)
mise_fixture "$w"
subst "$w/mise.lock" 'version = "0.11.0"' 'version = "0.11.1"'
expect_fail "mise.lock version drift" "$w" "mise.lock: koalaman/shellcheck is '0.11.1'"

w=$(fresh)
mise_fixture "$w"
sum=$(sed -n 's/^HADOLINT_SHA256_AMD64=//p' "$w/hack/versions.env")
subst "$w/mise.lock" "sha256:$sum" "sha256:$(printf '%064d' 9)"
expect_fail "mise.lock linux-x64 checksum drift" "$w" "hadolint/hadolint linux-x64 checksum"

w=$(fresh)
mise_fixture "$w"
subst "$w/mise.lock" '[tools."aqua:gitleaks/gitleaks"."platforms.macos-arm64"]' '[tools."aqua:gitleaks/gitleaks"."platforms.macos-x64"]'
expect_fail "mise.lock without macos-arm64" "$w" "gitleaks/gitleaks has no sha256 checksum for macos-arm64"

w=$(fresh)
mise_fixture "$w"
printf '"aqua:kubernetes-sigs/kind" = "0.33.0"\n' >>"$w/mise.toml"
expect_fail "mise.toml tool outside the five" "$w" "not one of the five trial tools"

# mise.toml allows tool versions only (ADR 0124 decision 5): every other line fails, indented or not.
toml_extra() { # toml_extra <label> <message for printf> <expected text in the failure>
	local w
	w=$(fresh)
	mise_fixture "$w"
	# shellcheck disable=SC2059 # the caller's text is the printf format (it holds \t and \n)
	printf "$2" >>"$w/mise.toml"
	expect_fail "mise.toml: $1" "$w" "$3"
}
toml_extra "[env] with a column-0 key" '[env]\nFOO = "bar"\n' "is not allowed: '[env]'"
toml_extra "[env] with an indented key" '[env]\n  FOO = "bar"\n' "is not allowed: '[env]'"
toml_extra "an indented FOO under [env] (header removed)" '  FOO = "bar"\n' "is not allowed: '  FOO"
toml_extra "an empty [env]" '[env]\n' "is not allowed: '[env]'"
toml_extra "[hooks] with a tab-indented enter" '[hooks]\n\tenter = "echo hi"\n' "is not allowed: '[hooks]'"
toml_extra "a tab-indented hook line" '\tenter = "echo hi"\n' "is not allowed"
toml_extra "[tasks.lint] with an indented run" '[tasks.lint]\n  run = "make lint"\n' "is not allowed: '[tasks.lint]'"
toml_extra "an indented task run line" '  run = "make lint"\n' "is not allowed: '  run"
toml_extra "[settings] with experimental" '[settings]\nexperimental = true\n' "is not allowed: '[settings]'"
toml_extra "experimental at the top" 'experimental = true\n' "is not allowed: 'experimental = true'"
toml_extra "a top-level env table" 'env = { FOO = "bar" }\n' "is not allowed: 'env = "
toml_extra "an indented top-level env table" '  env = { FOO = "bar" }\n' "is not allowed"

# a tool line with indentation and a trailing comment is still a tool line, and the real file shape passes
w=$(fresh)
mise_fixture "$w"
subst "$w/mise.toml" '"aqua:rhysd/actionlint"' '  "aqua:rhysd/actionlint"'
printf '# a comment\n\n' >>"$w/mise.toml"
rc=0
run "$w" || rc=$?
check "mise.toml: an indented tool line and a comment pass" 0 "$rc"

# mise.lock holds the five tools only
w=$(fresh)
mise_fixture "$w"
printf '[[tools."aqua:kubernetes-sigs/kind"]]\nversion = "0.33.0"\nbackend = "aqua:kubernetes-sigs/kind"\n' >>"$w/mise.lock"
expect_fail "mise.lock tool outside the five" "$w" "mise.lock: 'aqua:kubernetes-sigs/kind' is not one of the five"

# One source for the Go base images (#1224, #1579): hack/base-images/Dockerfile
w=$(fresh)
run "$w"
rc=$?
check "base images: the real source passes" 0 "$rc"
w=$(fresh)
strip_digest "$w/hack/base-images/Dockerfile" "cgr.dev/chainguard/static:latest"
expect_fail "base images: ko-default as a tag" "$w" "not pinned by digest"
w=$(fresh)
strip_digest "$w/hack/base-images/Dockerfile" "cgr.dev/chainguard/git:latest"
expect_fail "base images: ko-git as a tag" "$w" "not pinned by digest"
# --stage drops the tag; the release's --kos-base needs nonroot, so a digest pin of another tag fails here too.
w=$(fresh)
subst "$w/hack/base-images/Dockerfile" "gcr.io/distroless/static:nonroot@" "gcr.io/distroless/static:debug@"
expect_fail "base images: goreleaser-kos with a tag other than nonroot" "$w" "must be gcr.io/distroless/static:nonroot@sha256"
w=$(fresh)
strip_digest "$w/hack/base-images/Dockerfile" "gcr.io/distroless/static:nonroot"
expect_fail "base images: goreleaser-kos as a tag" "$w" "not pinned by digest"
w=$(fresh)
subst "$w/hack/base-images/Dockerfile" " AS ko-git" " AS other"
expect_fail "base images: a stage is missing" "$w" "no 'FROM ... AS ko-git'"
w=$(fresh)
subst "$w/hack/base-images/Dockerfile" "cgr.dev/chainguard/static:latest@" "docker.io/library/busybox:latest@"
expect_fail "base images: ko-default from another image" "$w" "want cgr.dev/chainguard/static@sha256"
w=$(fresh)
rm "$w/hack/base-images/Dockerfile"
expect_fail "base images: source missing" "$w" "hack/base-images/Dockerfile is missing"
# A Dependabot-style change of the source alone passes: no other file holds the digest.
w=$(fresh)
flip_digest "$w/hack/base-images/Dockerfile" "gcr.io/distroless/static:nonroot"
flip_digest "$w/hack/base-images/Dockerfile" "cgr.dev/chainguard/static:latest"
flip_digest "$w/hack/base-images/Dockerfile" "cgr.dev/chainguard/git:latest"
run "$w"
rc=$?
check "base images: a new digest in the source alone passes" 0 "$rc"
w=$(fresh)
echo "defaultBaseImage: cgr.dev/chainguard/static@sha256:$(printf 'a%.0s' {1..64})" >"$w/.ko.yaml"
expect_fail ".ko.yaml: a second copy" "$w" ".ko.yaml exists"
w=$(fresh)
subst "$w/.goreleaser.yaml" '{{ .Env.KOINON_KOS_BASE_IMAGE }}' 'gcr.io/distroless/static:nonroot@sha256:'"$(printf 'a%.0s' {1..64})"
expect_fail ".goreleaser.yaml: a digest copy" "$w" "must be '{{ .Env.KOINON_KOS_BASE_IMAGE }}'"
w=$(fresh)
grep -v '^[[:space:]]*base_image:' "$w/.goreleaser.yaml" >"$w/gr.new" && mv "$w/gr.new" "$w/.goreleaser.yaml"
expect_fail ".goreleaser.yaml: no base_image" "$w" "no kos base_image"
w=$(fresh)
printf '#!/usr/bin/env bash\nko build --bare ./cmd/x\n' >"$w/hack/sub/build.sh"
expect_fail "ko build without ko_base_setup" "$w" "runs 'ko build' without ko_base_setup"

# uv (#1932): the e2e client layer's wheels and RUN step against UV_VERSION and UV_SHA256_*.
uvsum=$(sed -n 's/^UV_SHA256_AMD64=//p' "$repo/hack/versions.env")
uvver=$(sed -n 's/^UV_VERSION=//p' "$repo/hack/versions.env")
w=$(fresh)
subst "$w/hack/versions.env" "UV_SHA256_AMD64=$uvsum" "UV_SHA256_AMD64=${uvsum%?}$([[ ${uvsum: -1} == 0 ]] && echo 1 || echo 0)"
expect_fail "uv: x86_64 wheel sha256 drift" "$w" "the x86_64 uv wheel is"
w=$(fresh)
subst "$w/hack/versions.env" "UV_VERSION=$uvver" "UV_VERSION=0.0.1"
expect_fail "uv: version drift" "$w" "has UV_VERSION=0.0.1"
w=$(fresh)
subst "$w/test/e2e/kind/clients/Dockerfile" "\"uv $uvver \"" "\"uv 0.0.1 \""
expect_fail "uv: RUN step version drift" "$w" "uv version '0.0.1' in its RUN step"
w=$(fresh)
subst "$w/test/e2e/kind/clients/Dockerfile" "'uv-$uvver.data/scripts/uv'" "'*/scripts/uv'"
subst "$w/test/e2e/kind/clients/Dockerfile" "\"uv $uvver \"*" "\"uv \"*"
expect_fail "uv: no version in the RUN step" "$w" "no uv version in its RUN step"
uvsum_arm=$(sed -n 's/^UV_SHA256_ARM64=//p' "$repo/hack/versions.env")
w=$(fresh)
subst "$w/test/e2e/kind/clients/Dockerfile" "sha256:$uvsum_arm" "sha256:${uvsum_arm%?}$([[ ${uvsum_arm: -1} == 0 ]] && echo 1 || echo 0)"
expect_fail "uv: aarch64 Dockerfile sha256 drift" "$w" "the aarch64 uv wheel is"
w=$(fresh)
subst "$w/test/e2e/kind/clients/Dockerfile" "ADD --checksum=sha256:$uvsum_arm \\" "ADD \\"
expect_fail "uv: wheel line with no checksum line" "$w" "the aarch64 uv wheel is 'none'"
w=$(fresh) # a checksum pairs only with the wheel of its own ADD instruction: an unrelated ADD before it does not count
subst "$w/test/e2e/kind/clients/Dockerfile" "ADD --checksum=sha256:$uvsum_arm \\" "ADD --checksum=sha256:$uvsum_arm https://files.example.invalid/other.tar.gz /tmp/other.tar.gz
ADD \\"
expect_fail "uv: an unrelated ADD checksum before the wheel's own ADD" "$w" "the aarch64 uv wheel is 'none'"
w=$(fresh) # comment lines are not read: a commented-out wheel or version is no pin
subst "$w/test/e2e/kind/clients/Dockerfile" "FROM \${OVERLAY} AS clients-amd64" "# was ADD --checksum=sha256:$(printf '%064d' 9) \\
#   https://files.example.invalid/p/uv-0.12.0-py3-none-musllinux_1_1_x86_64.whl, \"uv 0.12.0 \" and 'uv-0.12.0.data/scripts/uv'
FROM \${OVERLAY} AS clients-amd64"
subst "$w/test/e2e/kind/clients/Dockerfile" "RUN unzip" "  # \"uv 0.12.0 \" before the re-pin
RUN unzip"
rc=0
run "$w" || rc=$?
check "uv: comment lines with another wheel and version pass" 0 "$rc"
w=$(fresh) # the RUN step's version comes from the RUN instruction, not from an ADD
subst "$w/test/e2e/kind/clients/Dockerfile" "'uv-$uvver.data/scripts/uv'" "'*/scripts/uv'"
subst "$w/test/e2e/kind/clients/Dockerfile" "\"uv $uvver \"*" "\"uv \"*"
subst "$w/test/e2e/kind/clients/Dockerfile" "x86_64.whl /tmp/uv.whl" "x86_64.whl /tmp/uv-$uvver.data"
expect_fail "uv: a version in an ADD is not the RUN step's" "$w" "no uv version in its RUN step"
w=$(fresh)
rm "$w/test/e2e/kind/clients/Dockerfile"
expect_fail "uv: client layer missing" "$w" "holds the uv pin"

# dep-age-check fails (no network needed) for a *_VERSION with no tool_repo entry
w=$(mktemp -d "$tmp/dep.XXXXXX") || exit 1
mkdir -p "$w/hack"
cp "$repo/hack/dep-age-check.sh" "$w/hack/"
(
	cd "$w" || exit 1
	git init -q -b main . && git config user.name t && git config user.email t@example.invalid
	echo base >README.txt && git add -A && git commit -q -m base
	printf 'NEWTOOL_VERSION=1.0.0\n' >hack/versions.env && git add -A && git commit -q -m add
)
rc=0
case $VERSIONS_CHECK_FORM in
bash) (cd "$w" && hack/dep-age-check.sh HEAD~1 >"$w/out" 2>&1) || rc=$? ;;
go) (cd "$w" && "$VERSIONS_CHECK_BIN/depcheck" age HEAD~1 >"$w/out" 2>&1) || rc=$? ;;
esac
check "dep-age-check: an unknown tool fails" 1 "$rc"
grep -q 'NEWTOOL' "$w/out" || { echo "FAIL dep-age output lacks NEWTOOL"; cat "$w/out"; fail=1; }

[[ $fail -eq 0 ]] && echo "versions-check tests passed"
exit "$fail"

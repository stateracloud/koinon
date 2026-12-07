#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The Go test run of CI runs its parallel suites with Ginkgo -p (old issue 222). Fails when a listed suite is
# not a Ginkgo suite, when one starts Postgres outside a BeforeSuite (the container would then be shared or
# missing in the other processes), or when one binds a fixed local port; then checks how a run behaves.
#
# Parity (ADR 0118, group port #1687): the run checks go against the bash form (hack/go-test.sh) and the Go
# form (`gates go-test`, hack/cmd/gates). Each run logs its exit code (and the stdout of --list and
# --goflags); the two logs must agree. GO_TEST_FORMS="bash" or "go" runs one form only (no parity check
# then). A shim in front of `go` logs the commands a run starts, so the checks read what the run does, not
# the text of a script.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
form=-
fail() { echo "FAIL ($form): $*"; exit 1; }

# One EXIT trap removes every fixture dir and file this script makes. Each path is registered in
# fixtures right after its mktemp, so an early exit (set -u or a failed check) still removes it.
tmp=$(mktemp -d "${TMPDIR:-/tmp}/go-test-test.XXXXXX")
fixtures=("$tmp")
cleanup_fixtures() {
	local p
	for p in "${fixtures[@]}"; do
		[[ -n $p ]] && rm -rf -- "$p"
	done
	return 0
}
trap cleanup_fixtures EXIT

# Offline: no machine-wide slot shared with other runs, no real Docker ping.
KOINON_GO_SLOTS_DIR=$tmp/slots
export KOINON_GO_SLOTS_DIR KOINON_DOCKER=koinon-no-such-docker

read -ra forms <<<"${GO_TEST_FORMS:-bash go}"
go build -o "$tmp/gates" ./hack/cmd/gates

# The go shim: with GO_SHIM_LOG set, logs each go command line, and wraps the testverdict binary a run
# builds so that its arguments are logged too ("testverdict <args>").
real_go=$(command -v go)
mkdir -p "$tmp/shim"
cat >"$tmp/shim/go" <<EOF
#!/usr/bin/env bash
[[ -z \${GO_SHIM_LOG:-} ]] && exec $(printf %q "$real_go") "\$@"
printf '%s\n' "\$*" >>"\$GO_SHIM_LOG"
if [[ \$1 == build && \$2 == -o && \${4:-} == ./hack/testverdict ]]; then
	$(printf %q "$real_go") build -o "\$3.real" ./hack/testverdict || exit
	printf '#!/usr/bin/env bash\nprintf "testverdict %%s\\\\n" "\$*" >>%q\nexec %q "\$@"\n' "\$GO_SHIM_LOG" "\$3.real" >"\$3"
	chmod +x "\$3"
	exit 0
fi
exec $(printf %q "$real_go") "\$@"
EOF
chmod +x "$tmp/shim/go"
export PATH="$tmp/shim:$PATH"

# gt ARG...: a run in the form under test; logs the exit code for the parity check. CASE names the call
# in the log when its arguments hold a path of this run.
gt() {
	local rc=0
	case $form in
	bash) hack/go-test.sh "$@" || rc=$? ;;
	go) "$tmp/gates" go-test "$@" || rc=$? ;;
	esac
	echo "${CASE:-$*} rc=$rc" >>"$tmp/parity.$form"
	return "$rc"
}
# newdir: a new fixture directory under $tmp, printed.
newdir() { mktemp -d "$tmp/d.XXXXXX"; }
# fixture VAR NAME FILE BODY: a test package in the module (the run takes module packages only); VAR gets
# its ./path. Not in a subshell, so the EXIT trap knows the directory.
fixture() {
	local fx
	fx=$(mktemp -d "$root/internal/zz$2fixture.XXXXXX")
	fixtures+=("$fx")
	printf '%b' "$4" >"$fx/$3"
	printf -v "$1" '%s' "./${fx#"$root"/}"
}

# --- Checks of the suites and the workflow (once) ---------------------------------------------------------
suites=$("$tmp/gates" go-test --list)
[[ -n $suites ]] || fail "go-test --list lists no parallel suites"
[[ $suites == "$(hack/go-test.sh --list)" ]] || fail "hack/go-test.sh and gates go-test list different parallel suites"
for s in $suites; do
	[[ -d $s ]] || fail "$s is not a directory"
	grep -lq 'RunSpecs(' "$s"/*_suite_test.go || fail "$s has no Ginkgo suite"
	# A fixed port makes two processes of one suite collide.
	if grep -nE 'net\.Listen\("tcp", *"[^"]*:[1-9][0-9]*"|ListenAndServe\("[^"]*:[1-9][0-9]*"' "$s"/*_test.go; then
		fail "$s binds a fixed port; use :0 so parallel processes do not collide"
	fi
	# Package-level Postgres start (outside any node) would run once per process at init, before Ginkgo.
	if grep -nE '^(var|func init).*pgtest\.' "$s"/*_test.go; then
		fail "$s starts Postgres at package level; do it in BeforeSuite"
	fi
done
echo "ok: $(echo "$suites" | tr '\n' ' ')"

# #171: Ryuk stays on in CI.
! grep -q 'TESTCONTAINERS_RYUK_DISABLED' .github/workflows/ci.yml || fail "Ryuk must stay on (#171)"
# Per-spec reports (old issue 221): CI uploads them even when tests fail.
wf=.github/workflows/ci.yml
for job in go-test go-race-serial go-race-parallel; do
	body=$(sed -n "/^  $job:\$/,/^  [a-z-]*:\$/p" "$wf")
	grep -q 'upload-artifact@' <<<"$body" || fail "$job does not upload its reports"
	grep -q 'if: always()' <<<"$body" || fail "$job uploads reports only on success (needs if: always())"
done
grep -q 'ginkgo -race.*--junit-report' "$wf" || fail "go-race does not use ginkgo for its per-spec report"
# Issue 44: the race detector covers the concurrent packages, and the parallel ones run with -p only when
# the run lists them as parallel suites.
race=$(sed -n '/^  go-race-serial:$/,/^  go:$/p' "$wf")
for pkg in internal/reconciler internal/ledger internal/agentd internal/durable hack/cmd/gates; do
	grep -q "ginkgo -race.* ./$pkg/" <<<"$race" || fail "go-race does not run ./$pkg under -race"
done
for pkg in agentd durable; do
	grep -q "ginkgo -race -p .*./internal/$pkg/" <<<"$race" || fail "go-race runs $pkg without -p"
	grep -qx "./internal/$pkg" <<<"$suites" || fail "go-race runs $pkg with -p but go-test --list does not list it"
done
grep -c -- 'ginkgo -race.* --keep-going ' <<<"$race" | grep -qx 2 || fail "a go-race ginkgo step lacks --keep-going (a failing first suite skips the second)"
echo "ok: reports uploaded; go-race covers reconciler, ledger, agentd, durable and the gates tool"

# testverdict on its own: a missing report is NOT RUN; a plain RequireT test in a -parallel suite fails the
# verdict and says how to fix it (#106).
d=$(newdir)
if out=$(go run ./hack/testverdict -reports "$d" ./internal/runoutcome 2>&1); then
	fail "testverdict passed a suite that left no report"
fi
grep -q 'NOT RUN' <<<"$out" || { echo "$out"; fail "testverdict does not report a suite without a report as NOT RUN"; }
pf=$(newdir)
printf '// SPDX-License-Identifier: Apache-2.0\npackage zzparallel\n\nimport "testing"\n\nfunc needHelm(t *testing.T) { testenv.RequireT(t, testenv.Helm) }\n\nfunc TestNeedsHelm(t *testing.T) { needHelm(t) }\n' >"$pf/x_test.go"
rc=0
out=$(go run ./hack/testverdict -reports "$(newdir)" -parallel "$pf" "$pf" 2>&1) || rc=$?
[[ $rc != 0 ]] || { echo "$out"; fail "testverdict passed a plain RequireT test in a -parallel suite"; }
grep -q 'TestNeedsHelm' <<<"$out" || { echo "$out"; fail "the verdict does not name the plain RequireT test"; }
grep -q 'take the package off PARALLEL_SUITES' <<<"$out" || { echo "$out"; fail "the verdict does not say how to fix it"; }
echo "ok: testverdict: a missing report is NOT RUN, a plain RequireT test in a -parallel suite fails"

# make test-go-suite SUITE=<name> (old issue 512): one of --list, nothing free-form. The refusals do not
# start any test, so they run anywhere.
for bad in "" ./internal/nope "./internal/agentd ./internal/api" "../etc"; do
	rc=0
	SUITE="$bad" make -s test-go-suite SUITE="$bad" >/dev/null 2>&1 || rc=$?
	# make reports a failed recipe as 2, which is also the usage code here.
	[[ $rc == 2 ]] || fail "make test-go-suite SUITE='$bad' must exit 2, got $rc"
done
echo "ok: test-go-suite refuses a suite that go-test --list does not name"

# Fixtures of the runs below (packages in the module, removed by the EXIT trap).
envbody='// SPDX-License-Identifier: Apache-2.0\npackage zzenv\n\nimport (\n\t"os"\n\t"path/filepath"\n\t"testing"\n)\n\nfunc TestEnv(t *testing.T) {\n\t_, ryuk := os.LookupEnv("TESTCONTAINERS_RYUK_DISABLED")\n\tdir, _ := os.Getwd()\n\tout := os.Getenv("TESTCONTAINERS_SESSION_ID") + " ryuk-disabled=" + map[bool]string{true: "set", false: "unset"}[ryuk] + "\\n"\n\tif err := os.WriteFile(filepath.Join(os.Getenv("ZZ_ENV_OUT"), filepath.Base(dir)), []byte(out), 0o600); err != nil {\n\t\tt.Fatal(err)\n\t}\n}\n'
env_a='' env_b='' specs='' failing='' empty='' pending=''
fixture env_a enva env_test.go "$envbody"
fixture env_b envb env_test.go "$envbody"
fixture specs specs specs_suite_test.go '// SPDX-License-Identifier: Apache-2.0\npackage zzspecs\n\nimport (\n\t"testing"\n\n\t"github.com/onsi/ginkgo/v2"\n)\n\nfunc TestSpecs(t *testing.T) { ginkgo.RunSpecs(t, "specs") }\n\nvar _ = ginkgo.It("one", func() {})\n\nvar _ = ginkgo.It("two", func() {})\n'
fixture failing fail fail_test.go '// SPDX-License-Identifier: Apache-2.0\npackage zzfail\n\nimport "testing"\n\nfunc TestFails(t *testing.T) { t.Fatal("deliberate") }\n'
fixture empty empty empty_suite_test.go '// SPDX-License-Identifier: Apache-2.0\npackage zzempty\n\nimport (\n\t"testing"\n\n\t"github.com/onsi/ginkgo/v2"\n)\n\nfunc TestEmpty(t *testing.T) { ginkgo.RunSpecs(t, "empty") }\n'
fixture pending pending pending_suite_test.go '// SPDX-License-Identifier: Apache-2.0\npackage zzpending\n\nimport (\n\t"testing"\n\n\t"github.com/onsi/ginkgo/v2"\n)\n\nfunc TestPending(t *testing.T) { ginkgo.RunSpecs(t, "pending") }\n\nvar _ = ginkgo.PIt("is pending", func() {})\n'

# --- Checks of a run, for each form ----------------------------------------------------------------------
checks() {
	local rc out d log

	# --list and --goflags print the same in both forms.
	echo "--list out=$(gt --list | tr '\n' ' ')" >>"$tmp/parity.$form"
	# #576: the testing tag joins the tags GOFLAGS already has (Go keeps only the last -tags), once.
	check_goflags() {
		local got
		got=$(GOFLAGS="$1" gt --goflags)
		echo "--goflags GOFLAGS=$1 out=$got" >>"$tmp/parity.$form"
		[[ $got == "$2" ]] || fail "GOFLAGS='$1' became '$got', want '$2'"
	}
	check_goflags "" "-tags=testing"
	check_goflags "-race" "-race -tags=testing"
	check_goflags "-tags=foo" "-tags=testing,foo"
	check_goflags "-tags=testing" "-tags=testing"
	check_goflags "-mod=mod --tags=a,b -race" "-mod=mod -race -tags=testing,a,b"
	check_goflags "'-tags=a'" "-tags=testing,a"
	echo "ok ($form): GOFLAGS gets the testing tag"

	# Behaviour check, opt-in because it runs the suites (needs Docker): a Ginkgo suite outside the
	# parallel list must leave a report with more than one testcase.
	if [[ ${GO_TEST_TEST_RUN:-} == 1 ]]; then
		d=$(newdir)
		CASE="full run" REPORT_DIR=$d gt >/dev/null 2>&1 || true
		local f
		f=$(find "$d" -name '*reconciler*_junit.xml' | head -1)
		[[ -n $f && $(grep -c '<testcase' "$f") -gt 1 ]] || fail "reconciler report has no per-spec testcases"
		echo "ok ($form): serial Ginkgo suite report has per-spec testcases"
	fi

	# old issue 507: a Ginkgo suite where no spec ran is not a pass. ./internal/runoutcome (a parallel suite)
	# has Postgres specs only, so without Docker every one of them skips through testenv.Require. A dead
	# DOCKER_HOST does not simulate that (testcontainers falls back to the default socket),
	# KOINON_TESTENV_UNAVAILABLE does. The shim log shows how the run started ginkgo -p and the verdict.
	d=$(newdir)
	log=$tmp/go-$form-parallel.log
	rc=0
	out=$(GO_SHIM_LOG=$log KOINON_TESTENV_UNAVAILABLE=docker REPORT_DIR=$d gt ./internal/runoutcome 2>&1) || rc=$?
	[[ $rc == 3 ]] || { echo "$out" | tail -20; fail "a suite that skips for a missing expected requirement must exit 3 (incomplete), got $rc"; }
	grep -q 'SKIPPED, NOT PASSED' <<<"$out" || { echo "$out" | tail -20; fail "a suite skipped for a missing requirement is not reported as SKIPPED, NOT PASSED"; }
	[[ -s $d/internal_runoutcome_junit.xml && -s $d/internal_runoutcome_report.json ]] || fail "ginkgo -p wrote no JUnit and JSON report: $(/bin/ls "$d")"
	local procs=-p
	[[ $(uname -s) != Darwin ]] || procs=--procs=4
	grep -qE -- "^tool ginkgo $procs --timeout=1h --junit-report=junit.xml .*--fail-on-empty .*\./internal/runoutcome$" "$log" || { cat "$log"; fail "ginkgo -p was not started with $procs, the 1h budget, the reports and --fail-on-empty"; }
	grep -qE -- '^testverdict -reports .* -name go-test -expect docker,git,helm .*-parallel \./internal/runoutcome \./internal/runoutcome$' "$log" || { cat "$log"; fail "the verdict did not get the parallel suite as -parallel"; }
	echo "ok ($form): a skipped parallel suite is SKIPPED (exit 3), ginkgo -p reports per suite, the verdict knows it ran under -p"
	d=$(newdir)
	if KOINON_REQUIRE=docker KOINON_TESTENV_UNAVAILABLE=docker REPORT_DIR=$d CASE="require docker" gt ./internal/runoutcome >/dev/null 2>&1; then
		fail "KOINON_REQUIRE=docker must fail a suite whose Docker is missing"
	fi
	echo "ok ($form): KOINON_REQUIRE fails a skipped suite"

	# A package argument go list rejects must fail the run, not leave an empty run that exits 0, and
	# KOINON_RC_FILE carries the exit status past make.
	local rc_file
	rc_file=$(mktemp "$tmp/rc.XXXXXX")
	if KOINON_RC_FILE=$rc_file REPORT_DIR=$(newdir) gt ./internal/no-such-package >/dev/null 2>&1; then
		fail "a package that go list rejects passed"
	fi
	[[ $(<"$rc_file") == 1 ]] || fail "KOINON_RC_FILE must hold the exit status (1 for a bad package), has '$(<"$rc_file")'"
	echo "ok ($form): a failing go list fails the run; KOINON_RC_FILE carries the exit status"

	# A plain test that skips through testenv.RequireT is seen through go test's events: the chart contract
	# test (a plain test in the chartsmoke suite's package) without helm makes the run incomplete, even
	# though the suite's own specs skip for the opt-in envtest.
	rc=0
	out=$(unset KUBEBUILDER_ASSETS && HELM=koinon-no-such-helm REPORT_DIR="$(newdir)" CASE="chartsmoke no helm" gt ./test/chartsmoke 2>&1) || rc=$?
	[[ $rc == 3 ]] || { echo "$out" | tail -20; fail "chart contract test without helm: exit $rc, want 3 (incomplete)"; }
	grep -q 'INCOMPLETE (missing helm)' <<<"$out" || { echo "$out" | tail -20; fail "the verdict does not name helm"; }
	echo "ok ($form): a plain test skipped for an expected requirement makes the run incomplete"

	# old issue 512: a plain test that fails must fail the run and be named, even though the Ginkgo verdict
	# over the same run says "ok ... 0 failed".
	rc=0
	out=$(REPORT_DIR=$(newdir) CASE="failing plain" gt "$failing" 2>&1) || rc=$?
	[[ $rc == 1 ]] || { echo "$out" | tail -20; fail "a failing plain test must exit 1, got $rc"; }
	grep -q 'failing part(s): plain packages (exit 1)' <<<"$out" || { echo "$out" | tail -20; fail "the failing part is not named"; }
	grep -q 'go-test verdict: FAILED' <<<"$out" || { echo "$out" | tail -20; fail "the verdict line must say FAILED for a failed plain test, not ok"; }
	echo "ok ($form): a failing plain test fails the run, names the part and fails the verdict"

	# One run of plain packages and a serial Ginkgo suite: one testcontainers session for every test process
	# (#171) and Ryuk left on; per-spec JUnit rows for the serial suite (old issue 221) through go test with
	# -ginkgo.junit-report, which keeps package parallelism; -count=1 and the per-package timeout.
	d=$(newdir)
	local envout
	envout=$(newdir)
	log=$tmp/go-$form-serial.log
	rc=0
	out=$(unset TESTCONTAINERS_SESSION_ID TESTCONTAINERS_RYUK_DISABLED && GO_SHIM_LOG=$log ZZ_ENV_OUT=$envout \
		KOINON_PGTEST_DSN=postgres://koinon-unused REPORT_DIR=$d CASE="session and reports" gt "$env_a" "$env_b" "$specs" 2>&1) || rc=$?
	[[ $rc == 0 ]] || { echo "$out" | tail -20; fail "the run of the env and specs fixtures must pass, got $rc"; }
	local sa sb
	sa=$(<"$envout/$(basename "$env_a")")
	sb=$(<"$envout/$(basename "$env_b")")
	[[ $sa =~ ^koinon-[0-9]+-[0-9]+-[0-9]+\ ryuk-disabled=unset$ ]] || fail "a test process saw '$sa', want one koinon- session and Ryuk on"
	[[ $sa == "$sb" ]] || fail "two test processes of one run saw two sessions: '$sa' and '$sb'"
	local n
	n=${specs#./}
	n=${n//\//_}
	[[ -s $d/go-test.xml && -s $d/go-test.gotest.jsonl && -s $d/ginkgo-rest.gotest.jsonl && -s $d/${n}_report.json ]] || fail "reports missing: $(/bin/ls "$d")"
	[[ $(grep -c '<testcase' "$d/${n}_junit.xml") == 2 ]] || fail "the serial suite's JUnit report has no row per spec"
	grep -qE -- "^tool gotestsum --jsonfile [^ ]+/ginkgo-rest.gotest.jsonl --format standard-quiet -- -count=1 -timeout 20m $specs -args -ginkgo.junit-report=junit.xml -ginkgo.json-report=report.json -ginkgo.fail-on-empty$" "$log" || { cat "$log"; fail "the serial suite did not run through go test with -count=1, the timeout and the Ginkgo reports"; }
	grep -qE -- "^tool gotestsum --junitfile [^ ]+/go-test.xml --jsonfile [^ ]+/go-test.gotest.jsonl --format pkgname -- -count=1 -timeout 20m $env_a $env_b$" "$log" || { cat "$log"; fail "the plain packages did not run with -count=1 and the timeout"; }
	! grep -qE -- '--procs=1|^tool ginkgo' "$log" || { cat "$log"; fail "a serial suite ran through ginkgo (loses package parallelism)"; }
	echo "ok ($form): one session per run with Ryuk on; per-spec rows for serial suites; -count=1 and timeouts"

	# No test result reuse (#682): a second run of a plain package runs it again, locally and in CI.
	d=$(newdir)
	# second_run [CI]: the output of the second of two runs of ./internal/money, CI unset or set to $1.
	second_run() (
		unset CI
		[[ -z ${1:-} ]] || export CI=$1
		REPORT_DIR="$d" CASE="money $*" gt ./internal/money >/dev/null 2>&1 || { echo "FAIL ($form): ./internal/money failed ($*)" >&2; return 1; }
		REPORT_DIR="$d" CASE="money again $*" gt ./internal/money 2>&1
	)
	out=$(second_run) || exit 1
	! grep -q '(cached)' <<<"$out" || { echo "$out"; fail "a local run (CI unset) reused a result (needs -count=1)"; }
	out=$(second_run true) || exit 1
	! grep -q '(cached)' <<<"$out" || { echo "$out"; fail "a CI run reused a result (needs -count=1)"; }
	echo "ok ($form): plain packages run with -count=1, locally and in CI"

	# A serial Ginkgo suite runs with -ginkgo.fail-on-empty: a suite with no specs, or whose only spec is
	# pending ("Ran 0 of 1 Specs"), fails the run.
	for fx in "$empty" "$pending"; do
		rc=0
		out=$(unset CI && REPORT_DIR="$(newdir)" KOINON_PGTEST_DSN=postgres://koinon-unused CASE="${fx%%fixture*}" gt "$fx" 2>&1) || rc=$?
		[[ $rc == 1 ]] || { echo "$out" | tail -20; fail "a Ginkgo suite where no spec ran ($fx) must exit 1, got $rc"; }
		[[ $out == *"serial Ginkgo suites (exit"* ]] || { echo "$out" | tail -20; fail "$fx must fail in the serial Ginkgo part"; }
	done
	echo "ok ($form): a Ginkgo suite with no specs, or no spec run, fails the run"
}

for form in "${forms[@]}"; do
	: >"$tmp/parity.$form"
	checks
done
form=-

# Parity: both forms gave the same exit code (and output) on every call.
if [[ -e $tmp/parity.bash && -e $tmp/parity.go ]]; then
	if ! diff "$tmp/parity.bash" "$tmp/parity.go" >"$tmp/parity.diff"; then
		cat "$tmp/parity.diff"
		fail "the bash and the Go form differ (< bash, > go)"
	fi
	echo "ok: bash and Go agree on $(wc -l <"$tmp/parity.go" | tr -d ' ') calls"
fi

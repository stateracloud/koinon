#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck disable=SC2016 # stub bodies are written with single quotes on purpose
# Offline test of the host guards of a go-test run (issue 551): caffeinate on a Mac and not elsewhere,
# the Docker ping and clock check, host-slept detection from `pmset -g log`, the slot lock, and their
# wiring in a run. Stubs stand in for uname, pmset, docker and caffeinate; no Docker is needed.
#
# Parity (ADR 0118, group port #1687): every check runs against the bash form (the functions of
# hack/go-test-host.sh, and hack/go-test.sh) and the Go form (`gates go-test-host <guard>` and `gates
# go-test`, hack/cmd/gates). Each call logs its exit code (and its stdout, but for keep-awake's pid);
# the two logs must agree. GO_TEST_FORMS="bash" or "go" runs one form only (no parity check then).
# The takeover race needs a kill override inside the bash function, so it runs against bash only; the
# Go spec "puts back a slot another waiter took over" covers the Go form.
#
# The runs (gt) of each form work in a copy of the module, $top/<form>/repo (the tracked and the
# untracked, not ignored files): a run writes reports into a package directory and the fixture is a
# package, so nothing of this test goes into the checkout itself.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail
cd "$(dirname "$0")/.."
root=$PWD
top=$(mktemp -d "${TMPDIR:-/tmp}/go-test-host-test.XXXXXX")
tmp=$top # each form works in $top/<form> (set in its subshell)
bg=()
fixtures=("$top")
cleanup() {
	for p in ${bg[@]+"${bg[@]}"}; do kill "$p" 2>/dev/null || true; done
	for p in "${fixtures[@]}"; do rm -rf -- "$p"; done
}
trap cleanup EXIT
fail() { echo "FAIL ($form): $*"; exit 1; }
form=-

read -ra forms <<<"${GO_TEST_FORMS:-bash go}"
gates=$top/gates
go build -o "$gates" ./hack/cmd/gates

# shellcheck source=hack/go-test-host.sh
source hack/go-test-host.sh
stub() { printf '#!/usr/bin/env bash\n%s\n' "$2" >"$bin/$1"; chmod +x "$bin/$1"; }

# guard FN ARG...: one host guard in the form under test. Prints its stdout, returns its exit code and
# logs both for the parity check.
guard() {
	local fn=$1 rc=0 out
	shift
	if [[ $form == bash ]]; then
		out=$(
			case $fn in
			keep-awake) host_caffeinate_pid= && host_keep_awake "$1" && echo "$host_caffeinate_pid" ;;
			docker-preflight) host_docker_preflight ;;
			iso-epoch) host_iso_epoch "$1" ;;
			slept-between) host_slept_between "$1" "$2" ;;
			acquire-slot) host_slot_dir= && host_acquire_slot && host_release_slot ;;
			esac
		) || rc=$?
	else
		out=$("$gates" go-test-host "$fn" "$@") || rc=$?
	fi
	# The paths of each form are under $top/<form>: log them without it.
	local args="$*"
	args=${args//"$tmp"/TMP}
	if [[ $fn == keep-awake ]]; then
		echo "$fn $args rc=$rc pid=${out:+set}" >>"$top/parity.$form"
	else
		echo "$fn $args rc=$rc out=$out" >>"$top/parity.$form"
	fi
	[[ -z $out ]] || echo "$out"
	return "$rc"
}

# gt ARG...: a go-test run in the form under test, in the form's copy of the module; logs the exit code
# for the parity check.
gt() {
	local rc=0
	case $form in
	bash) (cd "$repo" && hack/go-test.sh "$@") || rc=$? ;;
	go) (cd "$repo" && "$gates" go-test "$@") || rc=$? ;;
	esac
	local args="$*"
	args=${args//"${fxpkg:-no-fixture}"/FIXTURE}
	echo "go-test $args rc=$rc" >>"$top/parity.$form"
	return "$rc"
}

# make_repo: the form's copy of the module in $repo, with a Ginkgo suite of one spec for the runs that must
# take a slot (its ./path in $fxpkg). One per form: a serial suite run writes its reports into the package
# directory, so two forms running at once must not share it.
make_repo() {
	repo=$tmp/repo
	mkdir -p "$repo"
	git -C "$root" ls-files -z --cached --others --exclude-standard |
		while IFS= read -r -d '' f; do [[ -e $root/$f || -L $root/$f ]] && printf '%s\0' "$f"; done |
		tar -C "$root" --null -T - -cf - | tar -C "$repo" -xf -
	mkdir -p "$repo/internal/zzhostfixture"
	printf '// SPDX-License-Identifier: Apache-2.0\npackage zzhost\n\nimport (\n\t"testing"\n\n\t"github.com/onsi/ginkgo/v2"\n)\n\nfunc TestHost(t *testing.T) { ginkgo.RunSpecs(t, "host") }\n\nvar _ = ginkgo.It("runs", func() {})\n' >"$repo/internal/zzhostfixture/host_suite_test.go"
	fxpkg=./internal/zzhostfixture
}

# make_stubs: the stubs of one form, in $bin; the files they write are under that form's $tmp.
make_stubs() {
	bin=$tmp/bin
	mkdir -p "$bin"
	stub uname-mac 'echo Darwin'
	stub uname-linux 'echo Linux'
	stub caffeinate 'echo "$*" >"'"$tmp"'/caff.args"; exec sleep 30'
	stub caffeinate-quick 'echo "$*" >"'"$tmp"'/caff-run.args"'
	stub pmset-ac 'case "$1 $2" in "-g batt") echo "Now drawing from AC Power";; esac'
	stub pmset-batt 'case "$1 $2" in "-g batt") echo "Now drawing from Battery Power";; esac'
	# The skewed clock is 10 s behind at the time of the call, not at the start of this test: the test runs
	# for a minute or more, and a fixed stamp would drift past any limit.
	skew_now='t=$(date -u -d "10 seconds ago" +%Y-%m-%dT%H:%M:%S.123456789Z 2>/dev/null || date -u -v-10S +%Y-%m-%dT%H:%M:%S.123456789Z)'
	stub docker-ok 'date -u +%Y-%m-%dT%H:%M:%S.123456789Z'
	stub docker-skew "$skew_now; echo \"\$t\""
	stub docker-off 'echo "Cannot connect to the Docker daemon" >&2; exit 1'
	stub docker-hang 'exec sleep 30'
	stub docker-slow 'case $1 in version) sleep 2;; info) date -u +%Y-%m-%dT%H:%M:%S.123456789Z;; esac'
	stub docker-slow-info 'case $1 in version) ;; info) exec sleep 30;; esac'
	stub docker-skew-split "case \$1 in version) ;; info) $skew_now; echo \"\$t\";; esac"
	stub docker-slow-stamp 'case $1 in version) ;; info) t=$(date -u +%Y-%m-%dT%H:%M:%S.123456789Z); sleep 3; echo "$t";; esac'
	stub pmset-log 'cat <<LOG
2026-11-11 09:40:00 +0100 Sleep               	Entering Sleep state due to Idle Sleep
2026-11-11 09:46:48 +0100 Wake                	DarkWake to FullWake
2026-11-11 09:47:18 +0100 Sleep               	Entering DarkWake state due to Notification
2026-11-11 12:36:30 +0100 Wake                	DarkWake to FullWake
2026-11-11 12:40:00 +0100 Assertions          	PID 1(caffeinate) Created
LOG'
	# A Sleep now and one second ago: one of them is inside the window of a run that ends now, even when the
	# second changes between the end of the window and the pmset call.
	stub pmset-slept 'case "$1 $2" in "-g batt") ;; *) for o in 0 1; do echo "$(date -d "-$o seconds" "+%Y-%m-%d %H:%M:%S" 2>/dev/null || date -v-"$o"S "+%Y-%m-%d %H:%M:%S") +0000 Sleep Entering Sleep"; done;; esac'
	stub pmset-old 'case "$1 $2" in "-g batt") ;; *) echo "2000-01-01 00:00:00 +0000 Sleep Entering Sleep";; esac'
	# A Sleep at the time written to sleep-at, if any.
	stub pmset-at 'case "$1 $2" in "-g batt") ;; *) [[ ! -s "'"$tmp"'/sleep-at" ]] || echo "$(<"'"$tmp"'/sleep-at") +0000 Sleep Entering Sleep";; esac'
}

# live: a process that lives until it is killed; its pid in $live.
start_live() {
	exec 9< <(exec sleep 30)
	live=$!
	exec 9<&-
	bg+=("$live")
}

checks() {

	# caffeinate: held with -i -s -w <pid> on Darwin, never started on Linux.
	local pid
	pid=$(KOINON_UNAME=$bin/uname-linux KOINON_CAFFEINATE=$bin/caffeinate guard keep-awake $$)
	[[ -z $pid && ! -e $tmp/caff.args ]] || fail "caffeinate started on Linux"
	pid=$(KOINON_UNAME=$bin/uname-mac KOINON_CAFFEINATE=$bin/caffeinate KOINON_PMSET=$bin/pmset-ac guard keep-awake 4242)
	[[ -n $pid ]] || fail "caffeinate not started on Darwin"
	bg+=("$pid")
	for _ in 1 2 3 4 5 6 7 8 9 10; do [[ -e $tmp/caff.args ]] && break; sleep 0.2; done
	[[ $(<"$tmp/caff.args") == "-i -s -w 4242" ]] || fail "caffeinate args: $(<"$tmp/caff.args")"
	pid=$(KOINON_UNAME=$bin/uname-mac KOINON_CAFFEINATE=$bin/caffeinate KOINON_PMSET=$bin/pmset-batt guard keep-awake $$ 2>"$tmp/batt.err")
	bg+=("$pid")
	grep -q 'battery' "$tmp/batt.err" || fail "no battery warning"
	echo "ok ($form): caffeinate -i -s -w <pid> on macOS only, battery warning"

	# Docker ping and clock: a fresh clock passes, 10 s of skew and a hang stop the run with 3, an error is no problem.
	local rc out
	KOINON_DOCKER=$bin/docker-ok guard docker-preflight || fail "a matching clock must pass"
	rc=0
	out=$(KOINON_DOCKER=$bin/docker-skew guard docker-preflight 2>&1) || rc=$?
	{ [[ $rc == 3 ]] && grep -q 'orb restart' <<<"$out"; } || fail "10 s skew: rc=$rc out=$out"
	KOINON_CLOCK_SKEW=60 KOINON_DOCKER=$bin/docker-skew guard docker-preflight || fail "KOINON_CLOCK_SKEW=60 must allow 10 s"
	KOINON_DOCKER=$bin/docker-off guard docker-preflight || fail "a daemon that is off is a skip, not a stop"
	KOINON_DOCKER=$bin/no-such-docker guard docker-preflight || fail "no docker CLI is a skip, not a stop"
	rc=0
	out=$(KOINON_DOCKER_PING_SECONDS=1 KOINON_DOCKER=$bin/docker-hang guard docker-preflight 2>&1) || rc=$?
	{ [[ $rc == 3 ]] && grep -q 'Docker did not answer within' <<<"$out"; } || fail "hung docker: rc=$rc out=$out"
	# Issue 945: a daemon that is slow (2 s) but healthy passes under the default ping deadline; `info`
	# that never answers is a skip off a Mac and a stop on one; Mac drift still stops the run.
	KOINON_UNAME=$bin/uname-linux KOINON_DOCKER=$bin/docker-slow guard docker-preflight || fail "a slow healthy daemon must pass"
	out=$(KOINON_UNAME=$bin/uname-linux KOINON_DOCKER_CLOCK_SECONDS=1 KOINON_DOCKER=$bin/docker-slow-info guard docker-preflight 2>&1) || fail "slow info off a Mac must pass: $out"
	grep -q 'skipping the clock check' <<<"$out" || fail "no skip note for slow info: $out"
	rc=0
	out=$(KOINON_UNAME=$bin/uname-mac KOINON_DOCKER_CLOCK_SECONDS=1 KOINON_DOCKER=$bin/docker-slow-info guard docker-preflight 2>&1) || rc=$?
	{ [[ $rc == 3 ]] && grep -q 'Docker answers but gave no clock' <<<"$out"; } || fail "slow info on a Mac: rc=$rc out=$out"
	# A slow info that stamps its time at the start (3 s before it returns) is no drift. The skew rule has no
	# OS branch, so the Mac case alone (where the clock check matters) covers it.
	KOINON_UNAME=$bin/uname-mac KOINON_DOCKER=$bin/docker-slow-stamp guard docker-preflight || fail "slow info is not drift (Mac)"
	rc=0
	out=$(KOINON_UNAME=$bin/uname-mac KOINON_DOCKER=$bin/docker-skew-split guard docker-preflight 2>&1) || rc=$?
	{ [[ $rc == 3 ]] && grep -q 'orb restart' <<<"$out"; } || fail "Mac drift: rc=$rc out=$out"
	echo "ok ($form): docker preflight passes, stops on skew and on a hang, skips without a daemon"

	# An offset time parses to the same instant as the Z time.
	[[ $(guard iso-epoch 2026-11-11T12:00:00.5+01:00) == "$(guard iso-epoch 2026-11-11T11:00:00Z)" ]] || fail "offset time parse"
	[[ -z $(guard iso-epoch "not a time") ]] || fail "a bad time must give no epoch"
	echo "ok ($form): Docker time formats parse"

	# Host slept: a Sleep event inside the window counts; one before it, Wake lines and Linux do not.
	KOINON_UNAME=$bin/uname-mac KOINON_PMSET=$bin/pmset-log guard slept-between "2026-11-11 09:47:00" "2026-11-11 12:50:00" || fail "sleep inside the window not seen"
	! KOINON_UNAME=$bin/uname-mac KOINON_PMSET=$bin/pmset-log guard slept-between "2026-11-11 09:47:19" "2026-11-11 12:50:00" || fail "sleep before the window counted"
	! KOINON_UNAME=$bin/uname-mac KOINON_PMSET=$bin/pmset-log guard slept-between "2026-11-11 12:00:00" "2026-11-11 12:30:00" || fail "a Wake line counted as sleep"
	! KOINON_UNAME=$bin/uname-linux KOINON_PMSET=$bin/pmset-log guard slept-between "2026-11-11 09:00:00" "2026-11-11 13:00:00" || fail "Linux has no sleep check"
	echo "ok ($form): host slept is read from pmset Sleep events inside the run window"

	# Slots: two at once, a third waits and gets a slot when an owner ends; release frees it.
	local slots=$tmp/slots owner owner2 waiter
	mkdir -p "$slots/slot.1" "$slots/slot.2"
	# Two owners, one process each: slot.2 must survive the end of slot.1's owner.
	start_live
	owner=$live
	start_live
	owner2=$live
	echo "$owner" >"$slots/slot.1/pid"
	echo "$owner2" >"$slots/slot.2/pid"
	(KOINON_GO_SLOTS=2 KOINON_GO_SLOTS_DIR=$slots KOINON_GO_SLOT_POLL=0.2 guard acquire-slot 2>"$tmp/wait.err" && echo got >"$tmp/got") &
	waiter=$!
	bg+=("$waiter")
	sleep 1
	[[ ! -e $tmp/got ]] || fail "a third run took a slot while two were held"
	grep -q 'waiting for a slot' "$tmp/wait.err" || fail "no waiting message"
	kill "$owner"
	wait "$waiter" || fail "waiter failed"
	[[ -e $tmp/got ]] || fail "waiter never got a slot after the owners ended"
	[[ $(/bin/ls "$slots") == slot.2 ]] || fail "slot not released: $(/bin/ls "$slots")"
	[[ $(<"$slots/slot.2/pid") == "$owner2" ]] || fail "a live owner lost its slot"
	echo "ok ($form): at most N runs hold a slot, a dead owner's slot is reused, release frees it"

	# An owner that is alive but cannot be signalled (EPERM, as in a sandbox; pid 1 is such a process for
	# a normal user) keeps its slot. (That release frees only its own slot is checked for bash below and by
	# the Go spec "does not free a slot it does not own": a CLI call is a new process and owns no slot.)
	slots=$tmp/slots-eperm
	mkdir -p "$slots/slot.1"
	echo 1 >"$slots/slot.1/pid"
	(KOINON_GO_SLOTS=1 KOINON_GO_SLOTS_DIR=$slots KOINON_GO_SLOT_POLL=0.2 guard acquire-slot 2>/dev/null && echo got >"$tmp/got-eperm") &
	waiter=$!
	bg+=("$waiter")
	sleep 1
	[[ ! -e $tmp/got-eperm ]] || fail "a live owner that kill -0 cannot signal lost its slot"
	[[ $(<"$slots/slot.1/pid") == 1 ]] || fail "the EPERM owner's slot was changed"
	rm -rf "$slots/slot.1" # let the waiter end
	wait "$waiter" || fail "the waiter did not take the freed slot"
	echo "ok ($form): a live owner we cannot signal keeps its slot"

	# Wiring in a run. End to end with stubs: a Darwin host whose log shows a Sleep makes a run exit 3 with
	# the verdict line, and the run holds caffeinate on its own pid.
	rc=0
	rm -f "$tmp/caff-run.args"
	out=$(KOINON_RC_FILE=$tmp/rc KOINON_UNAME=$bin/uname-mac KOINON_PMSET=$bin/pmset-slept KOINON_CAFFEINATE=$bin/caffeinate-quick KOINON_DOCKER=$bin/docker-off \
		KOINON_GO_SLOTS_DIR=$tmp/slots2 REPORT_DIR=$tmp/reports gt ./internal/project 2>&1) || rc=$?
	[[ $rc == 3 ]] || { echo "$out" | tail -10; fail "a run that slept must exit 3, got $rc"; }
	grep -q 'go-test verdict: notrun reason="host slept"' <<<"$out" || { echo "$out" | tail -10; fail "no host slept verdict"; }
	[[ $(<"$tmp/rc") == 3 ]] || fail "KOINON_RC_FILE must hold 3 for a run that slept, has $(<"$tmp/rc")"
	echo "rc-file host slept: $(<"$tmp/rc")" >>"$top/parity.$form"
	[[ $(<"$tmp/caff-run.args") =~ ^-i\ -s\ -w\ [0-9]+$ ]] || fail "the run did not hold caffeinate -i -s -w <pid>: $(<"$tmp/caff-run.args")"
	echo "ok ($form): a run holds caffeinate; a run during which the host slept exits 3 with notrun reason=\"host slept\""

	# A Sleep before the run's window must not mark the run.
	rc=0
	out=$(KOINON_UNAME=$bin/uname-mac KOINON_PMSET=$bin/pmset-old KOINON_CAFFEINATE=$bin/caffeinate-quick KOINON_DOCKER=$bin/docker-off \
		KOINON_GO_SLOTS_DIR=$tmp/slots3 REPORT_DIR=$tmp/reports3 gt ./internal/project 2>&1) || rc=$?
	! grep -q 'reason="host slept"' <<<"$out" || { echo "$out" | tail -10; fail "a Sleep before the run window marked the run"; }

	# A run with a Ginkgo suite checks Docker first: a skewed clock stops it with 3 before any test.
	rc=0
	out=$(KOINON_UNAME=$bin/uname-linux KOINON_DOCKER=$bin/docker-skew REPORT_DIR=$tmp/reports4 gt "$fxpkg" 2>&1) || rc=$?
	{ [[ $rc == 3 ]] && grep -q 'orb restart' <<<"$out"; } || { echo "$out" | tail -10; fail "a skewed Docker clock must stop a Suite run with 3, got $rc"; }
	! grep -q 'Ran 1 of 1 Specs' <<<"$out" || fail "the suite ran although Docker failed its preflight"
	echo "ok ($form): a run with a Ginkgo suite stops on the Docker preflight"

	# The window starts after the slot: a Sleep while the run waits for a slot does not mark the run.
	slots=$tmp/slots-wait
	mkdir -p "$slots/slot.1"
	start_live
	owner=$live
	echo "$owner" >"$slots/slot.1/pid"
	rm -f "$tmp/sleep-at"
	(KOINON_UNAME=$bin/uname-mac KOINON_PMSET=$bin/pmset-at KOINON_CAFFEINATE=$bin/caffeinate-quick KOINON_DOCKER=$bin/docker-off \
		KOINON_GO_SLOTS=1 KOINON_GO_SLOTS_DIR=$slots KOINON_GO_SLOT_POLL=0.2 KOINON_PGTEST_DSN=postgres://koinon-unused \
		REPORT_DIR=$tmp/reports5 gt "$fxpkg" >"$tmp/wait-run.out" 2>&1) &
	waiter=$!
	bg+=("$waiter")
	for _ in $(seq 1 100); do grep -q 'waiting for a slot' "$tmp/wait-run.out" && break; sleep 0.2; done
	grep -q 'waiting for a slot' "$tmp/wait-run.out" || { tail -10 "$tmp/wait-run.out"; fail "a Suite run did not wait for the held slot"; }
	date '+%Y-%m-%d %H:%M:%S' >"$tmp/sleep-at"
	sleep 1.1
	kill "$owner"
	rc=0
	wait "$waiter" || rc=$?
	out=$(<"$tmp/wait-run.out")
	[[ $rc == 0 ]] || { echo "$out" | tail -10; fail "the run after the slot wait must pass, got $rc"; }
	! grep -q 'reason="host slept"' <<<"$out" || { echo "$out" | tail -10; fail "a Sleep during the slot wait marked the run"; }
	[[ -z $(/bin/ls -A "$slots") ]] || fail "the run left its slot behind: $(/bin/ls -A "$slots")"
	echo "slot-wait slots left: $(/bin/ls -A "$slots" | wc -l | tr -d ' ')" >>"$top/parity.$form"
	echo "ok ($form): a Suite run waits for a slot, and its sleep window starts after the slot"
}

# The forms run at the same time, each in its own directory and with its own stubs.
pids=()
for form in "${forms[@]}"; do
	: >"$top/parity.$form"
	(
		# shellcheck disable=SC2030 # each form keeps its own list of background processes
		bg=()
		trap 'for p in ${bg[@]+"${bg[@]}"}; do kill "$p" 2>/dev/null || true; done' EXIT
		tmp=$top/$form
		mkdir -p "$tmp"
		make_repo
		make_stubs
		checks
	) >"$top/out.$form" 2>&1 &
	pids+=("$!")
	# shellcheck disable=SC2031 # the parent's list: the form subshell itself
	bg+=("$!")
done
failed=0
for i in "${!pids[@]}"; do
	wait "${pids[$i]}" || failed=1
	cat "$top/out.${forms[$i]}"
done
form=-
((failed == 0)) || { echo "FAIL: a form failed (above)"; exit 1; }
tmp=$top/race
mkdir -p "$tmp"

# Takeover race (bash form only, see the header): waiter A saw the dead owner's pid, then waiter B took the
# slot over (new live pid) before A's mv. A must put B's slot back, not delete it. The kill override plays
# B's takeover once, right after A's check.
export KOINON_GO_SLOTS=1 KOINON_GO_SLOTS_DIR=$tmp/slots-race KOINON_GO_SLOT_POLL=0.2
mkdir -p "$KOINON_GO_SLOTS_DIR/slot.1"
start_live
echo 999999 >"$KOINON_GO_SLOTS_DIR/slot.1/pid"
(
	host_slot_dir=
	# host_acquire_slot has a local named tmp, so the override keeps its paths in other variables.
	race_flag=$tmp/race-done
	race_pid=$live
	# shellcheck disable=SC2329 # called by host_acquire_slot
	kill() {
		if [[ $1 == -0 && ! -e $race_flag ]]; then
			: >"$race_flag"
			echo "$race_pid" >"$KOINON_GO_SLOTS_DIR/slot.1/pid"
			echo "kill: ($2) - No such process" >&2
			return 1
		fi
		builtin kill "$@"
	}
	host_acquire_slot 2>/dev/null
	echo got >"$tmp/got-race"
) &
waiter=$!
bg+=("$waiter")
sleep 1
[[ -e $tmp/race-done ]] || fail "race test did not reach the takeover"
[[ ! -e $tmp/got-race ]] || fail "a waiter took a slot that another waiter had taken over"
[[ $(<"$KOINON_GO_SLOTS_DIR/slot.1/pid") == "$live" ]] || fail "the taken-over slot was deleted or changed: $(/bin/ls "$KOINON_GO_SLOTS_DIR")"
[[ -z $(/bin/ls -d "$KOINON_GO_SLOTS_DIR"/*.stale.* 2>/dev/null || true) ]] || fail "a stale dir was left behind"
kill "$waiter" "$live" 2>/dev/null || true
# A slot is not freed by a run that does not own it.
host_slot_dir=$KOINON_GO_SLOTS_DIR/slot.1 host_release_slot
[[ $(<"$KOINON_GO_SLOTS_DIR/slot.1/pid") == "$live" ]] || fail "release removed a slot owned by another pid"
unset KOINON_GO_SLOTS KOINON_GO_SLOTS_DIR KOINON_GO_SLOT_POLL
echo "ok (bash): release frees only its own slot"
echo "ok (bash): a slot taken over by another waiter during a stale takeover is restored, not deleted"

# Both forms of lane-gates (hack/lane-gates.sh, `gates lane` in hack/cmd/gates/lane.go) classify the Docker
# and host-slept messages that both forms of go-test print.
for lg in hack/lane-gates.sh hack/cmd/gates/lane.go; do
	grep -q "Docker answers but gave no clock" "$lg" || fail "$lg must classify the no-clock message"
	grep -q "Docker did not answer within" "$lg" || fail "$lg must classify the no-ping message"
	grep -q 'host slept' "$lg" || fail "$lg does not classify host slept"
done
echo "ok: lane-gates classifies the host guard messages"

# Parity: both forms gave the same exit code (and output) on every call.
tmp=$top
if [[ -e $tmp/parity.bash && -e $tmp/parity.go ]]; then
	sort "$tmp/parity.bash" >"$tmp/parity.bash.sorted"
	sort "$tmp/parity.go" >"$tmp/parity.go.sorted"
	if ! diff "$tmp/parity.bash.sorted" "$tmp/parity.go.sorted" >"$tmp/parity.diff"; then
		cat "$tmp/parity.diff"
		echo "FAIL: the bash and the Go form differ (< bash, > go)"
		exit 1
	fi
	echo "ok: bash and Go agree on $(wc -l <"$tmp/parity.go" | tr -d ' ') calls"
fi

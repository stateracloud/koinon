// SPDX-License-Identifier: Apache-2.0

package agentd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
)

// The agent's environment in the sandbox (ADR 0129 decision 7, issue #616). The record of the spec is the
// server-side table agent_environment_entries: agentd reads it for every run and never stores policy in the
// home. It does three things with it:
//
//   - the non-secret environment variables, and the package manager settings that point at the gateway, go
//     into the harness's environment (an env prefix of the launch command, so nothing is written to the home);
//   - on a new or restored sandbox, before the harness starts, it replays the setup: `mise install --locked`
//     and then the setup steps, as the agent user, with the same network rules as the agent;
//   - the replay is remembered in the sandbox's temporary directory, which a new or restored sandbox does not
//     have, so a restored home (without caches and node_modules, ADR 0032) is made equal again.

// environmentMarker holds the hash of the spec that was replayed in this sandbox. It lives outside the home on
// purpose: a restored home would bring a marker without the caches it vouches for.
const environmentMarker = "/tmp/.koinon-environment.sha256"

// replayTimeout bounds the whole replay: a tool download can be slow, a setup step must not hang a run.
const replayTimeout = 15 * time.Minute

// guestEnvironment is the part of the spec that runs in the sandbox.
type guestEnvironment struct {
	// Vars are NAME=VALUE entries: the package manager settings and their minimum age first, then the operator's
	// and the agent's variables, so a variable of the spec replaces a default.
	Vars  []string
	Steps []string
	// Mise says the replay runs `mise install --locked`: the agent has a tool entry or may reach mise's hosts.
	Mise bool
	// Hash identifies the replayed content: the variables (without the minimum age) and the steps and the tools.
	Hash string
}

// loadEnvironment reads the agent's active spec. A row that does not pass the policy again is an error, so
// the run fails closed and says why.
func (r *runner) loadEnvironment(ctx context.Context, agent store.Agent) (guestEnvironment, error) {
	rows, err := r.q.ListActiveAgentEnvironmentEntries(ctx, store.ListActiveAgentEnvironmentEntriesParams{OrgID: agent.OrgID, AgentID: agent.ID})
	if err != nil {
		return guestEnvironment{}, fmt.Errorf("read the agent environment: %w", err)
	}
	var hosts []string
	var rest []store.AgentEnvironmentEntry
	for _, row := range rows {
		if row.Kind != "network" {
			rest = append(rest, row)
			continue
		}
		var v agentenv.NetworkValue
		if json.Unmarshal(row.Value, &v) == nil && v.Host != "" {
			hosts = append(hosts, v.Host)
		}
	}
	// The ceiling matters for network rows only, and the routes of those are the reconciler's.
	spec, err := agentenv.SpecOf(agentenv.Level(agent.EnvironmentLevel), agentenv.Ceiling{}, rest)
	if err != nil {
		return guestEnvironment{}, fmt.Errorf("the agent environment is not valid: %w", err)
	}
	return buildGuestEnvironment(agentenv.Level(agent.EnvironmentLevel), r.p.cfg.EgressURL, hosts, spec, time.Now()), nil
}

// buildGuestEnvironment turns the spec into what runs in the sandbox. hosts are the active host patterns; start
// is when the run starts, the base of the minimum-age cut-off.
func buildGuestEnvironment(level agentenv.Level, egressURL string, hosts []string, spec agentenv.Spec, start time.Time) guestEnvironment {
	if level == agentenv.LevelOff {
		return guestEnvironment{}
	}
	g := guestEnvironment{Steps: slices.Clone(spec.Steps)}
	g.Mise = len(spec.Tools) > 0 || reaches(hosts, "mise.jdx.dev") || reaches(hosts, "mise-versions.jdx.dev")
	pkg := packageEnv(egressURL, hosts)
	var specVars []string
	for _, e := range spec.Env {
		specVars = append(specVars, e.Name+"="+e.Value)
	}
	// The minimum age comes after the package manager defaults and before the spec's variables, so a variable
	// of the spec replaces it. It is not part of the hash: its date moves with each start, and a new date
	// alone must not replay the setup.
	g.Vars = slices.Concat(pkg, minimumAgeEnv(egressURL, hosts, start), specVars)
	var tools []string
	for _, t := range spec.Tools {
		tools = append(tools, t.Name+"@"+t.Version)
	}
	sum := sha256.New()
	for _, part := range [][]string{slices.Concat(pkg, specVars), tools, g.Steps} {
		for _, s := range part {
			if _, err := fmt.Fprintf(sum, "%d:%s\n", len(s), s); err != nil {
				// A hash.Hash never fails to write, so this is a bug, not an input error.
				panic(fmt.Sprintf("agentd: hash guest environment: %v", err))
			}
		}
		sum.Write([]byte{0})
	}
	g.Hash = hex.EncodeToString(sum.Sum(nil))
	return g
}

// needsReplay reports whether the spec has setup to run in a new sandbox.
func (g guestEnvironment) needsReplay() bool { return g.Mise || len(g.Steps) > 0 }

// covers reports whether the host pattern p lets the agent reach host.
func covers(p, host string) bool {
	switch {
	case p == "*":
		return true
	case strings.HasPrefix(p, "*."):
		return strings.HasSuffix(host, p[1:])
	}
	return p == host
}

func reaches(hosts []string, host string) bool {
	return slices.ContainsFunc(hosts, func(p string) bool { return covers(p, host) })
}

// packageEnv points the package managers of the presets at the gateway's egress base URL, for each registry
// the agent may reach (ADR 0129 decision 7): <egress>/egress/<host>/ serves the host with the agent's actor
// identity, the gateway's route table and its logs. Nothing here is secret. The downloads of a manager go
// through the gateway too: the gateway rewrites the absolute links of a PyPI index page to its own form
// (internal/gateway/egress/indexlinks.go), npm replaces registry.npmjs.org in tarball URLs with the configured
// registry by itself (its replace-registry-host default), the Go proxy protocol has only relative paths, and
// mise rewrites every URL of the agent's host patterns with its url_replacements setting.
func packageEnv(egressURL string, hosts []string) []string {
	if egressURL == "" {
		return nil
	}
	base := strings.TrimRight(egressURL, "/") + "/egress/"
	var out []string
	if len(hosts) > 0 {
		// The agent's own HTTP clients (curl, a script) reach an allowed host at <base><host>/<path>, with
		// this header: the public placeholder, which the egress layer outside the guest replaces with the
		// actor's token (ADR 0120, amendment of issue #1386). Without the header the gateway refuses with
		// no_token. Neither value is secret.
		out = append(out, "KOINON_EGRESS_URL="+base, "KOINON_EGRESS_HEADER="+codehost.ActorTokenHeader+": "+actortoken.Placeholder)
	}
	if reaches(hosts, "pypi.org") {
		// No variable is better than an index URL without the token: the client would get 401 with no hint.
		// uv gets UV_INDEX_URL, the variable of its --index-url flag, and not UV_DEFAULT_INDEX (issue #1932): uv
		// uses the first default index in its list, and UV_DEFAULT_INDEX comes before --index-url there, so the
		// variable would win over the agent's flag. A flag replaces its own variable, and --default-index comes
		// before it, so both flags win, as --index-url wins over PIP_INDEX_URL for pip (docs/dev/egress-clients.md).
		if idx, host, err := pypiIndex(base + "pypi.org/simple"); err == nil {
			out = append(out, "PIP_INDEX_URL="+idx, "UV_INDEX_URL="+idx, "PIP_TRUSTED_HOST="+host)
		}
	}
	if reaches(hosts, "registry.npmjs.org") {
		out = append(out, "npm_config_registry="+base+"registry.npmjs.org/")
	}
	if reaches(hosts, "proxy.golang.org") {
		out = append(out, "GOPROXY="+base+"proxy.golang.org,off")
		if reaches(hosts, "sum.golang.org") {
			out = append(out, "GOSUMDB=sum.golang.org "+base+"sum.golang.org")
		}
	}
	if r := miseReplacements(base, hosts); r != "" {
		out = append(out, "MISE_URL_REPLACEMENTS="+r)
	}
	return out
}

// minimumAge is the advisory minimum age of a package (ADR 0113 decision 8, the three days of ADR 0079).
const minimumAge = 3 * 24 * time.Hour

// minimumAgeEnv sets the native minimum-age setting of each package manager, for each registry the agent may
// reach (ADR 0113 decision 8). It is advisory: the agent can change or clear each variable, and only a proxy
// could enforce an age. An environment variable ranks above a project's own setting (pyproject.toml, .npmrc),
// so the agent's shell, not the project, decides.
//
//   - pip (26.0 and later) takes PIP_UPLOADED_PRIOR_TO, an ISO 8601 date-time: three days before start. pip
//     needs the upload time of each file in the index (PEP 700, in the JSON form of PEP 691); an index without
//     it fails the install with "Index ... does not provide upload-time metadata". PyPI gives it.
//   - uv takes UV_EXCLUDE_NEWER, here the ISO 8601 duration P3D: a window relative to each resolve, which a lock
//     file keeps as the same span, so a lock is not resolved again for a new date.
//   - npm takes npm_config_before, a date: three days before start.
//
// start is when the run starts.
func minimumAgeEnv(egressURL string, hosts []string, start time.Time) []string {
	if egressURL == "" {
		return nil
	}
	cutoff := start.UTC().Add(-minimumAge).Truncate(time.Second).Format(time.RFC3339)
	var out []string
	if reaches(hosts, "pypi.org") {
		out = append(out, "PIP_UPLOADED_PRIOR_TO="+cutoff, "UV_EXCLUDE_NEWER=P3D")
	}
	if reaches(hosts, "registry.npmjs.org") {
		out = append(out, "npm_config_before="+cutoff)
	}
	return out
}

// pypiIndex returns the pip and uv index URL with the public placeholder as the password of its userinfo, and
// the host of the URL without its port. pip and uv send the userinfo as a Basic Authorization header, which the
// egress layer outside the guest replaces with the actor's token, and the gateway reads the token from that
// header (docs/dev/egress-clients.md). With no userinfo the client sends no header and the gateway answers
// no_token (401). pip ignores a plain-http index on a host that is not local unless the host is trusted
// (PIP_TRUSTED_HOST takes a host, with an optional port that pip then matches; the host alone is enough). The
// egress hop is plain http by design (ADR 0120). Nothing here is secret.
func pypiIndex(raw string) (index, host string, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", err
	}
	if u.Hostname() == "" {
		return "", "", fmt.Errorf("the egress URL has no host")
	}
	u.User = url.UserPassword("__token__", actortoken.Placeholder)
	return u.String(), u.Hostname(), nil
}

// miseReplacements is the JSON object of mise's url_replacements setting (MISE_URL_REPLACEMENTS): one
// anchored regex rule per host pattern, which sends https://<host>/... to <base><host>/... . mise applies
// the rules in order and the first that changes the URL wins, so the object is written in the order of the
// patterns (exact hosts first), not in the sorted order of a Go map. A redirect (a GitHub release to
// objects.githubusercontent.com) comes back from the gateway already in its form.
func miseReplacements(base string, hosts []string) string {
	var exact, globs []string
	for _, h := range hosts {
		switch {
		case h == "*":
			globs = append(globs, `regex:^https://([^/?#]+)/`)
		case strings.HasPrefix(h, "*."):
			globs = append(globs, `regex:^https://((?:[A-Za-z0-9-]+\.)+`+regexp.QuoteMeta(h[2:])+`)/`)
		default:
			exact = append(exact, `regex:^https://(`+regexp.QuoteMeta(h)+`)/`)
		}
	}
	keys := append(exact, globs...)
	if len(keys) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kj, _ := json.Marshal(k)
		vj, _ := json.Marshal(base + "$1/")
		b.Write(kj)
		b.WriteByte(':')
		b.Write(vj)
	}
	b.WriteByte('}')
	return b.String()
}

// withEnvironment puts the variables in front of the launch command. The command is not run through a
// shell, so a value is never parsed.
func withEnvironment(cmd, vars []string) []string {
	if len(vars) == 0 {
		return cmd
	}
	out := append([]string{"/usr/bin/env", "--"}, vars...)
	return append(out, cmd...)
}

// replayScript runs one command in the session directory $1 with the variables of $2 (a file of NAME=VALUE
// lines is avoided: the variables are arguments of env). It is used as: sh -c script sh cwd env -- VARS... cmd.
const replayScript = `cd "$1" && shift && exec "$@"`

// environmentReplayFailedKind is the run event of a replay whose step failed. The web timeline shows it to the
// operator; the agent reads the same text at the top of its prompt.
const environmentReplayFailedKind = "run.environment_replay_failed"

// replay runs the spec's setup in the sandbox unless this sandbox already ran the same spec. It runs after
// koinon-gateway serves the agent, because the setup uses the network.
//
// A step that exits non-zero does not fail the run: a setup that cannot work (a pinned tool gone upstream, a
// host the agent lost) would otherwise fail every run of the agent, and the agent could never fix it. The
// replay stops at that step, writes no marker (the next new sandbox tries again), records the event
// run.environment_replay_failed for the operator and returns a notice that opens the agent's prompt, with
// the step and the end of its error output. An error of the sandbox itself (the exec failed) still fails the
// run.
func (r *runner) replay(ctx context.Context, workspace, sandbox, cwd string, g guestEnvironment) (notice string, err error) {
	if !g.needsReplay() {
		return "", nil
	}
	got, code, _, err := r.sandboxExec(ctx, workspace, sandbox, []string{"/bin/sh", "-c", readScript, "sh", environmentMarker}, nil)
	if err != nil {
		return "", err
	}
	if code == 0 && strings.TrimSpace(string(got)) == g.Hash {
		return "", nil
	}
	var steps []string
	if g.Mise {
		steps = append(steps, `command -v mise >/dev/null 2>&1 || exit 0; exec mise install --locked`)
	}
	steps = append(steps, g.Steps...)
	for i, step := range steps {
		cmd := append([]string{"/bin/sh", "-c", replayScript, "sh", cwd, "/usr/bin/env", "--"}, g.Vars...)
		cmd = append(cmd, "/bin/sh", "-c", step)
		_, code, stderr, err := r.sandboxExecLimit(ctx, workspace, sandbox, cmd, nil, replayTimeout, 1<<20)
		if err != nil {
			return "", err
		}
		if code != 0 {
			what := fmt.Sprintf("setup step %d", i-btoi(g.Mise)+1)
			if g.Mise && i == 0 {
				what = "mise install --locked"
			}
			return r.noteReplayFailed(ctx, what, code, clipLine(stderr)), nil
		}
	}
	_, code, stderr, err := r.sandboxExec(ctx, workspace, sandbox,
		[]string{"/bin/sh", "-c", writeScript, "sh", dirOf(environmentMarker), environmentMarker}, []byte(g.Hash+"\n"))
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", &failure{reason: fmt.Sprintf("replay the agent environment: write the marker: exit %d: %s", code, clipLine(stderr))}
	}
	return "", nil
}

// noteReplayFailed records the failed step for the operator and returns the notice for the agent. A lost
// event is logged; the notice still reaches the agent.
func (r *runner) noteReplayFailed(ctx context.Context, step string, code int, stderr string) string {
	r.log.Warn("the agent environment replay failed; the run goes on without it", "step", step, "exit", code)
	if err := r.own.Record(ctx, environmentReplayFailedKind, map[string]any{"step": step, "exit": code, "stderr": stderr}); err != nil {
		r.log.Warn("recording the failed environment replay failed", "err", err)
	}
	return replayNotice(step, code, stderr)
}

// replayNotice is the text that opens the agent's prompt after a failed replay.
func replayNotice(step string, code int, stderr string) string {
	return fmt.Sprintf("Note: the setup of your saved environment did not finish in this new sandbox. %s exited %d: %s\n"+
		"Tools, packages and later setup steps may be missing. Fix the cause (for example, ask for a host with the tool %s, "+
		"or change the step), then run the setup again yourself.", step, code, stderr, "environment_request")
}

// environmentNotice is the text of the environment that opens the agent's prompt: the notice of a failed replay
// (empty when the replay worked or had nothing to do), then the standing note of the guest environment.
func environmentNotice(replay string, g guestEnvironment) string {
	var parts []string
	if replay != "" {
		parts = append(parts, replay)
	}
	if n := uvIndexNote(g.Vars); n != "" {
		parts = append(parts, n)
	}
	return strings.Join(parts, "\n\n")
}

// uvIndexNote is the standing note for uv when the gateway sets uv's index: the last UV_INDEX_URL is the one of
// packageEnv, and no variable of the spec sets UV_DEFAULT_INDEX or UV_NO_CONFIG. A project's own default index
// ([[tool.uv.index]] with default = true) wins over UV_INDEX_URL, so uv asks the project's host, which the sandbox
// cannot reach; no uv environment setting fixes that without breaking another case (issue #1974,
// docs/dev/egress-clients.md). The note names the flag that uses the gateway's index, and the interim replacement
// that takes the gateway's address, which uv writes into uv.lock, out again. The note stays until #1998. Its
// gateway base comes from the same UV_INDEX_URL, without userinfo, never a credential.
func uvIndexNote(vars []string) string {
	idx := ""
	for _, v := range vars {
		if strings.HasPrefix(v, "UV_DEFAULT_INDEX=") || strings.HasPrefix(v, "UV_NO_CONFIG=") {
			return "" // the agent decides uv's index itself
		}
		if s, ok := strings.CutPrefix(v, "UV_INDEX_URL="); ok {
			idx = s // the last one is what the guest sees
		}
	}
	u, err := url.Parse(idx)
	if err != nil || idx == "" {
		return ""
	}
	if pw, _ := u.User.Password(); pw != actortoken.Placeholder {
		return "" // not the gateway's index
	}
	u.User = nil
	base, ok := strings.CutSuffix(u.String(), "pypi.org/simple")
	if !ok || !strings.HasSuffix(base, "/egress/") {
		return ""
	}
	// The base stands between single quotes in the sed command, so a quote in it is written for the shell.
	quoted := strings.ReplaceAll(base, "'", `'\\''`)
	return "Note on uv: UV_INDEX_URL sends uv to PyPI through the gateway. A project that sets its own default index " +
		"([[tool.uv.index]] with default = true) wins over it, and uv fails with " +
		"\"Failed to fetch: <the project's index URL><package>/\" and a DNS or connect error.\n" +
		"- If that index is a mirror of PyPI, pass `--default-index \"$UV_INDEX_URL\"` to every uv command in this project " +
		"(uv run, uv add and uv remove also lock and sync). For a package pinned to a named index in [tool.uv.sources], " +
		"also pass `--index <name>=\"$UV_INDEX_URL\"`. If it is a private index, stop and tell the user.\n" +
		"- The flag writes the gateway's address into uv.lock. After each uv command with the flag, and always before a " +
		"commit, run `sed -i 's#" + quoted + "#https://#g' uv.lock`. Install before it, with " +
		"`uv sync --default-index \"$UV_INDEX_URL\"`; after it, use `uv run --frozen`, which cannot download.\n" +
		"- That lock names pypi.org, not the project's index: where that index is reachable, `uv lock --check` refuses " +
		"it. Tell the user before you commit it."
}

// clipLine is the last 300 bytes of s on one line, for a failure reason.
func clipLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[len(s)-300:]
	}
	return s
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

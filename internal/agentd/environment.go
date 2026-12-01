// SPDX-License-Identifier: Apache-2.0

package agentd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/db/store"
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
	// Vars are NAME=VALUE entries: the package manager settings first, then the operator's and the agent's
	// variables, so a variable of the spec replaces a default.
	Vars  []string
	Steps []string
	// Mise says the replay runs `mise install --locked`: the agent has a tool entry or may reach mise's hosts.
	Mise bool
	// Hash identifies the replayed content: the variables and the steps and the tools.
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
	return buildGuestEnvironment(agentenv.Level(agent.EnvironmentLevel), r.p.cfg.EgressURL, hosts, spec), nil
}

// buildGuestEnvironment turns the spec into what runs in the sandbox. hosts are the active host patterns.
func buildGuestEnvironment(level agentenv.Level, egressURL string, hosts []string, spec agentenv.Spec) guestEnvironment {
	if level == agentenv.LevelOff {
		return guestEnvironment{}
	}
	g := guestEnvironment{Steps: slices.Clone(spec.Steps)}
	g.Mise = len(spec.Tools) > 0 || reaches(hosts, "mise.jdx.dev") || reaches(hosts, "mise-versions.jdx.dev")
	g.Vars = packageEnv(egressURL, hosts)
	for _, e := range spec.Env {
		g.Vars = append(g.Vars, e.Name+"="+e.Value)
	}
	var tools []string
	for _, t := range spec.Tools {
		tools = append(tools, t.Name+"@"+t.Version)
	}
	sum := sha256.New()
	for _, part := range [][]string{g.Vars, tools, g.Steps} {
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
// identity, the gateway's route table and its logs. Nothing here is secret. A manager whose index links to a
// second host (pip: files.pythonhosted.org) works only when its links go through the gateway too.
func packageEnv(egressURL string, hosts []string) []string {
	if egressURL == "" {
		return nil
	}
	base := strings.TrimRight(egressURL, "/") + "/egress/"
	var out []string
	if reaches(hosts, "pypi.org") {
		out = append(out, "PIP_INDEX_URL="+base+"pypi.org/simple", "UV_DEFAULT_INDEX="+base+"pypi.org/simple")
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
	return out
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

// replay runs the spec's setup in the sandbox unless this sandbox already ran the same spec. It runs after
// koinon-gateway serves the agent, because the setup uses the network.
func (r *runner) replay(ctx context.Context, workspace, sandbox, cwd string, g guestEnvironment) error {
	if !g.needsReplay() {
		return nil
	}
	got, code, _, err := r.sandboxExec(ctx, workspace, sandbox, []string{"/bin/sh", "-c", readScript, "sh", environmentMarker}, nil)
	if err != nil {
		return err
	}
	if code == 0 && strings.TrimSpace(string(got)) == g.Hash {
		return nil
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
			return err
		}
		if code != 0 {
			what := fmt.Sprintf("setup step %d", i-btoi(g.Mise)+1)
			if g.Mise && i == 0 {
				what = "mise install --locked"
			}
			return &failure{reason: fmt.Sprintf("replay the agent environment: %s exited %d: %s", what, code, clipLine(stderr))}
		}
	}
	_, code, stderr, err := r.sandboxExec(ctx, workspace, sandbox,
		[]string{"/bin/sh", "-c", writeScript, "sh", dirOf(environmentMarker), environmentMarker}, []byte(g.Hash+"\n"))
	if err != nil {
		return err
	}
	if code != 0 {
		return &failure{reason: fmt.Sprintf("replay the agent environment: write the marker: exit %d: %s", code, clipLine(stderr))}
	}
	return nil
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

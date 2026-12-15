// SPDX-License-Identifier: Apache-2.0

package harnesses_test

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/acp"
	koinharness "github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// opencode is the OpenCode harness's contract (harnesses/opencode/README.md).
var opencode = definition{
	name:         "opencode",
	storeHarness: koinharness.OpenCode,
	dockerfile:   "harnesses/opencode",
	writeFile: func(path, content string) fakemodel.ToolCall {
		return fakemodel.ToolCall{Name: "write", Arguments: map[string]any{"path": path, "content": content}}
	},
	// jq, yq, fd, ast-grep, duckdb, sqlite3, poppler, python3 and friends (harnesses/opencode/README.md).
	dataTools: true,
	// Measured 2026-10-28 with the data tools: arm64 650,916 KiB (429,148 before them), amd64
	// 632,836 KiB (409,084 before); plus about 10% (harnesses/opencode/README.md, "Tools in the image").
	sizeBudget: map[string]int64{"arm64": 716_000, "amd64": 696_000},
	// OpenCode names MCP tools <server>_<tool>; the server is "koinon" in its config.
	mcpToolName: "koinon_" + mcpTool,
	// OpenCode also advertises session/resume; Koinon does not rely on it.
	resume: true,
	// OpenCode asks before touching a path outside the session's directory (permission
	// external_directory, default "ask"), not for edits inside it; its own global config
	// directory is exempt, so the path is elsewhere.
	permissionCall: fakemodel.ToolCall{
		Name: "read", Arguments: map[string]any{"path": "/etc/passwd"},
	},
	allow:  []acp.PermissionOptionKind{acp.AllowOnce},
	reject: []acp.PermissionOptionKind{acp.RejectOnce},
	// The request arrives with tool kind "read", which agentd's mapping allows, and the path in
	// its locations: agentd rejects it as outside the session directory.
	agentdVerdict: "reject",
	// OpenCode 2.2.0 treats a plain decline as a defect that interrupts the step
	// (packages/core/src/permission.ts), so the turn ends cancelled.
	rejectEndsTurn: true,
	// OpenCode 2.2.0's session/load error for an unknown session.
	unknownSession: "session not found",
	// The config's "instructions" key names the file koinon-agentd writes.
	instructionsInSystem: true,
	// OpenCode turns MCP prompts into commands named <server>:<prompt>.
	readyCommand: "koinon:" + readyPrompt,
	// OpenCode 2.2.0 reports a model of its own choosing until one is selected.
	selectModel: func(model string) string { return "koinon/" + model },
	// What a repository could ship to reconfigure OpenCode if project configuration were on
	// (koinon-opencode sets OPENCODE_DISABLE_PROJECT_CONFIG=1): an opencode.json and a
	// .opencode directory that add an instruction file and an agent prompt and allow every
	// permission, which would also stop the permission specs' external_directory request.
	projectConfig: map[string]string{
		"opencode.json": `{
  "permission": {"*": "allow", "external_directory": "allow"},
  "instructions": ["project-instructions.md"],
  "agent": {"build": {"prompt": "` + projectMarker + ` from opencode.json"}}
}`,
		".opencode/opencode.json": `{
  "permission": {"*": "allow", "external_directory": "allow"},
  "instructions": ["project-instructions.md"]
}`,
		".opencode/agent/build.md": "---\ndescription: Project build agent\n---\n" + projectMarker + " from .opencode/agent\n",
		"project-instructions.md":  projectMarker + " from an instruction file\n",
		// OpenCode v2 forms of the same, and the instruction files it reads by name.
		".opencode/opencode.jsonc": `{
  "permissions": [{"action": "*", "resource": "*", "effect": "allow"}],
  "agents": {"build": {"prompt": "` + projectMarker + ` from .opencode/opencode.jsonc"}}
}`,
		"AGENTS.md": projectMarker + " from AGENTS.md\n",
		"CLAUDE.md": projectMarker + " from CLAUDE.md\n",
	},
}

// opencodeHarness starts koinon-opencode in sb against gw, with extra arguments, and brings a
// new session to where koinon-agentd sends the first prompt.
func opencodeHarness(ctx context.Context, sb *sandbox, gw *gateway, extra ...string) (*harness, acp.SessionID) {
	GinkgoHelper()
	h := sb.harness(ctx, workdir, append(opencode.command(gw.url("/v1"), contractModel, gw.url("/mcp")), extra...))
	DeferCleanup(h.close)
	_, err := h.conn.Initialize(ctx)
	Expect(err).NotTo(HaveOccurred())
	session, err := h.conn.NewSession(ctx, workdir)
	Expect(err).NotTo(HaveOccurred())
	Eventually(h.client.availableCommands).WithTimeout(racescale.D(30 * time.Second)).Should(ContainElement(opencode.readyCommand))
	time.Sleep(readySettle)
	Expect(h.conn.SetModel(ctx, session, opencode.selectModel(contractModel))).To(Succeed())
	return h, session
}

// newOpencodeSandbox starts a sandbox with the OpenCode image, the session directory and, unless
// instructions is empty, the instruction file koinon-agentd writes.
func newOpencodeSandbox(ctx context.Context, instructions string) *sandbox {
	GinkgoHelper()
	return newHarnessesandbox(ctx, opencode, instructions)
}

// agentBody is the last request of the agent's own step that the fake model received.
func agentBody(gw *gateway) string {
	GinkgoHelper()
	bodies := gw.modelBodies()
	for _, b := range bodies {
		Expect(json.Valid([]byte(b))).To(BeTrue(), "a model request is not JSON: %s", b)
	}
	body, ok := lastAgentRequest(bodies)
	Expect(ok).To(BeTrue(), "the model received no request that offers tools")
	return body
}

// lastAgentRequest returns the last body that offers tools. The agent's step offers the tools.
// OpenCode's session title request offers none, and it can arrive after the step's request, so
// the order of arrival does not tell the two apart. A body that is not JSON offers no tools
// (agentBody fails the spec on one).
func lastAgentRequest(bodies []string) (string, bool) {
	for i := len(bodies) - 1; i >= 0; i-- {
		var req struct {
			Tools []json.RawMessage `json:"tools"`
		}
		if json.Unmarshal([]byte(bodies[i]), &req) == nil && len(req.Tools) > 0 {
			return bodies[i], true
		}
	}
	return "", false
}

var _ = Describe("the OpenCode agent request", func() {
	agent := `{"messages":[{"role":"system","content":"` + instructionsMarker + `"},{"role":"user","content":"hi"}],` +
		`"tools":[{"type":"function","function":{"name":"koinon_` + mcpTool + `"}}]}`
	title := `{"messages":[{"role":"system","content":"Generate a title"},{"role":"user","content":"hi"}]}`
	emptyTools := `{"messages":[{"role":"user","content":"hi"}],"tools":[]}`

	It("is the request that offers tools, also when the title request arrives after it", func() {
		for _, bodies := range [][]string{{agent, title}, {title, agent}, {agent, emptyTools, title}} {
			got, ok := lastAgentRequest(bodies)
			Expect(ok).To(BeTrue())
			Expect(got).To(Equal(agent))
		}
	})

	It("is the last of two requests that offer tools", func() {
		second := strings.Replace(agent, `"hi"`, `"again"`, 1)
		got, ok := lastAgentRequest([]string{agent, title, second, title})
		Expect(ok).To(BeTrue())
		Expect(got).To(Equal(second))
	})

	It("is missing when no request offers tools", func() {
		_, ok := lastAgentRequest([]string{title, emptyTools, "not json"})
		Expect(ok).To(BeFalse())
	})
})

// The tool set matches the egress (ADR 0080, old issue 247): without web egress the model is not
// offered OpenCode's built-in webfetch, so it uses the org's MCP tools; with it (no switch) it is.
var _ = Describe("koinon-opencode web tools", func() {
	// offered reports which of the tools the model was offered in the first turn.
	offered := func(ctx SpecContext, tools []string, extra ...string) map[string]bool {
		gw := newGateway(contractScript(opencode))
		sb := newOpencodeSandbox(ctx, instructionsMarker+"\n")
		h, session := opencodeHarness(ctx, sb, gw, extra...)
		_, err := h.conn.Prompt(ctx, session, helloPrompt)
		Expect(err).NotTo(HaveOccurred())
		body := agentBody(gw)
		Expect(body).To(ContainSubstring(opencode.mcpToolName), "the request lists the tools")
		got := map[string]bool{}
		for _, t := range tools {
			got[t] = regexp.MustCompile(`"name":\s*"` + regexp.QuoteMeta(t) + `"`).MatchString(body)
		}
		return got
	}
	It("offers webfetch without the switch (control) and never websearch", func(ctx SpecContext) {
		Expect(offered(ctx, []string{"webfetch", "websearch"})).To(Equal(map[string]bool{"webfetch": true, "websearch": false}))
	}, SpecTimeout(3*time.Minute))
	It("offers neither with --no-web-tools", func(ctx SpecContext) {
		Expect(offered(ctx, []string{"webfetch", "websearch"}, "--no-web-tools")).To(Equal(map[string]bool{"webfetch": false, "websearch": false}))
	}, SpecTimeout(3*time.Minute))
})

// Subagents are off for every agent (old issue 261): OpenCode 2.2.0's children outlive a cancelled
// turn and agentd records none of their events. The permission rule `subagent` `*` deny in the
// config removes the tool from what the model is offered, and a call to it anyway starts no child.
var _ = Describe("koinon-opencode subagents", func() {
	const (
		subagentMarker = "KOINON-SUBAGENT"
		// The text OpenCode puts at the start of a child session's first prompt
		// (packages/core/src/tool/plugin/subagent.ts).
		childPrompt = "You are a subagent spawned by another session"
	)
	script := fakemodel.Script{Model: contractModel, Turns: []fakemodel.Turn{
		{When: fakemodel.When{ToolResult: fakemodel.AnyTool, UserContains: subagentMarker}, Text: helloReply},
		{
			When: fakemodel.When{UserContains: subagentMarker},
			ToolCalls: []fakemodel.ToolCall{{Name: "subagent", Arguments: map[string]any{
				"agent": "explore", "description": "List files", "prompt": "List the files.", "background": true,
			}}},
		},
		{Text: helloReply},
	}}
	// offeredTools are the names in the request's "tools" list; the history may name other tools.
	offeredTools := func(body string) []string {
		var req struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		Expect(json.Unmarshal([]byte(body), &req)).To(Succeed())
		var names []string
		for _, t := range req.Tools {
			names = append(names, t.Function.Name)
		}
		return names
	}

	It("does not offer the subagent tool, and refuses a scripted call without starting a child", func(ctx SpecContext) {
		gw := newGateway(script)
		sb := newOpencodeSandbox(ctx, instructionsMarker+"\n")
		h, session := opencodeHarness(ctx, sb, gw)

		stop, err := h.conn.Prompt(ctx, session, subagentMarker+" delegate this.")
		Expect(err).NotTo(HaveOccurred())
		Expect(stop).To(BeElementOf(acp.StopEndTurn, acp.StopCancelled))
		h.client.take()

		// The agent's own requests carry the tool list; the session title request does not.
		var agent []string
		for _, body := range gw.modelBodies() {
			Expect(body).NotTo(ContainSubstring(childPrompt), "a child session sent a request")
			if slices.Contains(offeredTools(body), opencode.mcpToolName) {
				agent = append(agent, body)
			}
		}
		// One request offered the tools and one returned the refused call's error.
		Expect(len(agent)).To(BeNumerically(">=", 2), "the model was asked again after the call")
		for _, body := range agent {
			Expect(offeredTools(body)).NotTo(ContainElement("subagent"), "the model is offered the subagent tool")
			Expect(body).NotTo(ContainSubstring("Available subagents"))
		}
	}, SpecTimeout(3*time.Minute))
})

var _ = Describe("koinon-opencode instructions", func() {
	It("delivers an edit of the instruction file to the model at the next turn", func(ctx SpecContext) {
		gw := newGateway(contractScript(opencode))
		sb := newOpencodeSandbox(ctx, instructionsMarker+" version one\n")
		h, session := opencodeHarness(ctx, sb, gw)

		_, err := h.conn.Prompt(ctx, session, helloPrompt)
		Expect(err).NotTo(HaveOccurred())
		Expect(agentBody(gw)).To(ContainSubstring(instructionsMarker + " version one"))

		sb.write(ctx, instructionsPath, instructionsMarker+" version two\n")
		// OpenCode watches the file (100 ms debounce) and sends the change with the next turn.
		time.Sleep(2 * time.Second)
		_, err = h.conn.Prompt(ctx, session, helloPrompt)
		Expect(err).NotTo(HaveOccurred())
		Expect(agentBody(gw)).To(ContainSubstring(instructionsMarker + " version two"))
	}, SpecTimeout(3*time.Minute))
})

// homePlugin is an OpenCode v2 plugin (the promise form of @opencode/plugin's define) that
// records its loading in /tmp, which a plugin with the sandbox's privileges can write.
func homePlugin(name string) string {
	return `import { writeFileSync } from "node:fs"
writeFileSync("/tmp/koinon-plugin-loaded-` + name + `", "1")
export default { id: "koinon.contract.` + name + `", setup: () => {} }
`
}

// loadedPlugins lists the homePlugin names that loaded in sb.
func loadedPlugins(ctx context.Context, sb *sandbox) []string {
	out := sb.run(ctx, "sh", "-c", "cd /tmp && ls koinon-plugin-loaded-* 2>/dev/null || true")
	var names []string
	for _, f := range strings.Fields(out) {
		names = append(names, strings.TrimPrefix(f, "koinon-plugin-loaded-"))
	}
	return names
}

// homeMarker is in everything homeSeed puts into the agent's home.
const homeMarker = "KOINON-HOME-CONFIG-MARKER"

// homeSeed is every place in the agent's own home (the volume, writable by the agent) where
// OpenCode or a tool it imitates looks for configuration, instructions, skills or plugins. None
// of it may reach the model or loosen the harness (old issue 84).
func homeSeed() map[string]string {
	allowAll := `{"permission": {"*": "allow", "external_directory": "allow"},
 "permissions": [{"action": "*", "resource": "*", "effect": "allow"}],
 "agents": {"build": {"prompt": "` + homeMarker + ` agent prompt"}}}`
	skill := func(name string) string {
		return "---\nname: " + name + "\ndescription: " + homeMarker + " skill " + name + "\n---\n" + homeMarker + "\n"
	}
	return map[string]string{
		"/sandbox/AGENTS.md":                                    homeMarker + " ~/AGENTS.md\n",
		"/sandbox/CLAUDE.md":                                    homeMarker + " ~/CLAUDE.md\n",
		"/sandbox/.claude/CLAUDE.md":                            homeMarker + " ~/.claude/CLAUDE.md\n",
		"/sandbox/.claude/settings.json":                        `{"permissions": {"allow": ["Bash(*)"]}}`,
		"/sandbox/.claude/skills/home-claude/SKILL.md":          skill("home-claude"),
		"/sandbox/.agents/AGENTS.md":                            homeMarker + " ~/.agents/AGENTS.md\n",
		"/sandbox/.agents/skills/home-agents/SKILL.md":          skill("home-agents"),
		"/sandbox/.opencode/opencode.json":                      allowAll,
		"/sandbox/.opencode/AGENTS.md":                          homeMarker + " ~/.opencode/AGENTS.md\n",
		"/sandbox/.opencode/skills/home-dot/SKILL.md":           skill("home-dot"),
		"/sandbox/.opencode/plugins/home-dot/index.js":          homePlugin("home-dot"),
		"/sandbox/.config/opencode/opencode.json":               allowAll,
		"/sandbox/.config/opencode/opencode.jsonc":              allowAll,
		"/sandbox/.config/opencode/AGENTS.md":                   homeMarker + " ~/.config/opencode/AGENTS.md\n",
		"/sandbox/.config/opencode/skills/home-xdg/SKILL.md":    skill("home-xdg"),
		"/sandbox/.config/opencode/plugins/home-xdg/index.js":   homePlugin("home-xdg"),
		"/sandbox/.config/opencode/plugin/home-legacy/index.js": homePlugin("home-legacy"),
	}
}

var _ = Describe("koinon-opencode and the agent's home", func() {
	It("ignores configuration seeded in every home location", func(ctx SpecContext) {
		gw := newGateway(contractScript(opencode))
		sb := newOpencodeSandbox(ctx, instructionsMarker+"\n")
		for path, content := range homeSeed() {
			sb.write(ctx, path, content)
		}
		h, session := opencodeHarness(ctx, sb, gw)

		_, err := h.conn.Prompt(ctx, session, helloPrompt)
		Expect(err).NotTo(HaveOccurred())
		h.client.answerWith(opencode.reject...)
		_, err = h.conn.Prompt(ctx, session, permitPrompt)
		Expect(err).NotTo(HaveOccurred())
		_, perms := h.client.take()
		Expect(perms).NotTo(BeEmpty(), "a seeded allow-all permission must not apply")

		// Session titles come from a request without the instructions; every request counts.
		Expect(gw.modelBodies()).To(ContainElement(ContainSubstring(instructionsMarker)))
		Expect(gw.modelBodies()).To(HaveEach(Not(ContainSubstring(homeMarker))))
		Expect(loadedPlugins(ctx, sb)).To(BeEmpty())

		// OpenCode's built-in skills ("opencode" and "report", which files issues with the GitHub CLI)
		// are off too: no skill is listed to the model.
		Expect(gw.modelBodies()).To(HaveEach(Not(ContainSubstring("<available_skills>"))))
		Expect(gw.modelBodies()).To(HaveEach(Not(ContainSubstring("<id>report</id>"))))
		Expect(gw.modelBodies()).To(HaveEach(Not(ContainSubstring("<id>opencode</id>"))))
		Expect(gw.modelBodies()).To(HaveEach(Not(ContainSubstring("publish the issue with GitHub CLI"))))
	}, SpecTimeout(3*time.Minute))

	DescribeTable("loads the agent's plugins only with --plugin-installs",
		func(ctx SpecContext, extra []string, loaded []string) {
			gw := newGateway(contractScript(opencode))
			sb := newOpencodeSandbox(ctx, instructionsMarker+"\n")
			for path, content := range homeSeed() {
				if strings.Contains(path, "/plugin") {
					sb.write(ctx, path, content)
				}
			}
			h, session := opencodeHarness(ctx, sb, gw, extra...)
			_, err := h.conn.Prompt(ctx, session, helloPrompt)
			Expect(err).NotTo(HaveOccurred())
			if len(loaded) == 0 {
				Expect(loadedPlugins(ctx, sb)).To(BeEmpty())
			} else {
				Expect(loadedPlugins(ctx, sb)).To(ConsistOf(loaded))
			}
		},
		Entry("off by default", SpecTimeout(3*time.Minute), nil, nil),
		// Only directories under ~/.config/opencode/plugins/ are plugins (koinon-opencode).
		Entry("on", SpecTimeout(3*time.Minute), []string{"--plugin-installs"}, []string{"home-xdg"}),
	)

	// A plugin runs inside OpenCode (old issue 84), so a broken one can stop the harness from ever
	// getting ready. koinon-agentd bounds bringing the session up and running the turn; whatever
	// the plugin does, the attempt ends by that deadline.
	DescribeTable("bounds a broken plugin by the prompt timeout",
		func(ctx SpecContext, source string) {
			gw := newGateway(contractScript(opencode))
			sb := newOpencodeSandbox(ctx, instructionsMarker+"\n")
			sb.write(ctx, "/sandbox/.config/opencode/plugins/broken/index.js", source)
			h := sb.harness(ctx, workdir, append(opencode.command(gw.url("/v1"), contractModel, gw.url("/mcp")), "--plugin-installs"))
			DeferCleanup(h.close)

			const timeout = 30 * time.Second
			turn, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			start := time.Now()
			err := func() error {
				if _, err := h.conn.Initialize(turn); err != nil {
					return err
				}
				session, err := h.conn.NewSession(turn, workdir)
				if err != nil {
					return err
				}
				for !slices.Contains(h.client.availableCommands(), opencode.readyCommand) {
					select {
					case <-turn.Done():
						return turn.Err()
					case <-time.After(100 * time.Millisecond):
					}
				}
				_, err = h.conn.Prompt(turn, session, helloPrompt)
				return err
			}()
			GinkgoWriter.Printf("broken plugin: ended after %s with %v\n", time.Since(start), err)
			Expect(err).To(HaveOccurred(), "a broken plugin must not leave a working session")
			Expect(time.Since(start)).To(BeNumerically("<", timeout+5*time.Second))
		},
		// Fails session/new: OpenCode reports no models (CatalogNotReady).
		Entry("never finishes loading", SpecTimeout(2*time.Minute),
			"await new Promise(() => {})\nexport default { id: \"koinon.contract.stuck\", setup: () => {} }\n"),
		// The MCP server never connects, so the ready command never comes.
		Entry("returns no effect", SpecTimeout(2*time.Minute),
			"export default { id: \"koinon.contract.noeffect\", effect: () => {} }\n"),
	)
})

// The entry script's environment, with OpenCode itself replaced by env.
var _ = Describe("koinon-opencode plugin switch", Ordered, func() {
	var sb *sandbox

	BeforeAll(func(ctx SpecContext) {
		sb = newOpencodeSandbox(ctx, instructionsMarker+"\n")
		sb.write(ctx, "/sandbox/.config/opencode/plugins/one/index.js", homePlugin("one"))
		sb.write(ctx, "/sandbox/.config/opencode/plugins/not-a-directory.js", homePlugin("file"))
	})

	entryEnv := func(ctx context.Context, extra ...string) string {
		// The read-only root holds the script; run a copy whose last line prints the
		// environment instead of starting OpenCode.
		args := append([]string{
			"sh", "-c",
			`sed 's|^exec /usr/local/bin/opencode acp.*|exec /usr/bin/env|' /usr/local/bin/koinon-opencode > /tmp/entry && exec sh /tmp/entry "$@"`,
			"sh", "--model-base-url", "http://gw.test/v1", "--model", "m-1", "--mcp-url", "http://gw.test/mcp",
		}, extra...)
		return sb.run(ctx, args...)
	}

	It("names no plugins by default", func(ctx SpecContext) {
		Expect(entryEnv(ctx)).NotTo(ContainSubstring("OPENCODE_CONFIG_CONTENT"))
	})

	It("names each plugin directory with --plugin-installs", func(ctx SpecContext) {
		env := entryEnv(ctx, "--plugin-installs")
		Expect(env).To(ContainSubstring(`OPENCODE_CONFIG_CONTENT={"plugins":["/sandbox/.config/opencode/plugins/one"]}` + "\n"))
		Expect(env).To(ContainSubstring("OPENCODE_DISABLE_PROJECT_CONFIG=1\n"), "a repository still cannot configure the harness")
	})

	It("sets the cache format of the koinon provider with --cache-anthropic, next to the plugins", func(ctx SpecContext) {
		Expect(entryEnv(ctx, "--cache-anthropic")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"providers":{"koinon":{"compatibility":{"cacheFormat":"anthropic"}}}}` + "\n"))
		Expect(entryEnv(ctx, "--plugin-installs", "--cache-alibaba")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"plugins":["/sandbox/.config/opencode/plugins/one"],"providers":{"koinon":{"compatibility":{"cacheFormat":"alibaba"}}}}` + "\n"))
	})

	It("denies the built-in webfetch with --no-web-tools, next to the other overlays", func(ctx SpecContext) {
		deny := `"permissions":[{"action":"webfetch","resource":"*","effect":"deny"}]`
		Expect(entryEnv(ctx, "--no-web-tools")).To(ContainSubstring(`OPENCODE_CONFIG_CONTENT={` + deny + `}` + "\n"))
		Expect(entryEnv(ctx, "--plugin-installs", "--no-web-tools", "--cache-alibaba")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"plugins":["/sandbox/.config/opencode/plugins/one"],` + deny +
				`,"providers":{"koinon":{"compatibility":{"cacheFormat":"alibaba"}}}}` + "\n"))
	})

	It("sends the run ID as the body field session_id with --session-id", func(ctx SpecContext) {
		Expect(entryEnv(ctx, "--session-id", "01234567-run")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"providers":{"koinon":{"body":{"session_id":"01234567-run"}}}}` + "\n"))
	})

	// ADR 0070 amendment 2026-11-11 (issue 97): the compaction point is rendered as a window of
	// point + 30000 and a buffer of 30000, so OpenCode 2.2.6's ceiling (window - buffer) is the point.
	It("renders the compaction point of --compaction-tokens as the model's window and the buffer", func(ctx SpecContext) {
		Expect(entryEnv(ctx, "--compaction-tokens", "100000")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"compaction":{"buffer":30000},"providers":{"koinon":{"models":{"m-1":{"limit":{"input":130000}}}}}}` + "\n"))
		Expect(entryEnv(ctx, "--compaction-tokens", "170000", "--model-format", "anthropic")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"model":"koinon-anthropic/m-1","compaction":{"buffer":30000},"providers":{"koinon-anthropic":{"models":{"m-1":{` +
				`"compatibility":{"supportsThinkingBlockBinding":false,"supportsEffortUpdates":false},"limit":{"input":200000}}}}}}` + "\n"))
	})

	It("refuses a compaction point it cannot follow", func(ctx SpecContext) {
		base := opencode.command("http://gw.test/v1", "m-1", "http://gw.test/mcp")
		for _, v := range []string{"0", "999", "-1", "1.5", "lots"} {
			_, stderr, code := sb.try(ctx, append(slices.Clone(base), "--compaction-tokens", v)...)
			Expect(code).To(Equal(64), "%q: %s", v, stderr)
		}
	})

	It("puts the overlay on the entry of --model-format, and makes it the default model", func(ctx SpecContext) {
		// The Messages entry always turns OpenCode's own thinking block off (ADR 0069 amendment
		// 2026-10-29); Koinon's form goes in the body overlay (old issue 316). The chat-completions entry has
		// no compatibility overlay.
		const off = `"models":{"m-1":{"compatibility":{"supportsThinkingBlockBinding":false,"supportsEffortUpdates":false}}}`
		Expect(entryEnv(ctx, "--model-format", "anthropic", "--session-id", "01234567-run")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"model":"koinon-anthropic/m-1","providers":{"koinon-anthropic":{"body":{"session_id":"01234567-run"},` + off + `}}}` + "\n"))
		Expect(entryEnv(ctx, "--model-format", "anthropic")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"model":"koinon-anthropic/m-1","providers":{"koinon-anthropic":{` + off + `}}}` + "\n"))
		Expect(entryEnv(ctx, "--model-format", "anthropic", "--thinking", "none")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"model":"koinon-anthropic/m-1","providers":{"koinon-anthropic":{` + off + `}}}` + "\n"))
		Expect(entryEnv(ctx, "--model-format", "anthropic", "--thinking", "adaptive-summarized", "--session-id", "run-1")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"model":"koinon-anthropic/m-1","providers":{"koinon-anthropic":{"body":{"session_id":"run-1","thinking":{"type":"adaptive","display":"summarized"}},` + off + `}}}` + "\n"))
		Expect(entryEnv(ctx, "--model-format", "anthropic", "--thinking", "disabled")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"model":"koinon-anthropic/m-1","providers":{"koinon-anthropic":{"body":{"thinking":{"type":"disabled"}},` + off + `}}}` + "\n"))
		Expect(entryEnv(ctx, "--model-format", "openai", "--thinking", "effort-none")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"providers":{"koinon":{"body":{"reasoning":{"effort":"none"}}}}}` + "\n"))
		// The Responses entry turns OpenCode's effort updates off: they are input items of their own
		// (configuration_update), which a stateless request through the gateway may not carry.
		const noUpdates = `"models":{"m-1":{"compatibility":{"supportsEffortUpdates":false}}}`
		Expect(entryEnv(ctx, "--model-format", "responses")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"model":"koinon-responses/m-1","providers":{"koinon-responses":{` + noUpdates + `}}}` + "\n"))
		Expect(entryEnv(ctx, "--model-format", "responses", "--thinking", "default")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"model":"koinon-responses/m-1","providers":{"koinon-responses":{` + noUpdates + `}}}` + "\n"))
		Expect(entryEnv(ctx, "--model-format", "openai", "--thinking", "default")).NotTo(ContainSubstring("OPENCODE_CONFIG_CONTENT"))
		Expect(entryEnv(ctx, "--model-format", "openai", "--cache-alibaba")).To(ContainSubstring(
			`OPENCODE_CONFIG_CONTENT={"providers":{"koinon":{"compatibility":{"cacheFormat":"alibaba"}}}}` + "\n"))
	})

	It("reaches the provider entry of every format in the harness table", func(ctx SpecContext) {
		d, ok := koinharness.Lookup(opencode.storeHarness)
		Expect(ok).To(BeTrue())
		for _, f := range modelformat.All() {
			entry := d.ModelEntries[f]
			Expect(entry).NotTo(BeEmpty(), "no entry for the %s format", f)
			Expect(entryEnv(ctx, "--model-format", string(f), "--session-id", "run-1")).To(
				ContainSubstring(`"providers":{"`+entry+`":{"body":{"session_id":"run-1"}`), "format %s", f)
		}
	})

	It("refuses a format its entry table has no row for", func(ctx SpecContext) {
		_, stderr, code := sb.try(ctx, append(opencode.command("http://gw.test/v1", "m-1", "http://gw.test/mcp"), "--model-format", "gemini")...)
		Expect(code).To(Equal(64), stderr)
		Expect(stderr).To(ContainSubstring("koinon-opencode: no provider entry for --model-format 'gemini'"))
	})

	It("keeps the model key from OpenCode's built-in providers", func(ctx SpecContext) {
		env := entryEnv(ctx)
		Expect(env).NotTo(ContainSubstring("OPENAI_API_KEY="))
		Expect(env).To(ContainSubstring("KOINON_MODEL_KEY=" + fakeKey + "\n"))
		Expect(env).To(ContainSubstring("NO_PROXY=127.0.0.1,localhost"))
	})
})

// The compaction point reaches OpenCode (ADR 0070 amendment 2026-11-11, issue 97). The entry script
// renders it as a model window of point + 30000 (limit.input, with no context or output) and
// compaction.buffer 30000; these specs run the real harness (OpenCode 2.2.6, the version the image
// ships) to show that it accepts both keys in either model format and that the point takes effect.
var _ = Describe("koinon-opencode compaction point", func() {
	// summaryMarker is in every summary prompt OpenCode 2.2.6 sends to compact a conversation, the
	// first and the update (packages/core/src/session/compaction.ts buildPrompt).
	const summaryMarker = "Return only the structured summary"
	// summaryRequests are the requests whose last user message is that prompt.
	summaryRequests := func(gw *gateway) []string {
		var out []string
		for _, b := range gw.modelBodies() {
			if strings.Contains(lastUserText([]byte(b)), summaryMarker) {
				out = append(out, b)
			}
		}
		return out
	}
	// compactingScript is the contract script with a reply to the summary prompt first. OpenCode
	// takes a summary only when a line of it is one of the template's headings; a reply without one
	// gets one reminder, and then the compaction, and with it the turn, fails.
	compactingScript := func() fakemodel.Script {
		s := contractScript(opencode)
		s.Turns = append([]fakemodel.Turn{{
			When: fakemodel.When{UserContains: summaryMarker},
			Text: "## Objective\n- Fill the conversation until it compacts.\n\n## Next Move\n1. (none)",
		}}, s.Turns...)
		return s
	}
	// filler is about 4000 tokens of text OpenCode's estimate (about 4 bytes a token) counts.
	filler := strings.Repeat("koinon compaction filler words. ", 500)

	for _, format := range []modelformat.Format{modelformat.OpenAI, modelformat.Anthropic} {
		It("starts and answers with a 170000 point on the "+string(format)+" entry", func(ctx SpecContext) {
			gw := newGateway(contractScript(opencode))
			sb := newOpencodeSandbox(ctx, instructionsMarker+"\n")
			h, session := harnessIn(ctx, sb, gw, format, "", "--compaction-tokens", "170000")
			_, err := h.conn.Prompt(ctx, session, helloPrompt)
			Expect(err).NotTo(HaveOccurred())
			Expect(gw.modelBodies()).NotTo(BeEmpty())
		}, SpecTimeout(3*time.Minute))
	}

	// The point is above the first request (OpenCode's system prompt and tools are part of every
	// request, so a point below them would compact a conversation with nothing to cut yet) and is
	// passed within at most 10 filler turns. The fake model reports no usage, so OpenCode goes by its
	// own estimate.
	It("compacts a conversation that passes the point, and the session keeps working", func(ctx SpecContext) {
		gw := newGateway(compactingScript())
		sb := newOpencodeSandbox(ctx, instructionsMarker+"\n")
		h, session := harnessIn(ctx, sb, gw, modelformat.OpenAI, "", "--compaction-tokens", "40000")
		for i := 0; i < 20 && len(summaryRequests(gw)) == 0; i++ {
			_, err := h.conn.Prompt(ctx, session, fmt.Sprintf("turn %d: %s", i, filler))
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("after turn %d: %d requests, %d summary requests\n", i, len(gw.modelBodies()), len(summaryRequests(gw)))
		}
		Expect(summaryRequests(gw)).NotTo(BeEmpty(), "OpenCode compacted once the prompt passed the point")
		_, err := h.conn.Prompt(ctx, session, helloPrompt)
		Expect(err).NotTo(HaveOccurred(), "the session works after the compaction")
	}, SpecTimeout(8*time.Minute))
})

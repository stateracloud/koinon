// SPDX-License-Identifier: Apache-2.0

package e2e_test

// The fault cases of the egress callout (ADR 0139 decisions 2, 5 and 15, slice 1, issues #2002 and #2015). With
// gateway.egressCallout.mode callout, atenet-egress asks koinon-gateway-callout about each request of an actor
// before it connects, also about the calls to Koinon's own listeners: the model, MCP and git. So a fault of the
// callout is a fault of every agent. These cases prove that model, MCP and git calls go on while one copy is
// killed, while one copy is stuck, while the decisions of one copy are held and while the copies roll, and that each
// call is refused when no copy is left.
// The negative controls kill and stop the only copy. The kill must restart the container, which shows that the
// signal reached the serving process; the stop must show failures, else the probe could not see a fault at all. A roll has no such control: with maxUnavailable 0 a roll of one copy keeps a ready copy too.
//
// The probe is the agent's own shell in the actor of a real run (test/fakemodel/scripts/repo-helper.yaml,
// "egress callout probe"): once a second it calls the model listener, the MCP listener and git through the
// egress listener, for 270 s. It prints each window of failed calls with wall-clock times. The kind node and the
// test share one clock (one host), so the windows compare with the times of the faults below.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	agentv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/agent/v1alpha1"
	connectionv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/connection/v1alpha1"
	runv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/run/v1alpha1"
	taskv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/task/v1alpha1"
	templatev1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/template/v1alpha1"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/test/e2e/e2eclient"
)

const (
	// calloutDeployment is the chart's Deployment of the callout (charts/koinon/templates/gateway-egress-callout.yaml).
	calloutDeployment = "koinon-gateway-callout"
	calloutSelector   = "app.kubernetes.io/component=gateway-callout"
	// calloutStopRule is ADR 0139 decision 15: model calls that still fail 30 s after one copy gets stuck stop the
	// design.
	calloutStopRule = 30 * time.Second
	// calloutFaultBudget is the most time a target may fail in a phase in which one copy of two is killed or the
	// copies roll, and the longest recovery after one copy of two gets stuck: atenet-egress's health check of each
	// copy (1 s interval, 2 failures) takes a stuck copy out in about 2 s. Without that health check the recovery
	// waits for the readiness probe, the DNS answer and the liveness restart, and is longer. A harness retries a
	// failed model call, so a short window does not fail a run.
	calloutFaultBudget = 5 * time.Second
	// calloutHeldBudget is the longest recovery after the decisions of one copy of two are held while its process
	// runs: the decision limit (1 s) makes the copy report NOT_SERVING, the next health check (1 s) takes it out, a
	// call that was already sent to it waits for the limit of Substrate (2 s), and the probe's next tick passes. The
	// hold lasts calloutHoldLength, so a copy that stays in the set of hosts recovers only when the hold ends.
	calloutHeldBudget = 8 * time.Second
	calloutHoldLength = 12 * time.Second
	// calloutProbeLength is the probe's DURATION in repo-helper.yaml.
	calloutProbeLength = 270 * time.Second
)

var calloutTargets = []string{"model", "mcp", "git"}

// calloutProbeRequests is the probe agent's request limit: one model call a second for the probe's 270 s, the
// agent's own turns, and room to spare.
const calloutProbeRequests = 1000

// calloutWindow is one window of failed calls of one target, in Unix ms: from the start of the first failed
// call to the start of the next call that passed.
type calloutWindow struct {
	target   string
	from, to int64
}

// calloutPhase is one fault, from the moment the test made it to the moment the callout was whole again.
type calloutPhase struct {
	name     string
	from, to time.Time
}

// calloutResultLine is one line of the probe's result, quoted by the fake model into the agent's reply
// (test/fakemodel/scripts/repo-helper.yaml): t0 and end in Unix ms, the tick count, the window count, and each
// window as start:length in tenths of a second from t0.
var calloutResultLine = regexp.MustCompile(`egress-callout-probe (model|mcp|git) t0=(\d+) end=(\d+) n=(\d+) w=(\d+) out=([0-9:,]*)`)

// egressCalloutE2E runs the fault cases. It skips when the install runs no callout.
func egressCalloutE2E(ctx context.Context, c *e2eclient.Client, org string) {
	GinkgoHelper()
	kubectl := os.Getenv("KOINON_E2E_KUBECTL")
	Expect(kubectl).NotTo(BeEmpty(), "KOINON_E2E_KUBECTL")
	if out, err := exec.CommandContext(ctx, kubectl, "-n", "koinon", "get", "deployment", calloutDeployment, "-o", "name").CombinedOutput(); err != nil {
		Skip(fmt.Sprintf("the install runs no egress callout (gateway.egressCallout.mode off): %s", strings.TrimSpace(string(out))))
	}
	docker, err := exec.LookPath("docker")
	Expect(err).NotTo(HaveOccurred(), "the stuck copy is made with docker exec on the kind node")
	k := func(args ...string) string {
		GinkgoHelper()
		out, err := exec.CommandContext(ctx, kubectl, append([]string{"-n", "koinon"}, args...)...).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "kubectl %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	// Whatever happens, the install ends with two copies, so the specs after this one have their callout.
	DeferCleanup(func(ctx SpecContext) {
		_ = exec.CommandContext(ctx, kubectl, "-n", "koinon", "scale", "deployment", calloutDeployment, "--replicas=2").Run()
		_ = exec.CommandContext(ctx, kubectl, "-n", "koinon", "rollout", "status", "deployment", calloutDeployment, "--timeout=3m").Run()
	})
	whole := func(n int) {
		GinkgoHelper()
		k("rollout", "status", "deployment", calloutDeployment, "--timeout=3m")
		Eventually(func() int { return len(calloutPods(ctx, kubectl)) }, racescale.D(3*time.Minute), time.Second).Should(Equal(n), "%d running and ready copies", n)
	}
	whole(2)

	By("an agent with a Gitea connection, so its git goes through the egress listener")
	agentID := calloutProbeAgent(ctx, c, org)

	By("a task whose agent calls the model, MCP and git once a second for 270 s (repo-helper.yaml, \"egress callout probe\")")
	before := len(fakeGiteaGit(ctx, kubectl))
	res, err := c.Tasks.CreateTask(ctx, &taskv1alpha1.CreateTaskRequest{
		OrgId: org, AgentId: agentID, Title: "Egress callout probe",
		Message: "egress callout probe: call the model, MCP and git while the callout has faults.",
	})
	Expect(err).NotTo(HaveOccurred())
	runID := res.GetRun().GetId()
	w := watchRun(context.WithoutCancel(ctx), c, org, runID, 0)
	Eventually(func() int { return len(fakeGiteaGit(ctx, kubectl)) - before }, racescale.D(8*time.Minute), time.Second).
		Should(BeNumerically(">=", 3), "the probe's git ls-remote reaches the fake Gitea")
	probeStarted := time.Now()
	time.Sleep(10 * time.Second)

	var phases []calloutPhase
	// faultAt, when a fault sets it, is the moment the fault took effect: the recovery of that phase counts from it,
	// not from the kubectl and docker calls that came before.
	var faultAt time.Time
	phase := func(name string, fault func(), heal func()) {
		GinkgoHelper()
		By("fault: " + name)
		p := calloutPhase{name: name, from: time.Now()}
		faultAt = time.Time{}
		fault()
		if !faultAt.IsZero() {
			p.from = faultAt
		}
		heal()
		p.to = time.Now()
		phases = append(phases, p)
		time.Sleep(5 * time.Second)
	}

	// SIGKILL from the kind node: a pod delete, even forced, sends SIGTERM first, and the copy then drains.
	phase("one copy killed", func() {
		calloutKill(ctx, kubectl, docker, calloutPods(ctx, kubectl)[0])
	}, func() {
		time.Sleep(5 * time.Second)
		whole(2)
	})

	var stuck calloutPod
	var stuckRestarts int
	phase("one copy stuck", func() {
		stuck = calloutPods(ctx, kubectl)[0]
		stuckRestarts = calloutRestarts(ctx, kubectl, stuck.name)
		calloutSignal(ctx, docker, stuck, "STOP")
		faultAt = time.Now()
		time.Sleep(calloutStopRule)
	}, func() {
		// The liveness probe fails after about 6 s and the kubelet stops the container: SIGTERM, then SIGKILL at the
		// end of the grace period. A stopped process takes the SIGTERM only at SIGCONT; it then drains (not ready,
		// NOT_SERVING). So the phase ends when the container was restarted and both copies are ready again, else the
		// next phase could pick the draining copy.
		calloutSignalBestEffort(ctx, docker, stuck, "CONT")
		Eventually(func() int { return calloutRestarts(ctx, kubectl, stuck.name) }, racescale.D(2*time.Minute), time.Second).
			Should(BeNumerically(">", stuckRestarts), "the liveness probe did not restart the stuck copy %s", stuck.name)
		whole(2)
	})

	// The decisions of one copy do not end while its process runs: its log is held. The callout writes the log line
	// of each decision before it answers (ADR 0139 decision 12), so a held log holds each decision. The copy must
	// report NOT_SERVING (its decision limit), so atenet-egress takes it out.
	var held calloutPod
	var heldSamples []calloutSample
	var heldRestarts [2]int
	phase("decisions of one copy held", func() {
		held = calloutPods(ctx, kubectl)[0]
		heldRestarts[0] = calloutRestarts(ctx, kubectl, held.name)
		calloutHoldLog(ctx, docker, held)
		faultAt = time.Now()
		// Once a second, the held copy's own view from its node: liveness, readiness and its late decisions.
		for end := faultAt.Add(calloutHoldLength); time.Now().Before(end); time.Sleep(time.Second) {
			heldSamples = append(heldSamples, calloutSampleOf(ctx, docker, held))
		}
	}, func() {
		calloutReleaseLog(ctx, docker, held)
		whole(2)
		// After whole: a restart that the kubelet asked for while the shim was stopped takes effect only now.
		heldRestarts[1] = calloutRestarts(ctx, kubectl, held.name)
	})
	calloutCheckHeld(ctx, kubectl, held, heldSamples, heldRestarts)

	phase("copies rolled", func() {
		k("rollout", "restart", "deployment", calloutDeployment)
	}, func() { whole(2) })

	By("negative control: one copy only")
	k("scale", "deployment", calloutDeployment, "--replicas=1")
	whole(1)
	time.Sleep(5 * time.Second)
	// The kubelet restarts a killed container at once, so the calls of one tick may all miss the gap. calloutKill
	// shows that the kill took effect; the stuck control below shows that the probe sees a refused call.
	phase("negative control: the only copy killed", func() {
		calloutKill(ctx, kubectl, docker, calloutPods(ctx, kubectl)[0])
	}, func() {
		time.Sleep(5 * time.Second)
		whole(1)
	})
	var single calloutPod
	phase("negative control: the only copy stuck", func() {
		single = calloutPods(ctx, kubectl)[0]
		calloutSignal(ctx, docker, single, "STOP")
		time.Sleep(12 * time.Second)
	}, func() { calloutSignalBestEffort(ctx, docker, single, "CONT") })

	var goneFrom, goneTo time.Time
	phase("both copies gone", func() {
		k("scale", "deployment", calloutDeployment, "--replicas=0")
		// Gone means deleted: a terminating copy drains for gateway.egressCallout.drainDelaySeconds and still answers.
		Eventually(func() string { return k("get", "pod", "-l", calloutSelector, "-o", "name") }, racescale.D(2*time.Minute), time.Second).Should(BeEmpty())
		goneFrom = time.Now()
		time.Sleep(12 * time.Second)
		goneTo = time.Now()
	}, func() {
		k("scale", "deployment", calloutDeployment, "--replicas=2")
		whole(2)
	})
	last := phases[len(phases)-1].to
	GinkgoWriter.Printf("   the faults took %s of the probe's %s\n", last.Sub(probeStarted).Round(time.Second), calloutProbeLength)
	Expect(last.Sub(probeStarted)).To(BeNumerically("<", calloutProbeLength-10*time.Second),
		"the faults took longer than the probe runs: make the probe longer in repo-helper.yaml")

	By("the probe ends, and its run succeeds")
	var seq int64
	var kinds []string
	done := w.until(ctx, c, org, runID, 10*time.Minute, &seq, &kinds, func(r *runv1alpha1.Run) bool { return terminal(r.GetState()) })
	Expect(done.GetState()).To(Equal(runv1alpha1.RunState_RUN_STATE_SUCCEEDED), "events: %v", kinds)
	windows, start, end, cut := calloutProbeResult(ctx, c, org, runID)
	Expect(start).To(BeNumerically("<=", phases[0].from.UnixMilli()), "the probe ran before the first fault")
	Expect(end).To(BeNumerically(">=", last.UnixMilli()), "the probe ran after the last fault")
	for _, win := range windows {
		GinkgoWriter.Printf("   probe: %s failed from %s for %s\n", win.target, time.UnixMilli(win.from).Format(time.RFC3339Nano), time.Duration(win.to-win.from)*time.Millisecond)
	}

	By("no target fails before the first fault")
	for _, win := range windows {
		Expect(win.from).To(BeNumerically(">=", phases[0].from.UnixMilli()-1000), "%s failed before any fault: %+v", win.target, win)
	}

	// Each phase is reported first, then the spec fails on every phase that broke its rule, so one run shows all.
	var broken []string
	for _, p := range phases {
		for _, target := range calloutTargets {
			failed := calloutFailedIn(windows, target, p)
			recovery := calloutRecovery(windows, target, p)
			AddReportEntry(fmt.Sprintf("egress callout: %s: %s", p.name, target),
				fmt.Sprintf("failed for %s; recovered %s after the fault", failed, recovery))
			GinkgoWriter.Printf("   %s, %s: failed for %s, recovered %s after the fault\n", p.name, target, failed, recovery)
			switch p.name {
			case "one copy stuck":
				if recovery >= calloutStopRule {
					broken = append(broken, fmt.Sprintf("%s still failed %s after one copy got stuck: this is a stop rule of ADR 0139 (decision 15)", target, recovery))
				} else if recovery >= calloutFaultBudget {
					broken = append(broken, fmt.Sprintf("%s recovered %s after one copy got stuck, more than %s: the health check of atenet-egress did not take the copy out", target, recovery, calloutFaultBudget))
				}
			case "decisions of one copy held":
				if recovery >= calloutHeldBudget {
					broken = append(broken, fmt.Sprintf("%s recovered %s after the decisions of one copy were held, more than %s: the copy did not report NOT_SERVING", target, recovery, calloutHeldBudget))
				}
			case "negative control: the only copy killed":
				// Reported only: see the phase.
			case "negative control: the only copy stuck":
				if failed == 0 {
					broken = append(broken, fmt.Sprintf("%s did not fail while its only callout copy was stuck: the probe cannot see a fault", target))
				}
			case "both copies gone":
				// Each call is refused while no copy is left. A call that started in the 2 s after the last copy
				// went can still be on a connection that is being closed.
				if !calloutCovered(windows, target, goneFrom.Add(2*time.Second), goneTo) {
					broken = append(broken, fmt.Sprintf("a %s call passed while no copy of the callout was left", target))
				}
			default:
				if failed > calloutFaultBudget {
					broken = append(broken, fmt.Sprintf("%s failed for %s in the phase %q", target, failed, p.name))
				}
			}
		}
	}
	Expect(broken).To(BeEmpty(), "phases that broke their rule")

	By("every window of failed calls reached the test")
	// A cut line can hide a failed window from the phases above, so it fails the spec after they were reported.
	Expect(cut).To(BeEmpty(), "windows of failed calls that did not fit in the probe's quoted line, by target")
}

// calloutProbeAgent makes an agent from repo-helper-gitea, bound to the fake Gitea, with a Gitea connection of its
// own: agentd then gives its sandbox the git prefix of the egress listener.
func calloutProbeAgent(ctx context.Context, c *e2eclient.Client, org string) string {
	GinkgoHelper()
	ca, err := os.ReadFile(os.Getenv("KOINON_E2E_FAKEMCP_CA"))
	Expect(err).NotTo(HaveOccurred(), "KOINON_E2E_FAKEMCP_CA: the run CA, which also signs the fake Gitea")
	created, err := c.Connections.CreateGiteaConnection(ctx, &connectionv1alpha1.CreateGiteaConnectionRequest{
		OrgId: org, DisplayName: "Fake Gitea (egress callout)", BaseUrl: fakeGiteaURL,
		ReadToken: fakeGiteaReadToken, WriteToken: fakeGiteaWriteToken, CaBundle: string(ca), Test: true,
	})
	Expect(err).NotTo(HaveOccurred())
	ts, err := c.Templates.ListTemplates(ctx, &templatev1alpha1.ListTemplatesRequest{})
	Expect(err).NotTo(HaveOccurred())
	var tmpl string
	for _, tp := range ts.GetTemplates() {
		if tp.GetSlug() == "repo-helper-gitea" {
			tmpl = tp.GetId()
		}
	}
	Expect(tmpl).NotTo(BeEmpty(), "the repo-helper-gitea template")
	ag, err := c.Agents.CreateAgentFromTemplate(ctx, &agentv1alpha1.CreateAgentFromTemplateRequest{
		OrgId: org, TemplateId: tmpl, DisplayName: "Egress callout probe", Harness: harness.OpenCode,
		Grants: []*agentv1alpha1.GrantBinding{{Connector: "gitea", ConnectionId: created.GetConnection().GetId(), Repositories: []string{fakeGiteaRepo}}},
	})
	Expect(err).NotTo(HaveOccurred())
	// The probe calls the model once a second through the agent's key, and each call counts against the run's
	// request limit (the template's). At 80 % of it agentd would cancel the probe's turn with a wrap-up prompt.
	// The other limits stay the template's: the update replaces all of them.
	limits := proto.Clone(ag.GetAgent().GetRunLimits()).(*templatev1alpha1.RunLimits)
	if limits == nil {
		limits = &templatev1alpha1.RunLimits{}
	}
	limits.MaxModelRequests = calloutProbeRequests
	up, err := c.Agents.UpdateAgent(ctx, &agentv1alpha1.UpdateAgentRequest{
		OrgId: org, AgentId: ag.GetAgent().GetId(), BaseVersion: ag.GetAgent().GetLatestVersion(),
		Definition: &agentv1alpha1.AgentDefinition{RunLimits: limits},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"run_limits"}},
	})
	Expect(err).NotTo(HaveOccurred())
	act, err := c.Agents.ActivateAgent(ctx, &agentv1alpha1.ActivateAgentRequest{
		OrgId: org, AgentId: up.GetAgent().GetId(), Version: up.GetAgent().GetLatestVersion(),
	})
	Expect(err).NotTo(HaveOccurred())
	return act.GetAgent().GetId()
}

// calloutProbeResult reads the probe's windows and its start and end (Unix ms) from the run's stored events. Run
// events keep no tool output, so the agent's replies carry the probe's result lines. cut is, per target, the number
// of windows that did not fit in its 200-byte line: the phases are still reported, then the spec fails on it.
func calloutProbeResult(ctx context.Context, c *e2eclient.Client, org, runID string) ([]calloutWindow, int64, int64, map[string]int) {
	GinkgoHelper()
	var text strings.Builder
	w := watchRun(ctx, c, org, runID, 0)
	timeout := time.After(racescale.D(time.Minute))
drain:
	for {
		select {
		case msg, ok := <-w.items:
			if !ok {
				break drain
			}
			if ev := msg.GetEvent(); ev != nil && ev.GetKind() == "acp.agent_message_chunk" {
				calloutTexts(&text, ev.GetPayload().AsMap())
			}
		case <-timeout:
			Fail("the run's event stream did not end within a minute after the run finished")
		}
	}
	found := map[string]bool{}
	cut := map[string]int{}
	var out []calloutWindow
	var start, end int64
	for _, m := range calloutResultLine.FindAllStringSubmatch(text.String(), -1) {
		target := m[1]
		if found[target] {
			continue
		}
		found[target] = true
		t0, _ := strconv.ParseInt(m[2], 10, 64)
		e, _ := strconv.ParseInt(m[3], 10, 64)
		start, end = t0, e
		want, _ := strconv.Atoi(m[5])
		var got int
		for _, win := range strings.Split(m[6], ",") {
			from, length, ok := strings.Cut(win, ":")
			if !ok {
				continue
			}
			f, _ := strconv.ParseInt(from, 10, 64)
			l, _ := strconv.ParseInt(length, 10, 64)
			out = append(out, calloutWindow{target: target, from: t0 + f*100, to: t0 + (f+l)*100})
			got++
		}
		if got < want {
			cut[target] = want - got
		}
	}
	for _, target := range calloutTargets {
		Expect(found).To(HaveKey(target), "no reply of the agent quotes the probe's %s line: %s", target, text.String())
	}
	return out, start, end, cut
}

// calloutTexts appends every string under a "text" key of v, in order: the text of an agent message chunk.
func calloutTexts(b *strings.Builder, v any) {
	switch x := v.(type) {
	case map[string]any:
		if t, ok := x["text"].(string); ok {
			b.WriteString(t)
		}
		for k, e := range x {
			if k != "text" {
				calloutTexts(b, e)
			}
		}
	case []any:
		for _, e := range x {
			calloutTexts(b, e)
		}
	}
}

// calloutFailedIn is how long target failed within the phase.
func calloutFailedIn(windows []calloutWindow, target string, p calloutPhase) time.Duration {
	var total int64
	for _, w := range windows {
		if w.target != target {
			continue
		}
		from, to := max(w.from, p.from.UnixMilli()), min(w.to, p.to.UnixMilli())
		if to > from {
			total += to - from
		}
	}
	return time.Duration(total) * time.Millisecond
}

// calloutRecovery is the time from the fault to the end of the last window of target that began in the phase, or 0
// when target did not fail in it.
func calloutRecovery(windows []calloutWindow, target string, p calloutPhase) time.Duration {
	var last int64
	for _, w := range windows {
		if w.target == target && w.to > p.from.UnixMilli() && w.from < p.to.UnixMilli() {
			last = max(last, w.to)
		}
	}
	if last == 0 {
		return 0
	}
	return time.Duration(last-p.from.UnixMilli()) * time.Millisecond
}

// calloutCovered reports whether target failed for the whole of [from, to]: no call of the probe passed in it.
func calloutCovered(windows []calloutWindow, target string, from, to time.Time) bool {
	f, t := from.UnixMilli(), to.UnixMilli()
	for _, w := range windows {
		if w.target == target && w.from <= f && w.to >= t {
			return true
		}
	}
	return false
}

// calloutPod is a running copy of the callout: its pod, its node and its container.
type calloutPod struct{ name, node, ip, container string }

// calloutPods lists the running and ready copies that are not being deleted.
func calloutPods(ctx context.Context, kubectl string) []calloutPod {
	GinkgoHelper()
	out, err := exec.CommandContext(ctx, kubectl, "-n", "koinon", "get", "pod", "-l", calloutSelector, "-o",
		`jsonpath={range .items[*]}{.metadata.name} {.spec.nodeName} {.status.phase} {.status.podIP} {.status.containerStatuses[0].containerID} {.status.containerStatuses[0].ready} {.metadata.deletionTimestamp}{"\n"}{end}`).CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "kubectl get pod -l %s: %s", calloutSelector, out)
	var pods []calloutPod
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(line)
		if len(f) != 6 || f[2] != "Running" || f[5] != "true" {
			continue // not running or not ready yet, or with a deletionTimestamp
		}
		_, id, ok := strings.Cut(f[4], "://")
		if !ok {
			continue
		}
		pods = append(pods, calloutPod{name: f[0], node: f[1], ip: f[3], container: id})
	}
	return pods
}

// calloutRestarts is the restart count of the pod's container.
func calloutRestarts(ctx context.Context, kubectl, pod string) int {
	GinkgoHelper()
	out, err := exec.CommandContext(ctx, kubectl, "-n", "koinon", "get", "pod", pod, "-o",
		"jsonpath={.status.containerStatuses[0].restartCount}").CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "kubectl get pod %s: %s", pod, out)
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	Expect(err).NotTo(HaveOccurred(), "restartCount of %s: %q", pod, out)
	return n
}

// calloutSample is what the held copy reports at one moment: the HTTP status of /healthz and /readyz, and its
// gauge koinon_egress_callout_late_decisions ("" when the metrics did not answer).
type calloutSample struct {
	at                    time.Time
	healthz, readyz, late string
}

func (s calloutSample) String() string {
	return fmt.Sprintf("%s healthz=%s readyz=%s late=%s", s.at.Format("15:04:05.000"), s.healthz, s.readyz, s.late)
}

// calloutSampleOf asks the copy from its node, as the kubelet does: one docker exec, three requests of at most 1 s.
func calloutSampleOf(ctx context.Context, docker string, p calloutPod) calloutSample {
	script := `code() { curl -s -o /dev/null -m 1 -w '%{http_code}' "$1" || true; }
echo "$(code http://` + p.ip + `:15021/healthz) $(code http://` + p.ip + `:15021/readyz) $(curl -s -m 1 http://` + p.ip + `:15020/metrics | sed -n 's/^koinon_egress_callout_late_decisions //p')"`
	s := calloutSample{at: time.Now()}
	out, err := exec.CommandContext(ctx, docker, "exec", p.node, "sh", "-c", script).CombinedOutput()
	if err != nil {
		s.healthz = fmt.Sprintf("error(%v: %s)", err, strings.TrimSpace(string(out)))
		return s
	}
	f := strings.Fields(string(out))
	for i, v := range []*string{&s.healthz, &s.readyz, &s.late} {
		if i < len(f) {
			*v = f[i]
		}
	}
	return s
}

// calloutCheckHeld checks the held phase from the copy's own side: a decision reached it and went over its limit
// (else the phase tested nothing), it reported not ready, and it was not restarted. On a failure it gives the
// samples, the pod's events and the end of its log.
func calloutCheckHeld(ctx context.Context, kubectl string, p calloutPod, samples []calloutSample, restarts [2]int) {
	GinkgoHelper()
	var lines []string
	late, notReady := false, false
	for _, s := range samples {
		lines = append(lines, s.String())
		if n, err := strconv.ParseFloat(s.late, 64); err == nil && n >= 1 {
			late = true
		}
		if s.readyz == "503" {
			notReady = true
		}
	}
	timeline := strings.Join(lines, "\n")
	GinkgoWriter.Printf("   held copy %s, restarts %d before and %d after the hold:\n%s\n", p.name, restarts[0], restarts[1], timeline)
	AddReportEntry("egress callout: held copy samples", timeline)
	diag := func() string {
		ev, _ := exec.CommandContext(ctx, kubectl, "-n", "koinon", "get", "events", "--field-selector",
			"involvedObject.name="+p.name, "-o", "custom-columns=TIME:.lastTimestamp,REASON:.reason,MESSAGE:.message").CombinedOutput()
		logs, _ := exec.CommandContext(ctx, kubectl, "-n", "koinon", "logs", p.name, "--tail=20").CombinedOutput()
		prev, _ := exec.CommandContext(ctx, kubectl, "-n", "koinon", "logs", p.name, "--previous", "--tail=20").CombinedOutput()
		return fmt.Sprintf("samples:\n%s\nevents:\n%s\nlog (last 20 lines):\n%s\nprevious log (last 20 lines):\n%s", timeline, ev, logs, prev)
	}
	Expect(late).To(BeTrue(), "no decision of the held copy went over its limit, so the phase tested nothing\n%s", diag())
	Expect(notReady).To(BeTrue(), "the held copy never reported not ready\n%s", diag())
	Expect(restarts[1]).To(Equal(restarts[0]), "the held copy was restarted during the hold\n%s", diag())
}

// calloutKill sends SIGKILL to the copy and waits until its container was restarted, which shows that the kill
// reached the serving process.
func calloutKill(ctx context.Context, kubectl, docker string, p calloutPod) {
	GinkgoHelper()
	restarts := func() int { return calloutRestarts(ctx, kubectl, p.name) }
	before := restarts()
	calloutSignal(ctx, docker, p, "KILL")
	Eventually(restarts, racescale.D(30*time.Second), 200*time.Millisecond).Should(BeNumerically(">", before),
		"the container of %s was not restarted after SIGKILL", p.name)
}

// calloutSignal sends sig to the process of the pod's container, from its kind node: crictl gives the process ID
// in the node's PID namespace. The image has no shell, so kubectl exec cannot send it.
func calloutSignal(ctx context.Context, docker string, p calloutPod, sig string) {
	GinkgoHelper()
	Expect(calloutSignalErr(ctx, docker, p, sig)).To(Succeed(), "kill -%s in %s", sig, p.name)
}

func calloutSignalBestEffort(ctx context.Context, docker string, p calloutPod, sig string) {
	if err := calloutSignalErr(ctx, docker, p, sig); err != nil {
		GinkgoWriter.Printf("   kill -%s in %s: %v (the container was restarted)\n", sig, p.name, err)
	}
}

func calloutSignalErr(ctx context.Context, docker string, p calloutPod, sig string) error {
	pid, err := calloutPID(ctx, docker, p)
	if err != nil {
		return err
	}
	if out, err := exec.CommandContext(ctx, docker, "exec", p.node, "kill", "-"+sig, pid).CombinedOutput(); err != nil {
		return fmt.Errorf("kill: %w: %s", err, out)
	}
	return nil
}

// calloutPID is the process ID of the pod's container in the node's PID namespace.
func calloutPID(ctx context.Context, docker string, p calloutPod) (string, error) {
	pid, err := exec.CommandContext(ctx, docker, "exec", p.node, "crictl", "inspect", "--output", "go-template",
		"--template", "{{.info.pid}}", p.container).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("crictl inspect %s: %w: %s", p.container, err, pid)
	}
	return strings.TrimSpace(string(pid)), nil
}

// calloutHoldLog holds the log of the copy while its process runs: it stops the container's shim, which reads the
// pipe of the process's standard error and standard output, and fills both pipes. The next log line of the process
// then waits. The fill writes in blocks of 4096 bytes without blocking (each such write to a pipe is whole or not at
// all), so dd ends with EAGAIN when a pipe is full; a pipe that takes 1 MiB has a reader that still reads, and the
// hold fails.
func calloutHoldLog(ctx context.Context, docker string, p calloutPod) {
	GinkgoHelper()
	pid, err := calloutPID(ctx, docker, p)
	Expect(err).NotTo(HaveOccurred())
	stat, err := exec.CommandContext(ctx, docker, "exec", p.node, "cat", "/proc/"+pid+"/stat").CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "stat of %s: %s", pid, stat)
	// The fields after the command name, which ends with ") ": state, then the parent's process ID.
	_, rest, ok := strings.Cut(string(stat), ") ")
	f := strings.Fields(rest)
	Expect(ok && len(f) > 1).To(BeTrue(), "stat of %s: %s", pid, stat)
	shim := f[1]
	comm, err := exec.CommandContext(ctx, docker, "exec", p.node, "cat", "/proc/"+shim+"/comm").CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "comm of %s: %s", shim, comm)
	Expect(string(comm)).To(HavePrefix("containerd-shim"), "the parent of the callout process is not its shim")
	DeferCleanup(func(ctx SpecContext) {
		_ = exec.CommandContext(ctx, docker, "exec", p.node, "kill", "-CONT", shim).Run()
	})
	out, err := exec.CommandContext(ctx, docker, "exec", p.node, "kill", "-STOP", shim).CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "kill -STOP %s: %s", shim, out)
	for _, fd := range []string{"1", "2"} {
		out, err := exec.CommandContext(ctx, docker, "exec", p.node, "sh", "-c",
			`head -c 1048576 /dev/zero | tr '\0' '\n' | dd of=/proc/`+pid+`/fd/`+fd+` bs=4096 oflag=nonblock iflag=fullblock 2>&1`).CombinedOutput()
		Expect(err).To(HaveOccurred(), "fd %s of %s took 1 MiB: its reader still reads, so the log is not held: %s", fd, p.name, out)
		Expect(string(out)).To(ContainSubstring("Resource temporarily unavailable"), "fd %s of %s: %s", fd, p.name, out)
	}
	calloutShim[p.name] = shim
}

// calloutShim is the stopped shim of each held copy, by pod.
var calloutShim = map[string]string{}

// calloutReleaseLog continues the shim of a held copy; it reads the pipes again, and the held decisions end.
func calloutReleaseLog(ctx context.Context, docker string, p calloutPod) {
	GinkgoHelper()
	shim, ok := calloutShim[p.name]
	Expect(ok).To(BeTrue(), "no held log for %s", p.name)
	out, err := exec.CommandContext(ctx, docker, "exec", p.node, "kill", "-CONT", shim).CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "kill -CONT %s: %s", shim, out)
	delete(calloutShim, p.name)
}

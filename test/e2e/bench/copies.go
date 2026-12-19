// SPDX-License-Identifier: Apache-2.0

package bench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Copy is one running pod of a Deployment: a copy in the words of ADR 0139 (decision 5, slice 1: "a killed copy,
// a stuck copy and a rollout").
type Copy struct {
	Namespace string
	Pod       string
	// Node is the kind node, which is also the name of its docker container.
	Node string
	// Container and ContainerID name the container that the helpers act on: the first of the pod.
	Container    string
	ContainerID  string
	RestartCount int
	Ready        bool
}

type podList struct {
	Items []struct {
		Metadata struct {
			Name              string  `json:"name"`
			DeletionTimestamp *string `json:"deletionTimestamp"`
		} `json:"metadata"`
		Spec struct {
			NodeName   string `json:"nodeName"`
			Containers []struct {
				Name string `json:"name"`
			} `json:"containers"`
		} `json:"spec"`
		Status struct {
			Phase             string `json:"phase"`
			ContainerStatuses []struct {
				Name         string `json:"name"`
				ContainerID  string `json:"containerID"`
				RestartCount int    `json:"restartCount"`
				Ready        bool   `json:"ready"`
			} `json:"containerStatuses"`
		} `json:"status"`
	} `json:"items"`
}

// Copies lists the running pods of a Deployment, by pod name. A pod that is being deleted is left out.
func (k Kube) Copies(ctx context.Context, namespace, deployment string) ([]Copy, error) {
	raw, err := k.kubectl(ctx, "-n", namespace, "get", "deployment", deployment, "-o", "jsonpath={.spec.selector.matchLabels}")
	if err != nil {
		return nil, err
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(raw), &labels); err != nil || len(labels) == 0 {
		return nil, fmt.Errorf("bench: the selector of %s/%s: %q", namespace, deployment, raw)
	}
	sel := make([]string, 0, len(labels))
	for k, v := range labels {
		sel = append(sel, k+"="+v)
	}
	sort.Strings(sel)
	raw, err = k.kubectl(ctx, "-n", namespace, "get", "pods", "-l", strings.Join(sel, ","), "-o", "json")
	if err != nil {
		return nil, err
	}
	var pods podList
	if err := json.Unmarshal([]byte(raw), &pods); err != nil {
		return nil, fmt.Errorf("bench: pods of %s/%s: %w", namespace, deployment, err)
	}
	var out []Copy
	for _, p := range pods.Items {
		if p.Metadata.DeletionTimestamp != nil || p.Status.Phase != "Running" || len(p.Spec.Containers) == 0 {
			continue
		}
		c := Copy{Namespace: namespace, Pod: p.Metadata.Name, Node: p.Spec.NodeName, Container: p.Spec.Containers[0].Name}
		for _, s := range p.Status.ContainerStatuses {
			if s.Name == c.Container {
				_, id, _ := strings.Cut(s.ContainerID, "://")
				c.ContainerID, c.RestartCount, c.Ready = id, s.RestartCount, s.Ready
			}
		}
		if c.ContainerID != "" {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Pod < out[j].Pod })
	return out, nil
}

// One returns one running copy of a Deployment: the first by pod name.
func (k Kube) One(ctx context.Context, namespace, deployment string) (Copy, error) {
	cs, err := k.Copies(ctx, namespace, deployment)
	if err != nil {
		return Copy{}, err
	}
	if len(cs) == 0 {
		return Copy{}, fmt.Errorf("bench: %s/%s has no running copy", namespace, deployment)
	}
	return cs[0], nil
}

// nodeScript is the shell that runs on the kind node, with CID set to the container ID. It finds the PID of the
// container's first process with crictl. The freezer of cgroup v2 stops every process of the container at once, as
// a stuck process looks from outside: the TCP port stays open and nothing answers. On cgroup v1 it falls back to
// SIGSTOP and SIGCONT of the first process. A thaw of a container that is gone (a liveness probe or a kill ended it
// while it was stopped) succeeds: nothing of it is stopped any more.
const nodeScript = `set -eu
if ! pid=$(crictl inspect -o go-template --template '{{.info.pid}}' "$CID" 2>/dev/null); then
	# Only "not found" means gone; any other error of crictl is an error.
	if crictl inspect "$CID" 2>&1 | grep -qi 'not found'; then pid=0; else crictl inspect "$CID" >&2 || true; exit 1; fi
fi
if [ "$pid" = 0 ] && [ "$1" = thaw ]; then echo "$CID is gone: nothing to thaw" >&2; exit 0; fi
case "$pid" in '' | *[!0-9]* | 0) echo "no pid for $CID: $pid" >&2; exit 1 ;; esac
cg=/sys/fs/cgroup$(sed -n 's/^0:://p' /proc/"$pid"/cgroup)
case "$1" in
freeze) if [ -w "$cg/cgroup.freeze" ]; then echo 1 >"$cg/cgroup.freeze"; else kill -STOP "$pid"; fi ;;
thaw) if [ -w "$cg/cgroup.freeze" ]; then echo 0 >"$cg/cgroup.freeze"; else kill -CONT "$pid"; fi ;;
kill) kill -KILL "$pid" ;;
*) echo "unknown action $1" >&2; exit 2 ;;
esac
`

func (k Kube) onNode(ctx context.Context, c Copy, action string) error {
	if c.Node == "" || c.ContainerID == "" {
		return fmt.Errorf("bench: copy %s/%s has no node or container", c.Namespace, c.Pod)
	}
	_, err := run(ctx, "", k.docker(), "exec", "-e", "CID="+c.ContainerID, c.Node, "sh", "-c", nodeScript, "bench", action)
	return err
}

// Stop makes one copy stuck: all its processes stop, and its connections stay open with no answer. resume makes
// it go on. Call resume in every case, also when the spec fails (DeferCleanup): a stuck copy that is left stuck
// breaks the specs after it. A stuck copy fails its readiness probe after the probe's period and threshold, and
// the Service then stops sending it new connections.
func (k Kube) Stop(ctx context.Context, c Copy) (resume func(context.Context) error, err error) {
	if err := k.onNode(ctx, c, "freeze"); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error { return k.onNode(ctx, c, "thaw") }, nil
}

// Delay stops one copy now and lets it go on after d, so that the copy answers late. It returns once the copy is
// stopped; the channel gives the result of the resume, after d. The copy goes on also when ctx ends first: a stuck
// copy must not outlive the spec.
func (k Kube) Delay(ctx context.Context, c Copy, d time.Duration) (<-chan error, error) {
	resume, err := k.Stop(ctx, c)
	if err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		done <- resume(rctx)
	}()
	return done, nil
}

// Kill ends the first process of one copy with SIGKILL, as a crash does. The pod stays, and the kubelet starts
// the container again (RestartCount goes up by one). Use WaitRestarted to wait for it.
func (k Kube) Kill(ctx context.Context, c Copy) error {
	return k.onNode(ctx, c, "kill")
}

// WaitRestarted waits until the container of the copy restarted after a Kill and is ready again.
func (k Kube) WaitRestarted(ctx context.Context, c Copy, deployment string, timeout time.Duration) (Copy, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		cs, err := k.Copies(ctx, c.Namespace, deployment)
		if err == nil {
			for _, n := range cs {
				if n.Pod == c.Pod && n.RestartCount > c.RestartCount && n.Ready {
					return n, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return Copy{}, fmt.Errorf("bench: %s/%s did not restart and become ready: %w", c.Namespace, c.Pod, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// Roll restarts each copy of a Deployment, one after the other as its strategy says, and waits for the rollout.
func (k Kube) Roll(ctx context.Context, namespace, deployment string, timeout time.Duration) error {
	if _, err := k.kubectl(ctx, "-n", namespace, "rollout", "restart", "deployment/"+deployment); err != nil {
		return err
	}
	_, err := k.kubectl(ctx, "-n", namespace, "rollout", "status", "deployment/"+deployment, "--timeout="+timeout.String())
	return err
}

// Scale sets the replicas of a Deployment to n and waits for the rollout. restore sets the replicas back and waits
// again; it does nothing on a second call.
func (k Kube) Scale(ctx context.Context, namespace, deployment string, n int, timeout time.Duration) (restore func(context.Context) error, err error) {
	old, err := k.kubectl(ctx, "-n", namespace, "get", "deployment", deployment, "-o", "jsonpath={.spec.replicas}")
	if err != nil {
		// Nothing was changed: restore has nothing to do.
		return func(context.Context) error { return nil }, err
	}
	set := func(ctx context.Context, replicas string) error {
		if _, err := k.kubectl(ctx, "-n", namespace, "scale", "deployment/"+deployment, "--replicas="+replicas); err != nil {
			return err
		}
		_, err := k.kubectl(ctx, "-n", namespace, "rollout", "status", "deployment/"+deployment, "--timeout="+timeout.String())
		return err
	}
	done := false
	restore = func(ctx context.Context) error {
		if done {
			return nil
		}
		if err := set(ctx, strings.TrimSpace(old)); err != nil {
			return err
		}
		done = true
		return nil
	}
	// A failed scale or rollout wait still gives restore: the replicas can be changed already.
	return restore, set(ctx, fmt.Sprint(n))
}

// StopAll stops each running copy of a Deployment (no answer at all, ADR 0139 decision 2). resume lets each go on
// and returns the errors of all. A copy that the kubelet ended while it was stopped (a failed liveness probe) counts
// as resumed: its new container was never stopped. When a stop fails after others, StopAll resumes the stopped
// copies and also gives resume with the error; call it in every case where it is not nil.
func (k Kube) StopAll(ctx context.Context, namespace, deployment string) (resume func(context.Context) error, err error) {
	cs, err := k.Copies(ctx, namespace, deployment)
	if err != nil {
		return nil, err
	}
	if len(cs) == 0 {
		return nil, fmt.Errorf("bench: %s/%s has no running copy", namespace, deployment)
	}
	var resumes []func(context.Context) error
	all := func(ctx context.Context) error {
		var errs []error
		for _, r := range resumes {
			errs = append(errs, r(ctx))
		}
		return errors.Join(errs...)
	}
	for _, c := range cs {
		r, err := k.Stop(ctx, c)
		if err != nil {
			// The copies stopped before stay in resume, so the caller can try again when this resume fails.
			return all, errors.Join(err, all(ctx))
		}
		resumes = append(resumes, r)
	}
	return all, nil
}

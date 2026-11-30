// SPDX-License-Identifier: Apache-2.0

package drill_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
)

// A failed spec leaves what the run needs to be read afterwards: the installs are removed at the end of
// the suite, so by the time run.sh looks the pods and their logs are gone. The dump is best effort and
// never fails a spec; it goes to $KOINON_DRILL_OUT/diag-<step>.txt.
var _ = JustAfterEach(func() {
	rep := CurrentSpecReport()
	if !rep.Failed() || src.kube == nil || dst.kube == nil || top == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var b strings.Builder
	section := func(title, body string, err error) {
		fmt.Fprintf(&b, "\n===== %s\n%s\n", title, strings.TrimSpace(body))
		if err != nil {
			fmt.Fprintf(&b, "(error: %v)\n", err)
		}
	}
	for _, w := range []struct {
		s  *side
		ns string
	}{{&src, top.Source.Namespace}, {&src, top.FakesNamespace}, {&dst, top.Target.Namespace}, {&dst, top.FakesNamespace}} {
		k, ns := w.s.kube, w.ns
		if k == nil {
			continue
		}
		where := ns + " (" + w.s.role + " cluster)"
		if out, err := k.Kubectl(ctx, "get", "namespace", ns, "-o", "name"); err != nil || out == "" {
			continue // not created yet
		}
		out, err := k.Kubectl(ctx, "-n", ns, "get", "pods", "-o", "wide")
		section("pods "+where, out, err)
		out, err = k.Kubectl(ctx, "-n", ns, "get", "events", "--sort-by=.lastTimestamp")
		section("events "+where, out, err)
		names, _ := k.Kubectl(ctx, "-n", ns, "get", "pods", "-o", "name")
		for _, p := range strings.Fields(names) {
			out, err := k.Kubectl(ctx, "-n", ns, "logs", p, "--all-containers", "--prefix", "--tail=120")
			section("logs "+where+" "+p, out, err)
		}
	}
	if src.in.Namespace != "" && src.kube != nil {
		for _, q := range []string{
			"SELECT to_jsonb(r) FROM (SELECT * FROM runs ORDER BY id DESC LIMIT 5) r",
			"SELECT run_id || ' ' || seq || ' ' || kind || ' ' || left(payload::text, 300) FROM run_events ORDER BY created_at DESC LIMIT 40",
			"SELECT status || ':' || count(*) FROM dbos.workflow_status GROUP BY status",
		} {
			out, err := src.kube.SQL(ctx, src.in.Namespace, src.in.Release, q)
			section("source sql: "+q, out, err)
		}
	}
	if dst.in.Namespace != "" && dst.kube != nil {
		for _, q := range []string{
			"SELECT workflow_uuid || ' ' || status || ' ' || created_at FROM dbos.workflow_status WHERE workflow_uuid LIKE 'trigger-fire:%' ORDER BY created_at",
			"SELECT status || ':' || count(*) FROM dbos.workflow_status GROUP BY status",
		} {
			out, err := dst.kube.SQL(ctx, dst.in.Namespace, dst.in.Release, q)
			section("target sql: "+q, out, err)
		}
	}
	var ids []string
	for _, l := range rep.Labels() {
		if l != "step" {
			ids = append(ids, l)
		}
	}
	step := strings.Join(ids, "-")
	if step == "" {
		step = "suite"
	}
	_ = os.WriteFile(filepath.Join(outDir, "diag-"+step+".txt"), []byte(b.String()), 0o600)
})

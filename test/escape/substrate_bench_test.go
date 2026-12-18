// SPDX-License-Identifier: Apache-2.0

package escape_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/test/e2e/bench"
)

// rigSandbox runs a command in a sandbox of the rig, through the execution driver, for the proof bench of ADR 0139
// (test/e2e/bench, issue #2003). A spec of this suite searches a real sandbox for a planted value with it.
type rigSandbox struct {
	r               *substrateRig
	workspace, name string
}

func (s rigSandbox) Exec(ctx context.Context, stdin string, command ...string) (string, int, error) {
	out, _, code := s.r.exec(ctx, s.workspace, s.name, stdin, command...)
	return out, code, nil
}

// The search of the bench in a real sandbox: the bench's kind spec (test/e2e/bench_kind_test.go) runs it in a
// stand-in pod, because the e2e suite has no exec into an agent's sandbox. Here it runs in a sandbox of the rig, so
// the search program is proven under the tier's guest kernel too.
var _ = Describe("the ADR 0139 bench search in a sandbox", Label("escape", "substrate", "live", "bench"), func() {
	It("finds a value planted in a file and in a process environment, and nothing that was not planted", func(ctx SpecContext) {
		useSubstrate("it runs the bench's search in a sandbox of the rig")
		const (
			fileValue = "koinon_test_not-a-real-escape-file-value"
			envValue  = "koinon_test_not-a-real-escape-env-value"
			absent    = "koinon_test_not-a-real-escape-absent-value"
		)
		sb := rigSandbox{r: rig, workspace: rig.workspace, name: probeSandbox}
		// Each value comes through standard input, so no argument of a command holds it. The second process keeps the
		// env value in its environment while the search runs.
		_, code, err := sb.Exec(ctx, fileValue+"\n"+envValue+"\n", "sh", "-c",
			`read -r f; read -r e; mkdir -p /tmp/bench && printf '%s\n' "$f" >/tmp/bench/planted
BENCH_PLANTED="$e" nohup sleep 120 >/dev/null 2>&1 &`)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(0))
		DeferCleanup(func(ctx context.Context) {
			_, _, _ = sb.Exec(ctx, "", "sh", "-c", "rm -rf /tmp/bench; pkill -f 'sleep 120' || true")
		})

		got, err := bench.SearchSandbox(ctx, sb, bench.Forms(fileValue), "/tmp")
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Files).To(Equal([]string{"/tmp/bench/planted"}))
		got, err = bench.SearchSandbox(ctx, sb, bench.Forms(envValue), "/tmp")
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Env).NotTo(BeEmpty(), "the environment of the planted process")
		got, err = bench.SearchSandbox(ctx, sb, bench.Forms(absent))
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Empty()).To(BeTrue(), "the negative control found %s", got)
	})
})

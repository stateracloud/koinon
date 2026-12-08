// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/gitenv"
)

var _ = Describe("MainTags", func() {
	It("finds the tags that a committed file names as a whole word, at the given ref only", func() {
		dir := GinkgoT().TempDir()
		git := func(args ...string) {
			out, err := gitenv.Command(context.Background(), dir, dir, args...).CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
		git("init", "-q", "-b", "main")
		Expect(os.WriteFile(filepath.Join(dir, "ci.yml"), []byte("image: ghcr.io/x/koinon/sandbox:dev-abc123\nother: dev-abc1234567 go1.27-deadbeef00\n"), 0o600)).To(Succeed())
		git("add", ".")
		git("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "one")
		// Not committed: the ref, not the work tree, is what counts.
		Expect(os.WriteFile(filepath.Join(dir, "wip.txt"), []byte("probe-wip\n"), 0o600)).To(Succeed())

		// MainTags runs git itself; the test's git settings come through the environment.
		for _, kv := range gitenv.Env(dir) {
			k, v, _ := strings.Cut(kv, "=")
			GinkgoT().Setenv(k, v)
		}
		got, err := MainTags(context.Background(), dir, "main", []string{"dev-abc123", "dev-abc", "probe-wip", "go1.27-deadbee"})
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(map[string]bool{"dev-abc123": true}))
	})

	It("fails on a ref that does not exist, so that no delete runs", func() {
		dir := GinkgoT().TempDir()
		out, err := gitenv.Command(context.Background(), dir, dir, "init", "-q").CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		for _, kv := range gitenv.Env(dir) {
			k, v, _ := strings.Cut(kv, "=")
			GinkgoT().Setenv(k, v)
		}
		_, err = MainTags(context.Background(), dir, "no-such-ref", []string{"dev-x"})
		Expect(err).To(HaveOccurred())
	})
})

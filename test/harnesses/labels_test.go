// SPDX-License-Identifier: Apache-2.0

package harnesses_test

import (
	"os"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs read the Dockerfile and the release script. They need no Docker: the built image's
// labels are the Dockerfile's LABEL lines plus the release script's --label flags (#1182).
var _ = Describe("harness image base and labels", func() {
	var dockerfile string

	BeforeEach(func() {
		b, err := os.ReadFile("../../harnesses/opencode/Dockerfile")
		Expect(err).NotTo(HaveOccurred())
		dockerfile = string(b)
	})

	It("builds on the Koinon apt base pinned by digest, never on the NVIDIA registry", func() {
		m := regexp.MustCompile(`(?m)^ARG BASE=(\S+)$`).FindStringSubmatch(dockerfile)
		Expect(m).NotTo(BeNil(), "the Dockerfile has no ARG BASE= default")
		Expect(m[1]).To(MatchRegexp(`^ghcr\.io/stateracloud/koinon/harness-base@sha256:[0-9a-f]{64}$`))
		f := regexp.MustCompile(`(?m)^ARG FETCH_BASE=(\S+)$`).FindStringSubmatch(dockerfile)
		Expect(f).NotTo(BeNil(), "the Dockerfile has no ARG FETCH_BASE= default")
		Expect(f[1]).To(MatchRegexp(`^ghcr\.io/stateracloud/koinon/harness-base-fetch@sha256:[0-9a-f]{64}$`))
		Expect(dockerfile).NotTo(ContainSubstring("nvcr.io"))
		Expect(dockerfile).NotTo(ContainSubstring("nvidia"))
	})

	It("runs no apt step and downloads nothing from an Ubuntu host (#1578)", func() {
		var code []string
		for _, line := range strings.Split(dockerfile, "\n") {
			if t := strings.TrimSpace(line); !strings.HasPrefix(t, "#") && !strings.HasPrefix(t, "printf ") && !strings.Contains(t, "printf '") {
				code = append(code, line)
			}
		}
		Expect(strings.Join(code, "\n")).NotTo(MatchRegexp(`apt(-get)?\s`), "every apt package belongs in harnesses/base/Dockerfile")
		Expect(strings.Join(code, "\n")).NotTo(MatchRegexp(`https?://[^\s]*ubuntu\.com`))
	})

	It("keeps the Ubuntu image of the apt base pinned by digest in harnesses/base/Dockerfile", func() {
		b, err := os.ReadFile("../../harnesses/base/Dockerfile")
		Expect(err).NotTo(HaveOccurred())
		m := regexp.MustCompile(`(?m)^ARG UBUNTU_BASE=(\S+)$`).FindStringSubmatch(string(b))
		Expect(m).NotTo(BeNil(), "the base Dockerfile has no ARG UBUNTU_BASE= default")
		Expect(m[1]).To(MatchRegexp(`^docker\.io/library/ubuntu:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$`))
		Expect(string(b)).NotTo(ContainSubstring("nvcr.io"))
	})

	It("names the same Ubuntu snapshot as the base it pins", func() {
		b, err := os.ReadFile("../../harnesses/base/Dockerfile")
		Expect(err).NotTo(HaveOccurred())
		base := regexp.MustCompile(`(?m)^ARG UBUNTU_SNAPSHOT=(\S+)$`).FindStringSubmatch(string(b))
		harness := regexp.MustCompile(`(?m)^ARG BASE_SNAPSHOT=(\S+)$`).FindStringSubmatch(dockerfile)
		Expect(base).NotTo(BeNil())
		Expect(harness).NotTo(BeNil())
		Expect(harness[1]).To(Equal(base[1]), "run hack/harness-apt-base.sh pin after a snapshot bump")
	})

	It("sets its own title, vendor, description and licenses labels", func() {
		for _, key := range []string{"title", "vendor", "description", "licenses"} {
			Expect(dockerfile).To(MatchRegexp(`org\.opencontainers\.image\.`+key+`="[^"]+"`), key)
		}
		Expect(dockerfile).NotTo(ContainSubstring("NVIDIA"))
		Expect(dockerfile).To(MatchRegexp(`image\.licenses="LicenseRef-koinon-image-notices"`))
	})

	It("sets the labels in the final stage, after the base image's own labels", func() {
		// The base sets org.opencontainers.image.version=24.04 itself. A LABEL line after the last
		// FROM is applied on top of it, so our value is the one that is left.
		lastFrom := strings.LastIndex(dockerfile, "\nFROM ")
		label := strings.Index(dockerfile, "\nLABEL org.opencontainers.image.title=")
		Expect(lastFrom).To(BeNumerically(">=", 0))
		Expect(label).To(BeNumerically(">", lastFrom), "the LABEL line must come after the final FROM")
		Expect(dockerfile[label:]).To(ContainSubstring(`org.opencontainers.image.version="dev"`))
		Expect(strings.Count(dockerfile, "image.version=")).To(Equal(1))
	})

	It("keeps the release script's licenses label in step and no Apache-2.0 only claim", func() {
		b, err := os.ReadFile("../../hack/release-harness.sh")
		Expect(err).NotTo(HaveOccurred())
		script := string(b)
		Expect(script).To(ContainSubstring("--label org.opencontainers.image.licenses=LicenseRef-koinon-image-notices"))
		Expect(strings.Contains(script, "image.licenses=Apache-2.0")).To(BeFalse())
	})
})

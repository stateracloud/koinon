// SPDX-License-Identifier: Apache-2.0

package kind_test

import (
	"net/netip"
	"os"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/yaml"

	"github.com/stateracloud/koinon/internal/catalog"
)

// The fake public host of the agent environment stories (fakes.yaml, fakepublic) is reached through a "*" route,
// which dials with the URL policy and no allowed host (catalog.URLPolicy.GatewayDialContext). So its address must
// be one that the policy allows, and run.sh must give its name the same address.
var _ = Describe("fakes.yaml fake public host", func() {
	It("has an external IP that the URL policy of a \"*\" route allows, and run.sh names the same address", func() {
		raw, err := os.ReadFile("fakes.yaml")
		Expect(err).NotTo(HaveOccurred())
		var ips []string
		for _, doc := range strings.Split(string(raw), "\n---\n") {
			var obj struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Spec struct {
					ExternalIPs []string `json:"externalIPs"`
				} `json:"spec"`
			}
			Expect(yaml.Unmarshal([]byte(doc), &obj)).To(Succeed())
			if obj.Kind == "Service" && obj.Metadata.Name == "fakepublic" {
				ips = obj.Spec.ExternalIPs
			}
		}
		Expect(ips).To(HaveLen(1), "the Service fakepublic has one external IP")
		addr, err := netip.ParseAddr(ips[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(catalog.InternalAddrClass(addr)).To(BeEmpty(), "the URL policy refuses %s", addr)

		run, err := os.ReadFile("../run.sh")
		Expect(err).NotTo(HaveOccurred())
		m := regexp.MustCompile(`(?m)^FAKE_PUBLIC_IP=(\S+)$`).FindSubmatch(run)
		Expect(m).NotTo(BeNil(), "run.sh sets FAKE_PUBLIC_IP")
		Expect(string(m[1])).To(Equal(ips[0]), "the cluster DNS gives the fake host's name the Service's external IP")
	})
})

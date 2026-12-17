// SPDX-License-Identifier: Apache-2.0

package route_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/route"
)

// ADR 0139 slice 1: the egress callout permits only Koinon's own gateway listeners, and refuses all else with a fixed
// reason.
var _ = Describe("the egress callout decision", func() {
	const (
		model = "koinon-model-gateway.koinon.svc.cluster.local"
		mcp   = "koinon-mcp-gateway.koinon.svc.cluster.local"
		actor = "spiffe://substrate-actor.local/worker-for-actor/org-a/actor-1"
	)
	var callout *route.Callout

	BeforeEach(func() {
		var err error
		callout, err = route.NewCallout([]route.Listener{{Host: model, Port: 8080}, {Host: mcp, Port: 8080}, {Host: mcp, Port: 8443}})
		Expect(err).NotTo(HaveOccurred())
	})

	DescribeTable("Decide",
		func(req route.CalloutRequest, allowed bool, reason route.Reason) {
			d := callout.Decide(req)
			Expect(d.Allowed).To(Equal(allowed))
			Expect(d.Reason).To(Equal(reason))
			Expect(route.CalloutReasons()).To(ContainElement(d.Reason))
		},
		Entry("the model listener", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: model + ":8080"}, true, route.ReasonListener),
		Entry("the MCP listener", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: mcp + ":8080"}, true, route.ReasonListener),
		Entry("the egress listener (git)", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: mcp + ":8443"}, true, route.ReasonListener),
		Entry("a listener name in upper case", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: "KOINON-MODEL-GATEWAY.koinon.svc.cluster.local:8080"}, true, route.ReasonListener),
		Entry("a listener name with a final dot", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: model + ".:8080"}, true, route.ReasonListener),
		Entry("no actor", route.CalloutRequest{Scheme: "http", Authority: model + ":8080"}, false, route.ReasonNoActor),
		Entry("a blank actor", route.CalloutRequest{Actor: " ", Scheme: "http", Authority: model + ":8080"}, false, route.ReasonNoActor),
		Entry("a listener host on another port", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: model + ":8443"}, false, route.ReasonNoRoute),
		Entry("a listener host without a port (port 80)", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: model}, false, route.ReasonNoRoute),
		Entry("a listener over https", route.CalloutRequest{Actor: actor, Scheme: "https", Authority: model + ":8080"}, false, route.ReasonNoRoute),
		Entry("no scheme", route.CalloutRequest{Actor: actor, Authority: model + ":8080"}, false, route.ReasonNoRoute),
		Entry("a public host", route.CalloutRequest{Actor: actor, Scheme: "https", Authority: "pypi.org"}, false, route.ReasonNoRoute),
		Entry("a public host over http", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: "example.com"}, false, route.ReasonNoRoute),
		Entry("a name that ends with a listener name", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: "x." + model + ":8080"}, false, route.ReasonNoRoute),
		Entry("the short name of a listener", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: "koinon-model-gateway:8080"}, false, route.ReasonNoRoute),
		Entry("an IP address", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: "10.0.0.1:8080"}, false, route.ReasonNoRoute),
		Entry("userinfo in the authority", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: "a@" + model + ":8080"}, false, route.ReasonBadRequest),
		Entry("a bad port", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: model + ":80x"}, false, route.ReasonBadRequest),
		Entry("an empty port", route.CalloutRequest{Actor: actor, Scheme: "http", Authority: model + ":"}, false, route.ReasonBadRequest),
		Entry("no authority", route.CalloutRequest{Actor: actor, Scheme: "http"}, false, route.ReasonBadRequest),
	)

	It("refuses every request when it has no listeners", func() {
		var none *route.Callout
		d := none.Decide(route.CalloutRequest{Actor: actor, Scheme: "http", Authority: model + ":8080"})
		Expect(d.Allowed).To(BeFalse())
		Expect(d.Reason).To(Equal(route.ReasonNoRoute))
	})

	DescribeTable("NewCallout refuses a bad listener",
		func(l route.Listener) {
			_, err := route.NewCallout([]route.Listener{l})
			Expect(err).To(HaveOccurred())
		},
		Entry("no host", route.Listener{Port: 8080}),
		Entry("upper case", route.Listener{Host: "Koinon.example", Port: 8080}),
		Entry("a wildcard", route.Listener{Host: "*.koinon.svc", Port: 8080}),
		Entry("an IP", route.Listener{Host: "10.0.0.1", Port: 8080}),
		Entry("a short name", route.Listener{Host: "koinon-model-gateway", Port: 8080}),
		Entry("port 0", route.Listener{Host: model, Port: 0}),
		Entry("port too high", route.Listener{Host: model, Port: 65536}),
	)

	It("needs a listener", func() {
		_, err := route.NewCallout(nil)
		Expect(err).To(HaveOccurred())
	})

	It("keeps each listener once", func() {
		c, err := route.NewCallout([]route.Listener{{Host: model, Port: 8080}, {Host: model, Port: 8080}})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Listeners()).To(HaveLen(1))
	})
})

// SPDX-License-Identifier: Apache-2.0

package preflight_test

import (
	"context"
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/stateracloud/koinon/internal/preflight"
)

var (
	crdGVR = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
)

func crd(name string, served ...string) *unstructured.Unstructured {
	var versions []any
	for _, v := range served {
		versions = append(versions, map[string]any{"name": v, "served": true, "storage": true})
	}
	versions = append(versions, map[string]any{"name": "v1alpha0", "served": false, "storage": false})
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{"versions": versions},
	}}
}

// cnpgWebhook is the CNPG operator's validating webhook configuration, as its Helm chart
// installs it into namespace cnpg-system.
func cnpgWebhook() *admissionregistrationv1.ValidatingWebhookConfiguration {
	return &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "cnpg-validating-webhook-configuration"},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{
			{
				Name: "vbackup.cnpg.io",
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{Namespace: "cnpg-system", Name: "cnpg-webhook-service"},
				},
				Rules: []admissionregistrationv1.RuleWithOperations{{Rule: admissionregistrationv1.Rule{
					APIGroups: []string{"postgresql.cnpg.io"}, Resources: []string{"backups"},
				}}},
			},
			{
				Name: "vcluster.cnpg.io",
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{Namespace: "cnpg-system", Name: "cnpg-webhook-service"},
				},
				Rules: []admissionregistrationv1.RuleWithOperations{{Rule: admissionregistrationv1.Rule{
					APIGroups: []string{"postgresql.cnpg.io"}, Resources: []string{"clusters"},
				}}},
			},
		},
	}
}

// webhookEndpoints is the EndpointSlice of the CNPG webhook Service with one endpoint.
func webhookEndpoints(ready bool) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cnpg-webhook-service-x7k2p", Namespace: "cnpg-system",
			Labels: map[string]string{discoveryv1.LabelServiceName: "cnpg-webhook-service"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{
			Addresses: []string{"10.0.0.7"}, Conditions: discoveryv1.EndpointConditions{Ready: &ready},
		}},
	}
}

type fakeNetPol struct {
	res preflight.NetPolResult
	err error
}

func (p fakeNetPol) Probe(context.Context) (preflight.NetPolResult, error) { return p.res, p.err }

// cluster is a cluster with every prerequisite in place; tests break one at a time.
type cluster struct {
	kube    []runtime.Object
	dynamic []runtime.Object
	netpol  preflight.NetPolProber
	config  preflight.Config
	// forbid makes reads of this resource return Forbidden.
	forbid string
}

func healthyCluster() *cluster {
	return &cluster{
		kube: []runtime.Object{
			cnpgWebhook(),
			webhookEndpoints(true),
			// Another Service's endpoints in the namespace do not count.
			&discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Name: "cnpg-metrics-abcde", Namespace: "cnpg-system",
					Labels: map[string]string{discoveryv1.LabelServiceName: "cnpg-metrics"},
				},
				Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.8"}}},
			},
		},
		dynamic: []runtime.Object{
			crd("clusters.postgresql.cnpg.io", "v1"),
		},
		netpol: fakeNetPol{res: preflight.NetPolResult{ControlReached: true}},
		config: preflight.Config{
			PostgresMode: "cnpg",
		},
	}
}

func (c *cluster) without(name string) *cluster {
	keep := func(objs []runtime.Object) []runtime.Object {
		var out []runtime.Object
		for _, o := range objs {
			if o.(metav1.Object).GetName() != name {
				out = append(out, o)
			}
		}
		return out
	}
	c.kube, c.dynamic = keep(c.kube), keep(c.dynamic)
	return c
}

func (c *cluster) with(obj runtime.Object) *cluster {
	return c.without(obj.(metav1.Object).GetName()).add(obj)
}

func (c *cluster) add(obj runtime.Object) *cluster {
	if _, ok := obj.(*unstructured.Unstructured); ok {
		c.dynamic = append(c.dynamic, obj)
	} else {
		c.kube = append(c.kube, obj)
	}
	return c
}

func (c *cluster) run(ctx context.Context) []preflight.Result {
	kube := fake.NewClientset(c.kube...)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			crdGVR: "CustomResourceDefinitionList",
		}, c.dynamic...)
	if c.forbid != "" {
		forbidden := func(a k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: c.forbid}, "x", errors.New("no RBAC"))
		}
		kube.PrependReactor("get", c.forbid, forbidden)
		dyn.PrependReactor("get", c.forbid, forbidden)
	}
	checker := &preflight.Checker{
		Kube: kube, Dynamic: dyn, NetPol: c.netpol, Config: c.config,
	}
	var results []preflight.Result
	if c.config.PostgresMode == "cnpg" {
		results = append(results, preflight.CheckCNPG(checker, ctx))
	}
	return append(results, preflight.CheckNetworkPolicy(checker, ctx))
}

func find(results []preflight.Result, prefix string) preflight.Result {
	for _, r := range results {
		if strings.HasPrefix(r.Check, prefix) {
			return r
		}
	}
	Fail("no result for " + prefix)
	return preflight.Result{}
}

func checks(results []preflight.Result) []string {
	var names []string
	for _, r := range results {
		names = append(names, r.Check)
	}
	return names
}

var _ = Describe("Checker", func() {
	It("passes every check on a complete cluster", func(ctx SpecContext) {
		results := healthyCluster().run(ctx)
		Expect(checks(results)).To(Equal([]string{"CloudNativePG", "NetworkPolicy enforcement"}))
		for _, r := range results {
			Expect(r.Status).To(Equal(preflight.Pass), "%s: %s", r.Check, r.Message)
		}
		Expect(find(results, "CloudNativePG").Message).To(ContainSubstring("operator webhook cnpg-system/cnpg-webhook-service ready"))

		var out strings.Builder
		Expect(preflight.Write(&out, results)).To(BeZero())
		Expect(out.String()).To(ContainSubstring("PASS  CloudNativePG"))
		Expect(out.String()).To(HaveSuffix("Preflight passed.\n"))
	})

	It("skips the CNPG check in external mode", func(ctx SpecContext) {
		c := healthyCluster().without("clusters.postgresql.cnpg.io")
		c.config.PostgresMode = "external"
		results := c.run(ctx)
		Expect(checks(results)).To(Equal([]string{"NetworkPolicy enforcement"}))
		Expect(preflight.Write(&strings.Builder{}, results)).To(BeZero())
	})

	DescribeTable("fails when a prerequisite is missing",
		func(ctx SpecContext, breakIt func(*cluster), check, message, fix string) {
			c := healthyCluster()
			breakIt(c)
			results := c.run(ctx)
			r := find(results, check)
			Expect(r.Status).To(Equal(preflight.Fail))
			Expect(r.Message).To(ContainSubstring(message))
			Expect(r.Fix).To(ContainSubstring(fix))
			for _, other := range results {
				if other.Check != r.Check {
					Expect(other.Status).To(Equal(preflight.Pass), "%s: %s", other.Check, other.Message)
				}
			}

			var out strings.Builder
			Expect(preflight.Write(&out, results)).To(Equal(1))
			Expect(out.String()).To(ContainSubstring("FAIL  " + r.Check + ": " + r.Message))
			Expect(out.String()).To(ContainSubstring("fix: "))
			Expect(out.String()).To(ContainSubstring("Preflight failed: 1 of 2 checks failed"))
		},
		Entry("CNPG operator", func(c *cluster) { c.without("clusters.postgresql.cnpg.io") },
			"CloudNativePG", "CNPG operator is not installed", "postgres.mode=external"),
		Entry("CNPG operator without its webhook", func(c *cluster) { c.without("cnpg-validating-webhook-configuration") },
			"CloudNativePG", "no admission webhook validates it: the CNPG operator is not installed", "CloudNativePG operator"),
		Entry("CNPG operator not ready", func(c *cluster) { c.with(webhookEndpoints(false)) },
			"CloudNativePG", "the CNPG operator is not running: its webhook Service cnpg-system/cnpg-webhook-service has no ready endpoints",
			"kubectl -n cnpg-system get deployments,pods"),
		Entry("CNPG operator scaled to zero", func(c *cluster) { c.without("cnpg-webhook-service-x7k2p") },
			"CloudNativePG", "has no ready endpoints", "kubectl -n cnpg-system"),
	)

	DescribeTable("warns without failing",
		func(ctx SpecContext, breakIt func(*cluster), check, message, fix string) {
			c := healthyCluster()
			breakIt(c)
			results := c.run(ctx)
			r := find(results, check)
			Expect(r.Status).To(Equal(preflight.Warn))
			Expect(r.Message).To(ContainSubstring(message))
			Expect(r.Fix).To(ContainSubstring(fix))

			var out strings.Builder
			Expect(preflight.Write(&out, results)).To(BeZero())
			Expect(out.String()).To(ContainSubstring("WARN  " + r.Check))
			Expect(out.String()).To(HaveSuffix("Preflight passed with 1 warnings.\n"))
		},
		Entry("NetworkPolicy not enforced", func(c *cluster) {
			c.netpol = fakeNetPol{res: preflight.NetPolResult{ControlReached: true, DeniedReached: true}}
		}, "NetworkPolicy enforcement", preflight.NetPolNotEnforced, "network plugin that enforces NetworkPolicy"),
		Entry("NetworkPolicy probe inconclusive", func(c *cluster) { c.netpol = fakeNetPol{} },
			"NetworkPolicy enforcement", "inconclusive", "verify by hand"),
		Entry("NetworkPolicy probe failed", func(c *cluster) { c.netpol = fakeNetPol{err: errors.New("server pod still Pending")} },
			"NetworkPolicy enforcement", "probe did not report: server pod still Pending", "verify by hand"),
		Entry("NetworkPolicy probe disabled", func(c *cluster) { c.netpol = nil },
			"NetworkPolicy enforcement", "not checked (preflight.networkPolicyProbe.enabled=false)", "verify by hand"),
	)
})

var _ = Describe("imageTag", func() {
	DescribeTable("extracts the tag",
		func(ref, tag string) { Expect(preflight.ImageTag(ref)).To(Equal(tag)) },
		Entry("tag", "registry.k8s.io/agent-sandbox/agent-sandbox-controller:v1.0.10", "v1.0.10"),
		Entry("tag and digest", "r.example:5000/a/b:v1.0.2@sha256:abc", "v1.0.2"),
		Entry("registry port, no tag", "r.example:5000/a/b", ""),
		Entry("digest only", "r.example/a/b@sha256:abc", ""),
	)
})

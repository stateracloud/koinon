// SPDX-License-Identifier: Apache-2.0

package escape_test

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// The chart makes the NetworkPolicy substrate-<pool> of each pool that it makes, so that the fence of the chart decides
// the egress of the workers (charts/koinon/templates/substrate-networkpolicy.yaml). The admission policy of the worker
// namespace protects it: Substrate's controller may not create, change or delete it, not even with a shape that the
// policy admits under another name. The chart is rendered with its pool and its NetworkPolicies on, and only the
// NetworkPolicy guard is applied.
var _ = Describe("The NetworkPolicy substrate-<pool> of the chart's pool", Label("escape", "admission", "substrate"), Ordered, func() {
	const (
		pool   = "koinon-gvisor"
		holder = "substrate-" + pool
		// The pool image has a digest, so the chart renders the pool without the digest exemption.
		poolImage = "registry.example/ateworker-gvisor@sha256:3333333333333333333333333333333333333333333333333333333333333333"
		other     = "system:serviceaccount:koinon:koinon-reconciler"
	)
	var as map[string]*kubernetes.Clientset

	denied := func(err error) {
		GinkgoHelper()
		Expect(err).To(HaveOccurred(), "admitted, want a denial by a ValidatingAdmissionPolicy")
		Expect(err.Error()).To(ContainSubstring("ValidatingAdmissionPolicy"))
	}
	// compliant is the controller's per-pool policy with a DNS peer: a shape that the guard admits by its rules.
	compliant := func(name string) *networkingv1.NetworkPolicy {
		np := substratePoolNetpol(pool, controlNamespace, []networkingv1.NetworkPolicyPeer{toDNS()})
		np.Name = name
		return np
	}

	BeforeAll(func(ctx SpecContext) {
		testenv.Require(testenv.Envtest)
		policies, bindings := renderWorkerPolicy(ctx,
			"--set", "execution.substrate.workerNetworkPolicy.enabled=true",
			"--set", "execution.substrate.workerPool.enabled=true",
			"--set", "execution.substrate.workerPool.workerImage="+poolImage)
		var guard *admissionv1.ValidatingAdmissionPolicy
		var binding *admissionv1.ValidatingAdmissionPolicyBinding
		for _, p := range policies {
			if strings.HasSuffix(p.Name, "-worker-netpol") {
				guard = p
			}
		}
		for _, b := range bindings {
			if strings.HasSuffix(b.Spec.PolicyName, "-worker-netpol") {
				binding = b
			}
		}
		Expect(guard).NotTo(BeNil(), "the chart renders the NetworkPolicy guard")
		Expect(binding).NotTo(BeNil(), "the chart renders the binding of the NetworkPolicy guard")

		env := &envtest.Environment{}
		cfg, err := env.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(env.Stop)
		admin := kubernetes.NewForConfigOrDie(cfg)
		as = map[string]*kubernetes.Clientset{"admin": admin}
		for _, user := range []string{workerController, other} {
			// Full RBAC rights, so that only admission can say no.
			_, err := admin.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "escape-poolnetpol-" + strings.ReplaceAll(user, ":", "-")},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
				Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: user}},
			}, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			c := rest.CopyConfig(cfg)
			parts := strings.Split(user, ":")
			c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + parts[2], "system:authenticated"}}
			as[user] = kubernetes.NewForConfigOrDie(c)
		}
		for _, ns := range []string{workerNamespace, controlNamespace} {
			_, err = admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name: ns, Labels: map[string]string{"kubernetes.io/metadata.name": ns},
			}}, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		// The chart's policy, as substrate-networkpolicy.yaml renders it: it allows nothing and has no pool label.
		_, err = admin.NetworkingV1().NetworkPolicies(workerNamespace).Create(ctx, &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: holder},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "ate.dev/worker-pool", Operator: metav1.LabelSelectorOpExists},
					{Key: "ate.dev/worker-pool", Operator: metav1.LabelSelectorOpDoesNotExist},
				}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		_, err = admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, guard, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, binding, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		waitForBindings(ctx, []*admissionv1.ValidatingAdmissionPolicyBinding{binding}, map[string]policyProbe{
			"-worker-netpol": {
				message: "only the installer and the Substrate controller may write a NetworkPolicy in the worker namespace",
				write: func(Gomega) error {
					_, err := as[other].NetworkingV1().NetworkPolicies(workerNamespace).Create(ctx, netpolEgress("probe-netpol", toNamespace(controlNamespace)),
						metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
					return err
				},
			},
		})
	}, NodeTimeout(racescale.D(3*time.Minute)))

	It("denies the controller a create, an update and a delete of substrate-<pool>", func(ctx SpecContext) {
		dry := []string{metav1.DryRunAll}
		ctl := as[workerController].NetworkingV1().NetworkPolicies(workerNamespace)
		admin := as["admin"].NetworkingV1().NetworkPolicies(workerNamespace)

		// Control: the same shape under another name is admitted, so the name alone is the cause below.
		_, err := ctl.Create(ctx, compliant("substrate-other-pool"), metav1.CreateOptions{DryRun: dry})
		Expect(err).NotTo(HaveOccurred())

		cur, err := admin.Get(ctx, holder, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		cur.Spec = compliant(holder).Spec
		_, err = ctl.Update(ctx, cur, metav1.UpdateOptions{DryRun: dry})
		denied(err)
		denied(ctl.Delete(ctx, holder, metav1.DeleteOptions{DryRun: dry}))

		// With the chart's policy gone, the controller still may not create one with its name.
		Expect(admin.Delete(ctx, holder, metav1.DeleteOptions{})).To(Succeed())
		_, err = ctl.Create(ctx, compliant(holder), metav1.CreateOptions{})
		denied(err)
	})
})

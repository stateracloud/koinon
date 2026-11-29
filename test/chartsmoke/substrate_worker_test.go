// SPDX-License-Identifier: Apache-2.0

package chartsmoke_test

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	"github.com/stateracloud/koinon/internal/execution/substrate"
	"github.com/stateracloud/koinon/internal/preflight"
)

// workerPools renders the chart with the values file and extra helm arguments and returns the WorkerPool
// objects (a CRD kind that helmRenderWith only counts) as plain maps.
func workerPools(ctx context.Context, valuesFile string, extra ...string) []map[string]any {
	args := append([]string{"template", release, chartDir, "--namespace", namespace, "-f", valuesFile}, extra...)
	var out, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, envOr("HELM", "helm"), args...)
	cmd.Stdout, cmd.Stderr = &out, &stderr
	Expect(cmd.Run()).To(Succeed(), stderr.String())
	var pools []map[string]any
	for _, doc := range strings.Split(out.String(), "\n---") {
		var obj map[string]any
		Expect(yaml.Unmarshal([]byte(doc), &obj)).To(Succeed())
		if obj["kind"] == "WorkerPool" {
			pools = append(pools, obj)
		}
	}
	return pools
}

// showOnly returns the helm arguments that render one template with the external database values,
// in a new slice (the shared externalDatabase slice is not changed).
func showOnly(template string) []string {
	return append(append([]string{}, externalDatabase...), "--show-only", template)
}

// The Substrate driver's worker namespace (issue #1089): with execution.driver=substrate the chart
// renders the worker Namespace, the ValidatingAdmissionPolicies and the seven NetworkPolicies (workers, control
// plane, default-deny egress, API server ports, API-only pods, bucket-init Job, image source) next to the components that the smoke suite starts. They are objects for the API server, not
// containers, so this spec renders the chart and checks that each of them reaches the manifest. It needs
// helm and no Docker. The policies themselves run against a real API server in test/escape
// (make test-admission).
var _ = Describe("substrate worker namespace", func() {
	It("renders the worker policies and NetworkPolicy", func(ctx SpecContext) {
		// Only the worker templates: the whole render holds other policies, and their count changes
		// with the chart. Worker pods, control-plane pods, CONNECT, the installer-written kinds and the worker NetworkPolicy guard: five policies, five bindings.
		values := filepath.Join(chartDir, "ci", "substrate-values.yaml")
		policy := helmRenderWith(ctx, values, showOnly("templates/substrate-policy.yaml")...)
		Expect(policy.Ignored).To(HaveKeyWithValue("ValidatingAdmissionPolicy", 5))
		Expect(policy.Ignored).To(HaveKeyWithValue("ValidatingAdmissionPolicyBinding", 5))
		netpol := helmRenderWith(ctx, values, showOnly("templates/substrate-networkpolicy.yaml")...)
		// Seven policies, asserted by name so that a later extra policy fails with its name in the message.
		// substrate-api-server is the ports-only rule for the Kubernetes API server (issue #1172).
		Expect(netpol.Ignored).To(HaveKeyWithValue("NetworkPolicy", 7))
		Expect(netpol.IgnoredNames["NetworkPolicy"]).To(ConsistOf(
			"koinon-substrate-workers",
			"koinon-substrate-control",
			"koinon-substrate-default-deny-egress",
			"koinon-substrate-api-server",
			"koinon-substrate-api-only",
			"koinon-substrate-bucket-init",
			"koinon-substrate-image-source",
		))
		// The fence of otel-system and podcertificate-controller-system and the telemetry route (issue #1172): seven policies.
		fence := helmRenderWith(ctx, values, showOnly("templates/substrate-fence-networkpolicy.yaml")...)
		Expect(fence.Ignored).To(HaveKeyWithValue("NetworkPolicy", 7))
		namespaces := helmRenderWith(ctx, values, showOnly("templates/substrate-workernamespace.yaml")...)
		Expect(namespaces.Ignored).To(HaveKeyWithValue("Namespace", 1))
		// The read-only observer access of the reconciler to the worker namespace (issue #1162).
		observer := helmRenderWith(ctx, values, showOnly("templates/substrate-observer.yaml")...)
		Expect(observer.Ignored).To(HaveKeyWithValue("Role", 1))
		Expect(observer.Ignored).To(HaveKeyWithValue("RoleBinding", 1))
	})

	// The default image cache (issue #1170): atelet's one image source is a Zot pull-through registry in
	// Koinon's namespace. The image-source worker NetworkPolicy above is the image-source rule that selects it.
	It("renders the in-cluster image cache by default", func(ctx SpecContext) {
		values := filepath.Join(chartDir, "ci", "substrate-values.yaml")
		cache := helmRenderWith(ctx, values, showOnly("templates/substrate-imagecache.yaml")...)
		Expect(cache.Deployments).To(HaveLen(1))
		Expect(cache.Deployments[0].Spec.Template.Spec.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
		Expect(cache.Ignored).To(HaveKeyWithValue("NetworkPolicy", 1))
		Expect(cache.Ignored).To(HaveKeyWithValue("Service", 1))
	})

	// The CA of the cache reaches atelet (issue #1191): a pre-install hook Job after ensure-secrets copies the public CA
	// to the Substrate namespace. It reads the Secret and sets the pod name space from the downward API, as the flags
	// of "koinon-api imagecache-ca" need (internal/cmd/koinonapi/flags_test.go).
	It("renders the hook Job that publishes the CA of the image cache", func(ctx SpecContext) {
		values := filepath.Join(chartDir, "ci", "substrate-values.yaml")
		ca := helmRenderWith(ctx, values, showOnly("templates/substrate-imagecache-ca.yaml")...)
		Expect(ca.Jobs).To(HaveLen(1))
		job := ca.Jobs[0]
		Expect(job.Annotations).To(HaveKeyWithValue("helm.sh/hook", "pre-install,pre-upgrade"))
		c := job.Spec.Template.Spec.Containers[0]
		Expect(c.Args).To(ContainElements("imagecache-ca", "--substrate-namespace=ate-system"))
		Expect(c.Args).To(ContainElement(HavePrefix("--tls-secret=")))
		Expect(c.Args).To(ContainElement("--cache-deployment=koinon-imagecache"))
		Expect(job.Spec.Template.Spec.ServiceAccountName).To(Equal("koinon-imagecache-ca"))
		Expect(c.Env).To(ContainElement(HaveField("Name", "POD_NAMESPACE")))
		// The Role and the RoleBinding of the Substrate namespace are ignored here (the suite applies no other
		// namespace). The ones of the release namespace are objects.
		Expect(ca.Ignored).To(HaveKeyWithValue("Role", 1))
		Expect(ca.Ignored).To(HaveKeyWithValue("RoleBinding", 1))
	})

	// The install preflight with the Substrate driver (issue #1089): the hook Job runs the Substrate checks and
	// no Substrate probe pod. "Rendered startup" runs this Job against the API server and requires its report
	// with no Forbidden answer, which proves its read-only RBAC.
	It("renders the preflight hook Job with the Substrate checks", func(ctx SpecContext) {
		values := filepath.Join(chartDir, "ci", "substrate-values.yaml")
		pre := helmRenderWith(ctx, values, showOnly("templates/preflight.yaml")...)
		Expect(pre.Jobs).To(HaveLen(1))
		args := pre.Jobs[0].Spec.Template.Spec.Containers[0].Args
		Expect(args).To(ContainElements("preflight", "--driver=substrate", "--substrate-namespace=ate-system",
			"--substrate-worker-namespace=ate-workers", "--substrate-probes=false", "--seccomp-probe=false"))
		Expect(args).NotTo(ContainElement(HavePrefix("--openshell-address")))
		Expect(args).NotTo(ContainElement(HavePrefix("--runtime-class")))
	})

	It("renders no WorkerPool with the OpenShell driver", func(ctx SpecContext) {
		r := helmRenderWith(ctx, filepath.Join(chartDir, "ci", "external-standalone-values.yaml"), append([]string{
			"--set", "execution.driver=openshell", "--set", "sandboxObserver.enabled=true", "--set", "sandboxNetworkPolicy.enabled=true",
			"--set", "sandboxLimitRange.enabled=true", "--set", "openshell.insecure=true", "--set", "openshell.address=openshell.openshell.svc:8080",
		}, externalDatabase...)...)
		Expect(r.Ignored).NotTo(HaveKey("WorkerPool"))
	})

	// The default WorkerPool (issue #1089): the chart makes it with the Substrate driver, on by default. Its worker
	// image is the one of the Substrate release that this Koinon release pins (internal/preflight/substratepin.go),
	// so the chart and the preflight cannot name two releases. Its ServiceAccount is in the worker namespace and
	// is not applied here.
	It("renders the default WorkerPool with the pinned worker image and its size", func(ctx SpecContext) {
		values := filepath.Join(chartDir, "ci", "substrate-values.yaml")
		r := helmRender(ctx, values)
		Expect(r.Ignored).To(HaveKeyWithValue("WorkerPool", 1))
		Expect(r.Ignored).To(HaveKeyWithValue("ServiceAccount", 1))
		pools := workerPools(ctx, values, externalDatabase...)
		Expect(pools).To(HaveLen(1))
		// The label that the substrate driver selects workers on, with the runtime class of the sandboxes
		// (openshell.runtimeClassName, default kata). Substrate copies the WorkerPool labels to its workers.
		Expect(pools[0]["metadata"]).To(HaveKeyWithValue("labels", HaveKeyWithValue(substrate.RuntimeClassSelector, "kata")))
		spec := pools[0]["spec"].(map[string]any)
		Expect(spec["workerImage"]).To(Equal(preflight.SubstratePinnedImageRepo + "/ateworker-gvisor:" + preflight.SubstratePinnedVersion))
		Expect(spec["replicas"]).To(BeEquivalentTo(1))
		Expect(spec["template"]).To(HaveKeyWithValue("resources", map[string]any{
			"requests": map[string]any{"cpu": "500m", "memory": "1Gi"},
			"limits":   map[string]any{"cpu": "4", "memory": "8704Mi"},
		}))

		sized := workerPools(ctx, values, append(showOnly("templates/substrate-workerpool.yaml"),
			"--set", "execution.substrate.workerPool.replicas=3")...)
		Expect(sized[0]["spec"]).To(HaveKeyWithValue("replicas", BeEquivalentTo(3)))

		off := helmRenderWith(ctx, values, append(append([]string{}, externalDatabase...),
			"--set", "execution.substrate.workerPool.enabled=false")...)
		Expect(off.Ignored).NotTo(HaveKey("WorkerPool"))
	})
})

// The worker namespace limits (issue #1161): the LimitRange, the ResourceQuota and their write guard (one
// ValidatingAdmissionPolicy and its binding) reach the manifest.
var _ = Describe("substrate worker limits", func() {
	It("renders one LimitRange, one ResourceQuota and their write guard", func(ctx SpecContext) {
		values := filepath.Join(chartDir, "ci", "substrate-values.yaml")
		limits := helmRenderWith(ctx, values, showOnly("templates/substrate-workerlimits.yaml")...)
		Expect(limits.Ignored).To(HaveKeyWithValue("LimitRange", 1))
		Expect(limits.Ignored).To(HaveKeyWithValue("ResourceQuota", 1))
		Expect(limits.Ignored).To(HaveKeyWithValue("ValidatingAdmissionPolicy", 1))
		Expect(limits.Ignored).To(HaveKeyWithValue("ValidatingAdmissionPolicyBinding", 1))
	})
})

// The CA input of the control API connection (issue #1551): the reconciler, agentd and the provisioner mount the
// "substrate-ca" volume at /etc/koinon/substrate-ca and read ca.crt from it. The default source is the
// ClusterTrustBundle of Substrate's servicedns signer, and execution.substrate.caSecret replaces it. The
// reconciler reads the path from its config file, agentd from KOINON_SUBSTRATE_CA_FILE and the provisioner from a flag.
var _ = Describe("substrate CA trust bundle", func() {
	const caDir, caFile = "/etc/koinon/substrate-ca", "/etc/koinon/substrate-ca/ca.crt"

	// caInput checks the mount and the path of one component and returns the source of its substrate-ca volume.
	caInput := func(r *rendered, name string) corev1.VolumeSource {
		d := r.deployment(name)
		ExpectWithOffset(1, d).NotTo(BeNil(), name)
		spec := d.Spec.Template.Spec
		var source *corev1.VolumeSource
		for i := range spec.Volumes {
			if spec.Volumes[i].Name == "substrate-ca" {
				source = &spec.Volumes[i].VolumeSource
			}
		}
		ExpectWithOffset(1, source).NotTo(BeNil(), name+" has no substrate-ca volume")
		var mounts []corev1.VolumeMount
		var env []corev1.EnvVar
		var args []string
		for _, c := range spec.Containers {
			for _, m := range c.VolumeMounts {
				if m.Name == "substrate-ca" {
					mounts = append(mounts, m)
				}
			}
			env = append(env, c.Env...)
			args = append(args, c.Args...)
		}
		ExpectWithOffset(1, mounts).To(HaveLen(1), name)
		ExpectWithOffset(1, mounts[0].MountPath).To(Equal(caDir), name)
		ExpectWithOffset(1, mounts[0].ReadOnly).To(BeTrue(), name)
		switch name {
		case "koinon-provisioner":
			ExpectWithOffset(1, args).To(ContainElement("--substrate-ca-file="+caFile), name)
		case "koinon-reconciler":
			// The reconciler reads its config file (the ConfigMap), not the environment.
			var config string
			for _, o := range r.Objects {
				if cm, ok := o.(*corev1.ConfigMap); ok && cm.Name == "koinon-config" {
					config = cm.Data["config.yaml"]
				}
			}
			ExpectWithOffset(1, config).To(ContainSubstring("caFile: "+caFile), name)
		default:
			ExpectWithOffset(1, env).To(ContainElement(corev1.EnvVar{Name: "KOINON_SUBSTRATE_CA_FILE", Value: caFile}), name)
		}
		return *source
	}
	components := []string{"koinon-reconciler", "koinon-agentd", "koinon-provisioner"}

	It("projects the ClusterTrustBundle of the servicedns signer by default", func(ctx SpecContext) {
		values := filepath.Join(chartDir, "ci", "substrate-values.yaml")
		r := helmRenderWith(ctx, values, externalDatabase...)
		for _, name := range components {
			source := caInput(r, name)
			Expect(source.Secret).To(BeNil(), name)
			Expect(source.Projected).NotTo(BeNil(), name)
			Expect(source.Projected.Sources).To(HaveLen(1), name)
			ctb := source.Projected.Sources[0].ClusterTrustBundle
			Expect(ctb).NotTo(BeNil(), name)
			Expect(ctb.SignerName).To(Equal(ptr.To("servicedns.podcert.ate.dev/identity")), name)
			Expect(ctb.Path).To(Equal("ca.crt"), name)
			Expect(ctb.LabelSelector).NotTo(BeNil(), name)
			Expect(ctb.LabelSelector.MatchLabels).To(HaveKeyWithValue("podcert.ate.dev/canarying", "live"), name)
		}
	})

	It("replaces the ClusterTrustBundle with execution.substrate.caSecret", func(ctx SpecContext) {
		values := filepath.Join(chartDir, "ci", "substrate-values.yaml")
		r := helmRenderWith(ctx, values, append([]string{"--set", "execution.substrate.caSecret=ateapi-ca"}, externalDatabase...)...)
		for _, name := range components {
			source := caInput(r, name)
			Expect(source.Projected).To(BeNil(), name)
			Expect(source.Secret).NotTo(BeNil(), name)
			Expect(source.Secret.SecretName).To(Equal("ateapi-ca"), name)
		}
	})
})

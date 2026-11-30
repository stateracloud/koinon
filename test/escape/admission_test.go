// SPDX-License-Identifier: Apache-2.0

package escape_test

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// Requesting identities, as charts/koinon/values.yaml names them (the identities of the worker admission policy).
const (
	// Any other workload identity, for example Koinon's own reconciler.
	otherUser = "system:serviceaccount:koinon:koinon-reconciler"
)

// renderAdmission renders one chart template as the Helm release `release` in `namespace` and
// returns its ValidatingAdmissionPolicies and bindings. Any other kind fails, except those listed
// in skip.
func renderAdmission(ctx context.Context, release, namespace, template string, skip []string, extraArgs ...string) ([]*admissionv1.ValidatingAdmissionPolicy, []*admissionv1.ValidatingAdmissionPolicyBinding) {
	GinkgoHelper()
	helm, err := exec.LookPath(envOr("HELM", "helm"))
	Expect(err).NotTo(HaveOccurred(), "helm renders the chart's policies")
	var out, stderr bytes.Buffer
	args := append([]string{
		"template", release, "../../charts/koinon", "--namespace", namespace,
		"--values", "../../charts/koinon/ci/substrate-values.yaml", "--show-only", template,
	}, extraArgs...)
	cmd := exec.CommandContext(ctx, helm, args...)
	cmd.Stdout, cmd.Stderr = &out, &stderr
	Expect(cmd.Run()).To(Succeed(), stderr.String())

	var (
		policies []*admissionv1.ValidatingAdmissionPolicy
		bindings []*admissionv1.ValidatingAdmissionPolicyBinding
	)
	for _, doc := range strings.Split(out.String(), "\n---") {
		var meta metav1.TypeMeta
		Expect(yaml.Unmarshal([]byte(doc), &meta)).To(Succeed())
		switch meta.Kind {
		case "ValidatingAdmissionPolicy":
			p := &admissionv1.ValidatingAdmissionPolicy{}
			Expect(yaml.UnmarshalStrict([]byte(doc), p)).To(Succeed())
			policies = append(policies, p)
		case "ValidatingAdmissionPolicyBinding":
			b := &admissionv1.ValidatingAdmissionPolicyBinding{}
			Expect(yaml.UnmarshalStrict([]byte(doc), b)).To(Succeed())
			bindings = append(bindings, b)
		case "":
		default:
			if !slices.Contains(skip, meta.Kind) {
				Fail(fmt.Sprintf("unexpected %s in %s", meta.Kind, template))
			}
		}
	}
	return policies, bindings
}

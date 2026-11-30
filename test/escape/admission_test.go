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
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

// Requesting identities, as charts/koinon/values.yaml names them (the identities of the worker admission policy).
const (
	controllerUser = "system:serviceaccount:agent-sandbox-system:agent-sandbox-controller"
	gatewayUser    = "system:serviceaccount:openshell:openshell"
	// Any other workload identity, for example Koinon's own reconciler.
	otherUser = "system:serviceaccount:koinon:koinon-reconciler"
	// The gateway of a second Koinon release on the same cluster (gateway ID "prod"): not an identity
	// of the release under test (gateway ID "openshell"), whose policies must leave its namespaces alone.
	gatewayBUser = "system:serviceaccount:openshell-b:openshell"
)

var sandboxGVR = schema.GroupVersionResource{Group: "agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxes"}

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

// sandboxCRD is a schemaless stand-in for Agent Sandbox's Sandbox CRD: the objects policy only
// matches on group and resource.
func sandboxCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxGVR.Resource + "." + sandboxGVR.Group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: sandboxGVR.Group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "sandboxes", Singular: "sandbox", Kind: "Sandbox", ListKind: "SandboxList"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: sandboxGVR.Version, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: new(true),
				}},
			}},
		},
	}
}

// SPDX-License-Identifier: Apache-2.0

// Package preflight checks a cluster for Koinon's install prerequisites (plan item H2, ADRs
// 0048, 0049 and 0119): Agent Substrate and its prerequisites, the CNPG operator in cnpg mode, and whether the cluster enforces NetworkPolicy. Every
// check only reads, except the probes, which run short-lived unprivileged pods in the probe namespace.
// A missing prerequisite fails; NetworkPolicy enforcement only warns.
package preflight

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/stateracloud/koinon/internal/project"
)

// Supported prerequisite versions.
const (
	// CNPGAPIVersion is the postgresql.cnpg.io version of the chart's Cluster.
	CNPGAPIVersion = "v1"

	cnpgCRD = "clusters.postgresql.cnpg.io"
)

var (
	crdGVR = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
)

// Status is a check's outcome.
type Status int

// Check outcomes. Only Fail makes the preflight fail.
const (
	Pass Status = iota
	Warn
	Fail
)

func (s Status) String() string {
	switch s {
	case Pass:
		return "PASS"
	case Warn:
		return "WARN"
	default:
		return "FAIL"
	}
}

// Result is one check's outcome with a message for the operator and, unless it passed, how
// to fix it.
type Result struct {
	Check   string
	Status  Status
	Message string
	Fix     string
}

// Config is what the release expects of the cluster, from the chart's values.
type Config struct {
	// PostgresMode is postgres.mode.
	PostgresMode project.PostgresMode
	// Substrate configures the Substrate checks (ADR 0119); the zero value takes Substrate's fixed names.
	Substrate *SubstrateConfig
}

// Checker runs the checks.
type Checker struct {
	Kube    kubernetes.Interface
	Dynamic dynamic.Interface
	// NetPol is nil when the NetworkPolicy probe is disabled.
	NetPol NetPolProber
	// Issuer, IssuerProbe and Devices serve the Substrate checks; nil disables the check (a warning).
	Issuer      IssuerResolver
	IssuerProbe IssuerProber
	Devices     DevicesProber
	UserNS      UserNamespacesProber
	// AteFS serves the /var/lib/ate filesystem check; nil disables it (a warning).
	AteFS  AteFSProber
	Config Config
	// CallTimeout bounds each API and gateway call; the probes have their own timeouts.
	CallTimeout time.Duration
}

// Run runs every check that applies to the configuration and reports them in a fixed order.
// The NetworkPolicy probe runs alongside the other checks, so that the two probes' timeouts do
// not add up against the preflight Job's deadline.
func (c *Checker) Run(ctx context.Context) []Result {
	return c.runSubstrate(ctx)
}

func (c *Checker) callCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	d := c.CallTimeout
	if d <= 0 {
		d = 15 * time.Second
	}
	return context.WithTimeout(ctx, d)
}

// apiFailure turns an API error other than NotFound into a failed result.
func apiFailure(check, what string, err error) Result {
	if apierrors.IsForbidden(err) {
		return Result{
			Check: check, Status: Fail,
			Message: fmt.Sprintf("the preflight ServiceAccount may not read %s: %v", what, err),
			Fix:     "the chart grants this; check that the preflight ClusterRole was not changed",
		}
	}
	return Result{Check: check, Status: Fail, Message: fmt.Sprintf("reading %s: %v", what, err)}
}

func (c *Checker) getCRD(ctx context.Context, name string) (*unstructured.Unstructured, error) {
	ctx, cancel := c.callCtx(ctx)
	defer cancel()
	return c.Dynamic.Resource(crdGVR).Get(ctx, name, metav1.GetOptions{})
}

// servedVersions lists the versions a CRD serves.
func servedVersions(crd *unstructured.Unstructured) []string {
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	var served []string
	for _, v := range versions {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(m, "name")
		if ok, _, _ := unstructured.NestedBool(m, "served"); ok && name != "" {
			served = append(served, name)
		}
	}
	return served
}

// imageTag returns the tag of an image reference, or "" when it has none.
func imageTag(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	last := ref[strings.LastIndex(ref, "/")+1:]
	if i := strings.LastIndex(last, ":"); i >= 0 {
		return last[i+1:]
	}
	return ""
}

func (c *Checker) checkCNPG(ctx context.Context) Result {
	const check = "CloudNativePG"
	crd, err := c.getCRD(ctx, cnpgCRD)
	switch {
	case apierrors.IsNotFound(err):
		return Result{
			Check: check, Status: Fail,
			Message: fmt.Sprintf("CRD %s not found: the CNPG operator is not installed (postgres.mode=cnpg)", cnpgCRD),
			Fix:     "install the CloudNativePG operator, or set postgres.mode=external",
		}
	case err != nil:
		return apiFailure(check, "CRD "+cnpgCRD, err)
	}
	if served := servedVersions(crd); !slices.Contains(served, CNPGAPIVersion) {
		return Result{
			Check: check, Status: Fail,
			Message: fmt.Sprintf("CRD %s serves %v, not %s", cnpgCRD, served, CNPGAPIVersion),
			Fix:     "upgrade the CloudNativePG operator",
		}
	}
	return c.checkCNPGOperator(ctx, check)
}

// checkCNPGOperator checks that the CNPG operator is running, not only that its CRDs exist.
// The chart's Cluster goes through the operator's admission webhooks, whose failure policy is
// Fail, so an operator that is not running fails the install with an opaque webhook error.
// The webhook configuration covering postgresql.cnpg.io clusters names the operator's
// Service wherever and however the operator was installed (manifests, Helm chart, OLM), and
// the Service having a ready endpoint means an operator pod serves it. This needs no
// cluster-wide read of Deployments (which would expose every pod spec), and does not depend
// on the operator's Deployment name or labels, which differ between install methods.
func (c *Checker) checkCNPGOperator(ctx context.Context, check string) Result {
	const fix = "install the CloudNativePG operator and wait for it to be ready, or set postgres.mode=external"
	lctx, cancel := c.callCtx(ctx)
	defer cancel()
	hooks, err := c.Kube.AdmissionregistrationV1().ValidatingWebhookConfigurations().List(lctx, metav1.ListOptions{})
	if err != nil {
		return apiFailure(check, "ValidatingWebhookConfigurations", err)
	}
	var svc *admissionregistrationv1.ServiceReference
	for _, cfg := range hooks.Items {
		for _, h := range cfg.Webhooks {
			if h.ClientConfig.Service != nil && coversCNPGClusters(h.Rules) {
				svc = h.ClientConfig.Service
				break
			}
		}
		if svc != nil {
			break
		}
	}
	if svc == nil {
		return Result{
			Check: check, Status: Fail,
			Message: fmt.Sprintf("CRD %s present but no admission webhook validates it: the CNPG operator is not installed", cnpgCRD),
			Fix:     fix,
		}
	}
	ectx, cancel := c.callCtx(ctx)
	defer cancel()
	eps, err := c.Kube.DiscoveryV1().EndpointSlices(svc.Namespace).List(ectx, metav1.ListOptions{
		LabelSelector: discoveryv1.LabelServiceName + "=" + svc.Name,
	})
	if err != nil {
		return apiFailure(check, fmt.Sprintf("EndpointSlices of Service %s/%s", svc.Namespace, svc.Name), err)
	}
	for _, sl := range eps.Items {
		for _, ep := range sl.Endpoints {
			if ep.Conditions.Ready == nil || *ep.Conditions.Ready {
				return Result{Check: check, Status: Pass, Message: fmt.Sprintf("%s serves %s; operator webhook %s/%s ready",
					cnpgCRD, CNPGAPIVersion, svc.Namespace, svc.Name)}
			}
		}
	}
	return Result{
		Check: check, Status: Fail,
		Message: fmt.Sprintf("the CNPG operator is not running: its webhook Service %s/%s has no ready endpoints", svc.Namespace, svc.Name),
		Fix:     fmt.Sprintf("check the operator's pods with kubectl -n %s get deployments,pods; %s", svc.Namespace, fix),
	}
}

// coversCNPGClusters reports whether webhook rules match postgresql.cnpg.io clusters.
func coversCNPGClusters(rules []admissionregistrationv1.RuleWithOperations) bool {
	for _, r := range rules {
		if (slices.Contains(r.APIGroups, "postgresql.cnpg.io") || slices.Contains(r.APIGroups, "*")) &&
			(slices.Contains(r.Resources, "clusters") || slices.Contains(r.Resources, "*")) {
			return true
		}
	}
	return false
}

// NetPolNotEnforced is the warning when a denied connection got through.
const NetPolNotEnforced = "NetworkPolicy is not enforced in this cluster; the OTLP receiver and gateway access rules are advisory"

// verifyNetPol tells the operator how to check NetworkPolicy enforcement by hand.
const verifyNetPol = "verify by hand: apply a NetworkPolicy that denies ingress to a test pod and check that " +
	"another pod can no longer connect to it. Enforcement needs a network plugin that implements " +
	"NetworkPolicy (any one; Koinon depends on none in particular)"

func (c *Checker) checkNetworkPolicy(ctx context.Context) Result {
	const check = "NetworkPolicy enforcement"
	if c.NetPol == nil {
		return Result{
			Check: check, Status: Warn,
			Message: "not checked (preflight.networkPolicyProbe.enabled=false)",
			Fix:     verifyNetPol,
		}
	}
	res, err := c.NetPol.Probe(ctx)
	switch {
	case err != nil:
		return Result{
			Check: check, Status: Warn,
			Message: fmt.Sprintf("probe did not report: %v", err),
			Fix:     verifyNetPol,
		}
	case !res.ControlReached:
		return Result{
			Check: check, Status: Warn,
			Message: "inconclusive: the probe client could not reach the probe server on the port its NetworkPolicy allows",
			Fix:     "check for other NetworkPolicies or a firewall between pods in the release namespace; " + verifyNetPol,
		}
	case res.DeniedReached:
		return Result{
			Check: check, Status: Warn,
			Message: NetPolNotEnforced,
			Fix:     "install a network plugin that enforces NetworkPolicy, or restrict access to the OTLP receiver and agentgateway another way",
		}
	}
	return Result{Check: check, Status: Pass, Message: "a NetworkPolicy denying ingress blocked a probe connection in the release namespace"}
}

// Write prints the results for the operator and returns how many failed.
func Write(w io.Writer, results []Result) (failed int) {
	var warned int
	_, _ = fmt.Fprintln(w, "Koinon install preflight")
	for _, r := range results {
		_, _ = fmt.Fprintf(w, "  %s  %s: %s\n", r.Status, r.Check, r.Message)
		if r.Status != Pass && r.Fix != "" {
			_, _ = fmt.Fprintf(w, "        fix: %s\n", r.Fix)
		}
		switch r.Status {
		case Fail:
			failed++
		case Warn:
			warned++
		}
	}
	switch {
	case failed > 0:
		_, _ = fmt.Fprintf(w, "Preflight failed: %d of %d checks failed, %d warnings. Fix the above, or set "+
			"preflight.enabled=false to skip the checks.\n", failed, len(results), warned)
	case warned > 0:
		_, _ = fmt.Fprintf(w, "Preflight passed with %d warnings.\n", warned)
	default:
		_, _ = fmt.Fprintln(w, "Preflight passed.")
	}
	return failed
}

// ErrFailed is returned when at least one check failed.
var ErrFailed = errors.New("preflight failed")

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// waitingReason explains why a pod has not started, for the timeout message.
func waitingReason(pod *corev1.Pod) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			return fmt.Sprintf(" (%s: %s)", w.Reason, truncate(w.Message, 200))
		}
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return fmt.Sprintf(" (unschedulable: %s)", truncate(c.Message, 200))
		}
	}
	return ""
}

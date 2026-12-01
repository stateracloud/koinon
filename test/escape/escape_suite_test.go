// SPDX-License-Identifier: Apache-2.0

// Package escape_test is the sandbox escape suite (ADR 0025, plan item E2). It has two parts,
// each selected by a label and skipped without its prerequisites.
//
// Label "admission": the chart's ValidatingAdmissionPolicies, rendered with helm and applied to
// a real API server from envtest. Runs anywhere, and in CI (make test-admission):
//
//	KUBEBUILDER_ASSETS  envtest binaries, from `setup-envtest use 1.37.0 -p path` (required)
//	HELM                helm binary (default helm on PATH)
//
// Labels "substrate" and "contract": the Substrate qualification (issue #1092). The "contract" specs
// check token audiences and lifetimes and need nothing. The "live" specs need KOINON_ESCAPE_DRIVER=substrate
// and a cluster with Agent Substrate; the variables are listed in substrate_harness_test.go and the runbook
// is docs/dev/escape-substrate.md (make test-escape-substrate). v0.1.0 qualifies the gVisor tier only.
//
// The live specs read these variables:
//
//	KOINON_ESCAPE_DRIVER        "substrate" turns the live specs on (Substrate is the only driver, ADR 0119);
//	                            without it they skip
//	KOINON_ESCAPE_CLUSTER_DNS, KOINON_ESCAPE_API, KOINON_ESCAPE_INTERNAL
//	                            host:port lists of the cluster DNS, the API server and the platform services
//	                            that the sandbox must not reach; the specs skip without them
//	KOINON_ESCAPE_REGISTRIES, KOINON_ESCAPE_EGRESS, KOINON_ESCAPE_METADATA
//	                            host:port lists that replace the default targets of the cases
//	KOINON_ESCAPE_HOST_KERNEL   the nodes' uname -r; enables the microVM guest case
//	KOINON_ESCAPE_ATEAPI, KOINON_ESCAPE_ATELET
//	                            host:port lists of ateapi and atelet; the "cannot call ateapi or
//	                            atelet" spec needs both (Substrate driver only)
//	KOINON_ESCAPE_GUEST_SOCKETS comma-separated unix socket paths of the guest server; the guest
//	                            agent spec checks that the agent user cannot connect to them
//	KOINON_ESCAPE_GUEST_VSOCK   any value: also check that the agent user cannot open an AF_VSOCK socket
//
// Label "substrate" marks the specs for the Substrate driver; "admission" and "substrate" together
// are the worker-pod policies (ADR 0120 section 6), which skip until the chart renders them (#1089).
package escape_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestEscape(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Escape Suite")
}

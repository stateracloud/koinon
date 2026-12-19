// SPDX-License-Identifier: Apache-2.0

// Package bench is the proof bench of ADR 0139 (decision 14, issue #2003): the parts that the e2e and the escape
// suites share to prove the egress rules on kind. It reads the fake hosts (cmd/koinon-fakepublic in its public and
// its private role), stops, kills, delays and rolls one copy of a Deployment, and searches a sandbox for a planted
// value.
//
// Each function takes the kubectl that the caller was given (KOINON_E2E_KUBECTL in the e2e suite: a wrapper that
// names the kind context), so no call depends on the default context (AGENTS.md, "Explicit cluster, always").
// The copy helpers act on a kind node through docker (Kube.Docker), because a distroless container has no shell
// and no kill.
package bench

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// Kube runs kubectl and docker for the bench.
type Kube struct {
	// Kubectl is a kubectl bound to the cluster under test.
	Kubectl string
	// Docker is the docker CLI that reaches the kind nodes (default "docker").
	Docker string
}

func (k Kube) docker() string {
	if k.Docker == "" {
		return "docker"
	}
	return k.Docker
}

// run runs a command and returns its standard output. stdin may be empty.
func run(ctx context.Context, stdin string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // kubectl and docker of the bench, with the arguments of its helpers
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// Kubectl runs kubectl with args.
func (k Kube) kubectl(ctx context.Context, args ...string) (string, error) {
	if k.Kubectl == "" {
		return "", fmt.Errorf("bench: no kubectl given")
	}
	return run(ctx, "", k.Kubectl, args...)
}

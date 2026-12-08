// SPDX-License-Identifier: Apache-2.0

package a2atools_test

import (
	"context"
	"os"
	"strings"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// fileCredentials reads a target's credential from its file as it is. It stands in for the gateway's source,
// which opens only a sealed MCP credential (ADR 0097 12.5 step 3): these specs test the A2A client, and the
// delivery of a remote agent's credential (ADR 0123 decision 10) is not built yet.
type fileCredentials struct{}

func (fileCredentials) Credential(_ context.Context, t gateway.MCPTarget, _ gateway.AgentRef) (mcpgateway.Credential, error) {
	if t.CredentialHeader == "" || t.CredentialFile == "" {
		return mcpgateway.Credential{Kind: mcpgateway.CredentialNone}, nil
	}
	b, err := os.ReadFile(t.CredentialFile)
	if err != nil {
		return mcpgateway.Credential{}, err
	}
	return mcpgateway.Credential{
		Kind: mcpgateway.CredentialStatic, Header: t.CredentialHeader,
		Value: t.CredentialPrefix + strings.TrimRight(string(b), "\r\n"),
	}, nil
}

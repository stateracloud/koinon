// SPDX-License-Identifier: Apache-2.0

//go:build !load

package koinongateway

import "github.com/stateracloud/koinon/internal/mcpgateway"

// loadCredentials is nil outside the load suite: the sealed MCP credentials open only with the keys of the key
// loader (loadkeys_on.go has the load suite's keys).
func loadCredentials() mcpgateway.CredentialSource { return nil }

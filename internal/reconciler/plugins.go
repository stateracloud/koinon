// SPDX-License-Identifier: Apache-2.0

package reconciler

import "github.com/stateracloud/koinon/internal/codehost"

// NPMRegistryHost is the registry plugin installs read from. koinon-agentd points npm at the gateway's
// route for it (codehost.EgressNPMConfig).
const NPMRegistryHost = codehost.NPMRegistryHost

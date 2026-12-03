// SPDX-License-Identifier: Apache-2.0

package gateway

import "github.com/stateracloud/koinon/internal/gateway/route"

// SealedRef names one sealed envelope that the State refers to (route.SealedRef).
type SealedRef = route.SealedRef

// KindForge is the kind of a sealed forge credential. The kind decides which half of a gateway copy may fetch
// the envelope: the forge credentials of the egress routes ride on the MCP half (a copy acks them with it, and
// only a copy that loads the gateway keys for the MCP path can open them).
const KindForge = "forge"

// MaxFetchRefs is the most credentials one FetchCredentials call names.
const MaxFetchRefs = 64

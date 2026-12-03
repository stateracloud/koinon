// SPDX-License-Identifier: Apache-2.0

package credfetch

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/stateracloud/koinon/internal/gateway"
)

// Keyless is the credential store of a gateway copy that serves the egress routes of the MCP half but holds
// no gateway recipient key. It cannot open a sealed envelope, so it fetches none: it reports each credential
// that the newest State names as a fault with reason unknown_key. The reconciler then keeps the route of
// each such credential "not served" (fail closed), and the copy never acks a forge credential it cannot open.
type Keyless struct {
	mu   sync.RWMutex
	want []gateway.SealedRef
}

// NewKeyless returns a Keyless store.
func NewKeyless() *Keyless { return &Keyless{} }

// Sync records refs, the credentials that the newest State names. It fetches nothing.
func (k *Keyless) Sync(_ context.Context, refs []gateway.SealedRef) {
	refs = slices.Clone(refs)
	slices.SortFunc(refs, func(a, b gateway.SealedRef) int {
		return strings.Compare(a.OrgID+" "+a.ID+" "+a.Hash, b.OrgID+" "+b.ID+" "+b.Hash)
	})
	refs = slices.Compact(refs)
	k.mu.Lock()
	k.want = refs
	k.mu.Unlock()
}

// Faults lists every credential that the newest State names, each with reason unknown_key
// (gateway.FaultSource).
func (k *Keyless) Faults() []gateway.CredentialFault {
	k.mu.RLock()
	defer k.mu.RUnlock()
	out := make([]gateway.CredentialFault, 0, len(k.want))
	for _, r := range k.want {
		out = append(out, gateway.CredentialFault{ID: r.ID, Hash: r.Hash, Reason: gateway.FaultUnknownKey})
	}
	slices.SortFunc(out, func(a, b gateway.CredentialFault) int {
		return strings.Compare(a.ID+"\x00"+a.Hash, b.ID+"\x00"+b.Hash)
	})
	return out
}

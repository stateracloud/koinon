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
// that the applied revision names as a fault with reason unknown_key. The reconciler then keeps the route of
// each such credential "not served" (fail closed), and the copy never acks a forge credential it cannot open.
type Keyless struct {
	mu     sync.RWMutex
	active []gateway.SealedRef
}

// NewKeyless returns a Keyless store.
func NewKeyless() *Keyless { return &Keyless{} }

// Sync fetches nothing: a copy without a key cannot open an envelope.
func (*Keyless) Sync(context.Context, []gateway.SealedRef) {}

// Activate records refs, the credentials that the applied revision names.
func (k *Keyless) Activate(refs []gateway.SealedRef) {
	refs = sortRefs(refs)
	k.mu.Lock()
	k.active = refs
	k.mu.Unlock()
}

// Serve does nothing: a copy without a key holds no envelope.
func (*Keyless) Serve([]gateway.SealedRef) {}

// Faults lists every credential that the applied revision names, each with reason unknown_key
// (gateway.FaultSource).
func (k *Keyless) Faults() []gateway.CredentialFault {
	k.mu.RLock()
	defer k.mu.RUnlock()
	out := make([]gateway.CredentialFault, 0, len(k.active))
	for _, r := range k.active {
		out = append(out, gateway.CredentialFault{ID: r.ID, Hash: r.Hash, Reason: gateway.FaultUnknownKey})
	}
	slices.SortFunc(out, func(a, b gateway.CredentialFault) int {
		return strings.Compare(a.ID+"\x00"+a.Hash, b.ID+"\x00"+b.Hash)
	})
	return out
}

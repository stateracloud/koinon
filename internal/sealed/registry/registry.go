// SPDX-License-Identifier: Apache-2.0

// Package registry is the explicit list of the sealed columns of Koinon (ADR 0131). Each owner declares
// its columns in a SealedColumns function; this package lists the owners. Rotation, verify, forget and
// the trace router read the list here and keep none of their own.
//
// A new owner of a sealed column adds one line to [Columns]. TestEveryDeclaredColumnIsListed fails for an
// owner that declares a column and is not listed, and TestEveryBindingIsListed for a secretstore.Binding
// in the code that names a column that is not listed.
package registry

import (
	"sync"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/checkpoint"
	"github.com/stateracloud/koinon/internal/connections"
	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/passportmint"
	"github.com/stateracloud/koinon/internal/registryconn"
	"github.com/stateracloud/koinon/internal/remoteagents"
	"github.com/stateracloud/koinon/internal/savedwork"
	"github.com/stateracloud/koinon/internal/sealed"
	"github.com/stateracloud/koinon/internal/tracedest"
)

// Columns lists every place Koinon stores an envelope, in the order the key commands walk them.
func Columns() []sealed.Column {
	var out []sealed.Column
	for _, owner := range [][]sealed.Column{
		catalog.SealedColumns(),
		connections.SealedColumns(),
		savedwork.SealedColumns(),
		mcpservers.SealedColumns(),
		mcpsignin.SealedColumns(),
		passportkeys.SealedColumns(),
		passportmint.SealedColumns(),
		remoteagents.SealedColumns(),
		checkpoint.SealedColumns(),
		tracedest.SealedColumns(),
		registryconn.SealedColumns(),
	} {
		out = append(out, owner...)
	}
	return out
}

var (
	once sync.Once
	set  *sealed.Set
)

// Set is the checked [sealed.Set] of [Columns]. It panics at first use when the list is invalid: that is
// a programming error, and a test of this package covers it.
func Set() *sealed.Set {
	once.Do(func() {
		s, err := sealed.NewSet(Columns()...)
		if err != nil {
			panic(err)
		}
		set = s
	})
	return set
}

// Transient lists bindings whose envelopes no table stores, so they are not in [Columns] and the key
// commands have no rows of them to read, rewrap or retire. An agent's forge token (#1086 part C,
// ADR 0097) is minted from its connection and sealed at once to the gateway's recipient key, never to
// a KEK; the reconciler seals it again when the recipient key changes, so no rotation strands it.
func Transient() []sealed.Column {
	return []sealed.Column{
		{Table: forgecredfile.AgentsTable, Column: forgecredfile.TokenColumn},
	}
}

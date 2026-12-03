// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/reconciler/gatewayplan"
)

// A run of an agent with a Substrate actor waits for the State revision that carries the actor, and for the
// one that carries its forge credential: the later of the two (issues #1386 and #1489).
func TestForgeWantWaitsForTheActorRevision(t *testing.T) {
	r := &Reconciler{backend: namingBackend{}}
	const cred = "org/acme/agent/a1/codehost"
	actor := gatewayplan.Actor{Atespace: "ws-acme", Name: "ka-a1-0a1b2c3d", UID: "uid-1"}
	w := &work{
		agent:        store.Agent{Status: store.AgentStatusActive},
		forgeExpects: true,
		forge:        &gatewayplan.ForgeCredential{Name: cred},
		actor:        &actor,
	}
	r.noteForge([]route.Credential{{Name: cred}}, 4)

	if row, ok := r.forgeWant(w); !ok || row.rev != 0 {
		t.Fatalf("no revision holds the actor yet: want rev 0, got %+v %v", row, ok)
	}

	held := []gateway.EgressActor{{Atespace: actor.Atespace, Name: actor.Name, UID: actor.UID, Org: "acme", Agent: "a1"}}
	r.noteActors(held, 6)
	r.noteForge([]route.Credential{{Name: cred}}, 6)
	if row, _ := r.forgeWant(w); row.rev != 6 {
		t.Fatalf("want the actor revision 6, got %d", row.rev)
	}

	r.noteActors(held, 9)
	if row, _ := r.forgeWant(w); row.rev != 6 {
		t.Fatalf("a later revision keeps the first one that held the actor: got %d", row.rev)
	}

	next := actor
	next.UID = "uid-2"
	w.actor = &next
	if row, _ := r.forgeWant(w); row.rev != 0 {
		t.Fatalf("a new UID waits for a revision that holds it: got %d", row.rev)
	}

	w.actor = nil
	if row, ok := r.forgeWant(w); !ok || row.rev != 0 {
		t.Fatalf("a backend that names actors waits for the actor: want rev 0, got %+v %v", row, ok)
	}

	// Issue #1489: without a forge grant the row waits for the actor only.
	w.actor, w.forgeExpects, w.forge = &actor, false, nil
	if row, ok := r.forgeWant(w); !ok || row.rev != 6 || row.failure != "" {
		t.Fatalf("an actor-only row waits for the first revision that held the actor: got %+v %v", row, ok)
	}

	w.agent.Status = store.AgentStatusArchived
	if _, ok := r.forgeWant(w); ok {
		t.Fatal("an agent that is not active has no row")
	}

	// A backend that does not name actors: only the forge credential counts, and no grant means no row.
	r.backend = nil
	w.agent.Status = store.AgentStatusActive
	if _, ok := r.forgeWant(w); ok {
		t.Fatal("without a forge grant and without actor names there is no row")
	}
	w.forgeExpects, w.forge = true, &gatewayplan.ForgeCredential{Name: cred}
	if row, ok := r.forgeWant(w); !ok || row.rev != 4 {
		t.Fatalf("without actor names the credential revision counts: got %+v %v", row, ok)
	}
}

// Issue #1548: a row this install may not run keeps its key in the plan, but gets no actor and no forge binding,
// and its forge row waits with no failure. The same holds for a failed rehome, a row that waits for its agent to be
// active, a row that still names another install's atespace, and a row a sandbox job found foreign.
func TestPlanAgentOfABlockedRowKeepsTheKeyOnly(t *testing.T) {
	owner := execution.OwnerID("koinon_test_not-a-real-mark")
	org := [16]byte{1}
	own := execution.InstallWorkspaceName(owner, org)
	key := gateway.Key{ID: "k1", Hash: "h1"}
	base := func() *work {
		return &work{
			agent:        store.Agent{Status: store.AgentStatusActive},
			key:          key,
			forgeExpects: true,
			forge:        &gatewayplan.ForgeCredential{Name: "org/acme/agent/a1/codehost", ID: "forge-x"},
			forgeEnv:     &staterev.Envelope{},
			sb: store.AgentSandbox{
				Workspace: own, State: store.SandboxStateReady,
				ActorName: pgtype.Text{String: "ka-a1-0a1b2c3d", Valid: true}, ActorUid: pgtype.Text{String: "uid-1", Valid: true},
			},
		}
	}
	r := &Reconciler{backend: namingBackend{}, cfg: Config{InstallOwner: owner}}

	if a := r.planAgent(base()); a.Actor == nil || a.Forge == nil {
		t.Fatalf("a row of this install's atespace keeps its actor and forge: got %+v", a)
	}
	cases := map[string]func(w *work){
		"failed rehome":      func(w *work) { w.sandboxErr = errors.New("the provisioner could not ensure atespace") },
		"foreign in prepare": func(w *work) { w.sandboxErr = fmt.Errorf("atespace: %w", execution.ErrForeign) },
		"waits for active":   func(w *work) { w.rehomeWaits = true },
		"another atespace":   func(w *work) { w.sb.Workspace = execution.WorkspaceName(org) },
		"foreign in a job":   func(w *work) { w.sb.Reason = ForeignReason },
	}
	for name, mod := range cases {
		w := base()
		mod(w)
		a := r.planAgent(w)
		if a.Key != key {
			t.Errorf("%s: the key stays in the plan, got %+v", name, a.Key)
		}
		if a.Actor != nil || w.actor != nil {
			t.Errorf("%s: no actor in the plan, got %+v", name, a.Actor)
		}
		if a.Forge != nil || w.forge != nil || w.forgeEnv != nil {
			t.Errorf("%s: no forge binding in the plan, got %+v", name, a.Forge)
		}
		if row, ok := r.forgeWant(w); !ok || row.rev != 0 || row.failure != "" {
			t.Errorf("%s: the forge row waits with no failure, got %+v %v", name, row, ok)
		}
	}
}

// namingBackend is a backend that names actors, as the Substrate driver does. Only NewActorName is used.
type namingBackend struct{ execution.Compute }

func (namingBackend) NewActorName(sandbox string) string { return sandbox + "-0a1b2c3d" }

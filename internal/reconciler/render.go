// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/agentresources"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/sandboxres"
	"github.com/stateracloud/koinon/templates"
)

// Harness is what the reconciler needs to know about a harness (ADR 0035).
type Harness struct {
	// Image is the harness image reference.
	Image string
}

// rendered reports whether the reconciler renders the harness: it has an image.
func (f Harness) rendered() bool { return f.Image != "" }

// GatewayKeyEnvVar names the environment variable that holds the agent's gateway key in the harness's
// process: the OpenAI-compatible key every harness reads (harnesses/opencode/README.md).
const GatewayKeyEnvVar = "OPENAI_API_KEY"

// sandboxSpec renders the agent's sandbox and the hash of everything in it that cannot change in
// place. It carries no environment, no credential and no network rule: the gateway holds the credentials
// and the per-route rules (ADR 0097), and the execution layer's network is default-deny. res are the
// effective resources (sandboxResources); they are part of the hash, so a changed template or platform
// setting recreates the sandbox, as a changed image does (ADR 0083).
func (r *Reconciler) sandboxSpec(org, agent pgtype.UUID, names execution.AgentNames, f Harness, res templates.Resources) (execution.SandboxSpec, string) {
	spec := execution.SandboxSpec{
		Name:             names.Sandbox,
		Image:            f.Image,
		RuntimeClassName: r.cfg.RuntimeClassName,
		Labels:           ownerLabels(org, agent),
		CPURequest:       res.CPU.Request,
		CPULimit:         res.CPU.Limit,
		MemoryRequest:    res.Memory.Request,
		MemoryLimit:      res.Memory.Limit,
	}
	hash := specHash(spec)
	spec.Labels[LabelSpecHash] = hash
	return spec, hash
}

// specHash covers the fields that cannot change on an existing sandbox.
func specHash(s execution.SandboxSpec) string {
	b, err := json.Marshal(struct {
		Image, RuntimeClassName    string
		CPURequest, CPULimit       string
		MemoryRequest, MemoryLimit string
		Command                    []string
		Labels                     map[string]string
	}{
		s.Image, s.RuntimeClassName,
		s.CPURequest, s.CPULimit, s.MemoryRequest, s.MemoryLimit,
		s.Command, maps.Clone(s.Labels),
	})
	if err != nil {
		panic(err) // plain strings and slices always marshal
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// sandboxResources is the agent's effective sandbox size: the agent's own override, else its
// version's template values, else the platform default, clamped to the platform bounds (sandboxres;
// ADR 0083). The bounds are applied again here although the API checked the override, because the
// bounds can change after it was stored. A clamp is logged once per change, not once per pass.
func (r *Reconciler) sandboxResources(w *work) templates.Resources {
	res, clamps := r.cfg.SandboxResources.Effective(sandboxres.Overlay(w.cfg.Resources, agentresources.OverrideOf(w.agent)))
	id := execution.UUIDString(w.agent.ID.Bytes)
	var msg string
	for _, c := range clamps {
		msg += c.String() + "; "
	}
	r.clampMu.Lock()
	defer r.clampMu.Unlock()
	if r.clampLogged == nil {
		r.clampLogged = map[string]string{}
	}
	if r.clampLogged[id] != msg {
		if msg == "" {
			delete(r.clampLogged, id)
		} else {
			r.clampLogged[id] = msg
			r.log.Warn("the sandbox resources were clamped to the platform bounds", "org", w.org.Slug, "agent", id, "clamped", msg)
		}
	}
	return res
}

// sandboxState maps a sandbox phase to the state agentd reads.
func sandboxState(p execution.Phase) store.SandboxState {
	switch p {
	case execution.PhaseProvisioning, execution.PhaseStarting:
		return store.SandboxStateStarting
	case execution.PhaseReady:
		return store.SandboxStateReady
	case execution.PhaseStopping:
		return store.SandboxStateStopping
	case execution.PhaseStopped, execution.PhaseSuspended:
		return store.SandboxStateStopped
	case execution.PhaseDeleting:
		return store.SandboxStateDeleting
	default: // Error, Completed (the main process exited) and Unknown
		return store.SandboxStateError
	}
}

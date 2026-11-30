// SPDX-License-Identifier: Apache-2.0

package agentenv

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/stateracloud/koinon/internal/db/store"
)

// Value shapes of the value column of agent_environment_entries, one per [Kind] of an entry. A registry
// request is stored as one network entry per host of its preset.
type (
	// NetworkValue is a host pattern with its extra methods.
	NetworkValue struct {
		Host    string   `json:"host"`
		Methods []string `json:"methods,omitempty"`
	}
	// ToolValue is a mise tool and an optional version.
	ToolValue struct {
		Name    string `json:"name"`
		Version string `json:"version,omitempty"`
	}
	// EnvVarValue is a non-secret environment variable.
	EnvVarValue struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	// SetupStepValue is an idempotent command that agentd replays.
	SetupStepValue struct {
		Command string `json:"command"`
	}
)

// Spec is the effective environment of one agent: the active, unexpired entries, in the order they were
// made. It is what the reconciler turns into routes and what agentd replays on a new or restored sandbox.
type Spec struct {
	Patterns []Pattern
	Tools    []ToolValue
	Env      []EnvVarValue
	Steps    []string
}

// SpecOf builds the spec from the active rows of one agent. Every value is checked again, whatever the
// policy decided when the row was written: a row that does not pass is an error, never skipped, so the
// caller can fail closed and say why. level is the agent's level; at the off level the spec is empty.
func SpecOf(level Level, rows []store.AgentEnvironmentEntry) (Spec, error) {
	var s Spec
	if level == LevelOff {
		return s, nil
	}
	for _, r := range rows {
		if r.State != "active" {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(r.Value))
		dec.DisallowUnknownFields()
		switch Kind(r.Kind) {
		case KindNetwork:
			var v NetworkValue
			if err := dec.Decode(&v); err != nil {
				return Spec{}, fmt.Errorf("agent environment entry %x: %w", r.ID.Bytes, err)
			}
			if d := Decide(Request{Kind: KindNetwork, Patterns: []string{v.Host}, Methods: v.Methods}, LevelUnrestricted, Ceiling{UnrestrictedEnabled: true}); d.Outcome == Deny {
				return Spec{}, fmt.Errorf("agent environment entry %x: network: %s", r.ID.Bytes, d.Reason)
			}
			s.Patterns = append(s.Patterns, Pattern{Host: v.Host, Methods: slices.Clone(v.Methods)})
		case KindTool:
			var v ToolValue
			if err := dec.Decode(&v); err != nil {
				return Spec{}, fmt.Errorf("agent environment entry %x: %w", r.ID.Bytes, err)
			}
			if err := validTool(v.Name, v.Version); err != nil {
				return Spec{}, fmt.Errorf("agent environment entry %x: %w", r.ID.Bytes, err)
			}
			s.Tools = append(s.Tools, v)
		case KindEnvVar:
			var v EnvVarValue
			if err := dec.Decode(&v); err != nil {
				return Spec{}, fmt.Errorf("agent environment entry %x: %w", r.ID.Bytes, err)
			}
			if d := Decide(Request{Kind: KindEnvVar, Name: v.Name, Value: v.Value}, LevelDefault, Ceiling{}); d.Outcome == Deny {
				return Spec{}, fmt.Errorf("agent environment entry %x: env_var: %s", r.ID.Bytes, d.Reason)
			}
			s.Env = append(s.Env, v)
		case KindSetupStep:
			var v SetupStepValue
			if err := dec.Decode(&v); err != nil {
				return Spec{}, fmt.Errorf("agent environment entry %x: %w", r.ID.Bytes, err)
			}
			if d := Decide(Request{Kind: KindSetupStep, Command: v.Command}, LevelDefault, Ceiling{}); d.Outcome == Deny {
				return Spec{}, fmt.Errorf("agent environment entry %x: setup_step: %s", r.ID.Bytes, d.Reason)
			}
			s.Steps = append(s.Steps, v.Command)
		default:
			return Spec{}, fmt.Errorf("agent environment entry %x: unknown kind %q", r.ID.Bytes, r.Kind)
		}
	}
	return s, nil
}

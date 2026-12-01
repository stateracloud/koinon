// SPDX-License-Identifier: Apache-2.0

package agentenv

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// MaxToolArgsBytes bounds the arguments of one environment_request call.
const MaxToolArgsBytes = 16 << 10

// maxToolPatterns bounds the host patterns of one call.
const maxToolPatterns = 20

// ToolArgs are the arguments of the gateway tool environment_request (ADR 0129 decision 4). One call carries
// one request of one kind.
type ToolArgs struct {
	Kind     string   `json:"kind"`
	Patterns []string `json:"patterns,omitempty"`
	Methods  []string `json:"methods,omitempty"`
	Preset   string   `json:"preset,omitempty"`
	Name     string   `json:"name,omitempty"`
	Value    string   `json:"value,omitempty"`
	Command  string   `json:"command,omitempty"`
	Purpose  string   `json:"purpose,omitempty"`
}

// ParseToolArgs reads the arguments of a tool call. An unknown field is an error, so a model that sends a
// field the tool does not take learns it. The result is a request only in shape: [Decide] judges it.
func ParseToolArgs(raw []byte) (Request, error) {
	if len(raw) > MaxToolArgsBytes {
		return Request{}, fmt.Errorf("the arguments are larger than %d bytes", MaxToolArgsBytes)
	}
	var a ToolArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return Request{}, errors.New("the arguments are not a valid environment_request object")
	}
	k := Kind(a.Kind)
	if !isKind(k) {
		return Request{}, fmt.Errorf("kind must be one of %v", Kinds())
	}
	if len(a.Patterns) > maxToolPatterns {
		return Request{}, fmt.Errorf("at most %d patterns in one request", maxToolPatterns)
	}
	return Request{
		Kind: k, Patterns: a.Patterns, Methods: a.Methods, Preset: a.Preset, Name: a.Name, Value: a.Value,
		Command: a.Command, Purpose: a.Purpose,
	}, nil
}

func isKind(k Kind) bool {
	for _, c := range Kinds() {
		if c == k {
			return true
		}
	}
	return false
}

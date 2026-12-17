// SPDX-License-Identifier: Apache-2.0

// Package mcpargs is the canonical form of the arguments of an MCP tool call, and its hash. The approval-gated proxy
// records the hash of the arguments a person approves (mcpask), and koinon-gateway hashes the arguments of the
// executor's call the same way for the approval passport (ADR 0073 amendment 2026-12-14, D3.2), so a transport that
// encodes the arguments again does not change the hash.
package mcpargs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// Canonical is the canonical form of raw: the object decoded with its numbers as sent and encoded again by
// encoding/json, so the keys are sorted and there is no white space. Empty arguments are {}. Anything but a JSON
// object is an error.
func Canonical(raw json.RawMessage) ([]byte, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []byte("{}"), nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("the arguments must be a JSON object: %w", err)
	}
	if v == nil {
		v = map[string]any{}
	}
	return json.Marshal(v)
}

// Hash is the hex SHA-256 of canonical.
func Hash(canonical []byte) string {
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"testing"
	"time"

	"github.com/stateracloud/koinon/internal/gateway"
)

// TestServedNamesOnlyAFreshVettedList checks the set that lets an all grant's call name its tool on a span (#1838):
// only a tool that a list served within the TTL counts, and a withheld list counts for nothing.
func TestServedNamesOnlyAFreshVettedList(t *testing.T) {
	k := poolKey{target: "t", agent: gateway.AgentRef{Org: "o", Name: "a"}}
	var s leftOutSet
	s.set(k, []string{"read_item"}, nil, nil)
	if !s.serves(k, "read_item", time.Minute) {
		t.Fatal("a tool of a fresh vetted list is not served")
	}
	if s.serves(k, "other", time.Minute) {
		t.Fatal("a tool outside the vetted list is served")
	}
	if s.serves(k, "read_item", 0) {
		t.Fatal("a tool of a list older than the TTL is served")
	}
	s.withheld(k)
	if s.serves(k, "read_item", time.Minute) {
		t.Fatal("a tool is served after the guard withheld the list")
	}
}

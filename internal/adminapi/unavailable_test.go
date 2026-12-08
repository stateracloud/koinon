// SPDX-License-Identifier: Apache-2.0

package adminapi_test

import (
	"fmt"
	"net/http"
	"testing"

	connect "connectrpc.com/connect/v2"

	"github.com/stateracloud/koinon/internal/adminapi"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/tokens"
	"github.com/stateracloud/koinon/pricing"
)

// connect.CodeUnavailable (a busy org queue on Run now) must surface as HTTP 503 with code
// unavailable and the original message, not as 500 internal (#529).
func TestUnavailableIs503(t *testing.T) {
	s := adminapi.New(nil, &catalog.Service{}, &tokens.Service{}, nil, pricing.Embedded())
	const msg = "the organisation's queue is busy; run the trigger again in a moment"
	status, e := adminapi.Problem(s, connect.NewError(connect.CodeUnavailable, msg))
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want %d", status, http.StatusServiceUnavailable)
	}
	if e.Error.Code != adminapi.Unavailable {
		t.Fatalf("code %q, want %q", e.Error.Code, adminapi.Unavailable)
	}
	if e.Error.Message != msg {
		t.Fatalf("message %q, want %q", e.Error.Message, msg)
	}
}

// An MCP credential saved before the gateway key is active is refused, never stored in another format (ADR 0097
// 12.5 step 3): it is 503 unavailable with the reason, so a client retries.
func TestNoGatewayKeyIs503(t *testing.T) {
	s := adminapi.New(nil, &catalog.Service{}, &tokens.Service{}, nil, pricing.Embedded())
	status, e := adminapi.Problem(s, fmt.Errorf("create: %w", mcpservers.ErrNoGatewayKey))
	if status != http.StatusServiceUnavailable || e.Error.Code != adminapi.Unavailable {
		t.Fatalf("status %d code %q, want %d %q", status, e.Error.Code, http.StatusServiceUnavailable, adminapi.Unavailable)
	}
	if e.Error.Message != fmt.Errorf("create: %w", mcpservers.ErrNoGatewayKey).Error() {
		t.Fatalf("message %q", e.Error.Message)
	}
}

// SPDX-License-Identifier: Apache-2.0

package adminapi_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stateracloud/koinon/internal/adminapi"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/probelimit"
	"github.com/stateracloud/koinon/internal/tokens"
	"github.com/stateracloud/koinon/pricing"
)

// An add-time check over the per-org limit of outward probes is HTTP 429 with the code resource_exhausted and the
// same text each time (issue #1857).
func TestProbeLimitIs429(t *testing.T) {
	s := adminapi.New(nil, &catalog.Service{}, &tokens.Service{}, nil, pricing.Embedded())
	status, e := adminapi.Problem(s, fmt.Errorf("create: %w", probelimit.ErrLimited))
	if status != http.StatusTooManyRequests || string(e.Error.Code) != "resource_exhausted" {
		t.Fatalf("status %d code %q, want %d resource_exhausted", status, e.Error.Code, http.StatusTooManyRequests)
	}
	if e.Error.Message != probelimit.ErrLimited.Error() {
		t.Fatalf("message %q, want %q", e.Error.Message, probelimit.ErrLimited.Error())
	}
}

// SPDX-License-Identifier: Apache-2.0

package acp

import (
	"context"
	"strings"
	"testing"

	sdk "github.com/coder/acp-go-sdk"
)

// classify (acp.go) drops every message without an id except session/update. For notifications
// that is right only while client has neither of the two optional handlers below: the SDK would
// hand extension methods and auth/status_update to them. If this test fails, a notification now
// has a handler: make classify keep it.
//
// elicitation/complete is a notification of the Client interface itself, so client must have
// CompleteElicitation; it ignores every call, and the drop is right while it does (see
// client.CompleteElicitation). The optional request interface (sdk.ClientUnstableMessageMcp)
// needs no guard: without an id the rule above drops it, and with an id it does not pass through
// classify.
func TestClientImplementsNoNotificationHandler(t *testing.T) {
	var c any = client{}
	if _, ok := c.(sdk.ExtensionMethodHandler); ok {
		t.Error("client implements sdk.ExtensionMethodHandler: classify must stop dropping extension methods")
	}
	if _, ok := c.(sdk.ClientUnstableAuthStatusUpdate); ok {
		t.Error("client implements sdk.ClientUnstableAuthStatusUpdate: classify must stop dropping auth/status_update")
	}
	if err := (client{}).CompleteElicitation(context.Background(), sdk.CompleteElicitationNotification{ElicitationId: "e1"}); err != nil {
		t.Errorf("CompleteElicitation = %v, want nil: the client ignores every elicitation id", err)
	}
}

func TestTruncateMethod(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{
		{"abc", 5, "abc"},
		{"abcdef", 3, "abc"},
		{"ab\u00e9", 3, "ab"},
		{"a\u20ac", 3, "a"},
		{"a\U0001F600", 4, "a"},
		{"\u00e9\u00e9", 2, "\u00e9"},
		{"\u00e9", 1, ""},
	} {
		if got := truncateMethod(c.in, c.n); got != c.want {
			t.Errorf("truncateMethod(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
	long := strings.Repeat("\u00e9", 80)
	if got := truncateMethod(long, maxDropMethodBytes); len(got) > maxDropMethodBytes || !strings.HasPrefix(long, got) {
		t.Errorf("long method cut to %d bytes: %q", len(got), got)
	}
}

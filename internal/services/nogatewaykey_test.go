// SPDX-License-Identifier: Apache-2.0

package services

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/mcpservers"
)

// The Connect twin of adminapi's TestNoGatewayKeyIs503: with no active gateway recipient key, a credential write is
// Unavailable, and the message is the error's own (ADR 0097 decision 12, slice 5).
var _ = Describe("an MCP credential write with no gateway recipient key", func() {
	It("is Unavailable and says why", func() {
		err := (&Server{}).catalogError(fmt.Errorf("create: %w", mcpservers.ErrNoGatewayKey))
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
		var ce *connect.Error
		Expect(errors.As(err, &ce)).To(BeTrue())
		Expect(ce.Message()).To(Equal(fmt.Errorf("create: %w", mcpservers.ErrNoGatewayKey).Error()))
	})
})

// SPDX-License-Identifier: Apache-2.0

package keyset_test

import (
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/keyset"
	"github.com/stateracloud/koinon/internal/secretstore"
)

var _ = Describe("failureKind", func() {
	It("files an unsupported envelope format or algorithm under envelope", func() {
		err := fmt.Errorf("row: %w", secretstore.ErrUnsupportedFormat)
		Expect(keyset.FailureKind(err)).To(Equal("envelope"))
	})
	It("keeps the other kinds apart", func() {
		Expect(keyset.FailureKind(secretstore.ErrOpen)).To(Equal("open"))
		Expect(keyset.FailureKind(errors.New("connection reset"))).To(Equal("database"))
	})
})

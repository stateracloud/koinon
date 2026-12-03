// SPDX-License-Identifier: Apache-2.0

package egress_test

import (
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// held is the envelope store of a spec.
type held map[route.SealedRef][]byte

func (h held) Envelope(r route.SealedRef) ([]byte, bool) { b, ok := h[r]; return b, ok }

var _ = Describe("SealedCredentials", func() {
	const (
		value = "koinon_test_not-a-real-token"
		org   = "0b9f1a2c-1111-4c2d-8e3f-000000000001"
		agent = "0b9f1a2c-2222-4c2d-8e3f-000000000002"
		other = "0b9f1a2c-3333-4c2d-8e3f-000000000003"
	)
	var (
		gk       *secretstore.RecipientKey
		store    held
		failures []string
	)
	// seal seals plain for (bindOrg, bindAgent) and returns the envelope and the ref that names it for
	// (nameOrg, nameAgent).
	seal := func(to *secretstore.RecipientKey, bindOrg, bindAgent, nameOrg, nameAgent, plain string) (route.SealedRef, []byte) {
		env, err := secretstore.SealV2(to.Public(), forgecredfile.Binding(bindOrg, bindAgent), []byte(plain))
		Expect(err).NotTo(HaveOccurred())
		b, err := json.Marshal(env)
		Expect(err).NotTo(HaveOccurred())
		ref := route.SealedRef{OrgID: nameOrg, ID: forgecredfile.IDPrefix + nameAgent, Hash: forgecredfile.Hash(b)}
		return ref, b
	}
	open := func(ref route.SealedRef, b []byte, credAgent string) (string, error) {
		if b != nil {
			store[ref] = b
		}
		s := egress.SealedCredentials{Keys: secretstore.NewRecipientKeyring(gk), Envelopes: store, OnOpenFailure: func(r string) { failures = append(failures, r) }}
		return s.Open(route.Credential{Name: "c", Org: "acme", Agent: credAgent, OrgID: ref.OrgID, ID: ref.ID, Hash: ref.Hash, Scheme: route.SchemeBasic, User: "x-access-token"})
	}

	BeforeEach(func() {
		var err error
		gk, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		store = held{}
		failures = nil
	})

	It("opens the envelope of the route's agent", func() {
		ref, b := seal(gk, org, agent, org, agent, value+"\n")
		v, err := open(ref, b, agent)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal(value))
		Expect(failures).To(BeEmpty())
	})

	It("refuses the envelope of another agent before it reads it", func() {
		ref, b := seal(gk, org, agent, org, agent, value)
		_, err := open(ref, b, other)
		var oe *egress.OpenError
		Expect(err).To(BeAssignableToTypeOf(oe))
		Expect(failures).To(Equal([]string{"format"}))
	})

	It("refuses an envelope named for another agent", func() {
		ref, b := seal(gk, org, agent, org, other, value)
		_, err := open(ref, b, other)
		Expect(err).To(HaveOccurred())
		Expect(failures).To(Equal([]string{"open"}))
	})

	It("refuses an envelope named for another org", func() {
		ref, b := seal(gk, org, agent, other, agent, value)
		_, err := open(ref, b, agent)
		Expect(err).To(HaveOccurred())
		Expect(failures).To(Equal([]string{"open"}))
	})

	It("refuses an envelope whose hash is not the one that was named", func() {
		ref, _ := seal(gk, org, agent, org, agent, value)
		_, b2 := seal(gk, org, agent, org, agent, value)
		_, err := open(ref, b2, agent)
		Expect(err).To(HaveOccurred())
		Expect(failures).To(Equal([]string{egress.ReasonHashMismatch}))
	})

	It("refuses an envelope of another key", func() {
		k2, err := secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		ref, b := seal(k2, org, agent, org, agent, value)
		_, err = open(ref, b, agent)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring(value))
		Expect(failures).To(Equal([]string{"unknown_key"}))
		Expect(egress.FaultReasonOf(err)).To(Equal(gateway.FaultUnknownKey))
	})

	It("refuses a plaintext envelope", func() {
		b := []byte(value)
		ref := route.SealedRef{OrgID: org, ID: forgecredfile.IDPrefix + agent, Hash: forgecredfile.Hash(b)}
		_, err := open(ref, b, agent)
		Expect(err).To(HaveOccurred())
		Expect(failures).To(Equal([]string{"format"}))
		Expect(egress.FaultReasonOf(err)).To(Equal(gateway.FaultFormat))
	})

	It("refuses a value that cannot go in a header", func() {
		ref, b := seal(gk, org, agent, org, agent, "koinon test\r\nX-Evil: 1")
		_, err := open(ref, b, agent)
		Expect(err).To(HaveOccurred())
		Expect(failures).To(Equal([]string{"format"}))
	})

	It("refuses a credential that has not been fetched", func() {
		ref := route.SealedRef{OrgID: org, ID: forgecredfile.IDPrefix + agent, Hash: forgecredfile.Hash([]byte("x"))}
		_, err := open(ref, nil, agent)
		Expect(err).To(MatchError(egress.ErrNotFetched))
	})

	It("refuses every credential with no keys", func() {
		ref, b := seal(gk, org, agent, org, agent, value)
		store[ref] = b
		_, err := egress.SealedCredentials{Envelopes: store}.Open(route.Credential{Agent: agent, OrgID: org, ID: ref.ID, Hash: ref.Hash})
		Expect(err).To(HaveOccurred())
	})
})

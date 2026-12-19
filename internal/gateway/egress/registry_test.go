// SPDX-License-Identifier: Apache-2.0

package egress_test

import (
	"encoding/json"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/registryconn"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// The login of a registry connection (ADR 0139 decision 9, #2005) is a credential of its own kind: the gateway key
// opens its envelope, but the opener of a request refuses it until slice 5 adds the login to requests.
var _ = Describe("The login of a registry connection", func() {
	const (
		login  = "koinon_test_not-a-real-registry-login"
		org    = "0b9f1a2c-1111-4c2d-8e3f-000000000001"
		other  = "0b9f1a2c-3333-4c2d-8e3f-000000000003"
		connID = "0b9f1a2c-4444-4c2d-8e3f-000000000004"
	)
	var gk *secretstore.RecipientKey
	BeforeEach(func() {
		var err error
		gk, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
	})
	uuid := func(s string) pgtype.UUID {
		var u pgtype.UUID
		Expect(u.Scan(s)).To(Succeed())
		return u
	}
	// seal seals the login as registryconn.Store does, for the connection of org.
	seal := func(org string) (route.SealedRef, []byte) {
		GinkgoHelper()
		env, err := secretstore.SealV2(gk.Public(), registryconn.Binding(org, connID), []byte(login))
		Expect(err).NotTo(HaveOccurred())
		b, err := json.Marshal(env)
		Expect(err).NotTo(HaveOccurred())
		return route.SealedRef{OrgID: org, ID: registryconn.ID(uuid(connID)), Hash: forgecredfile.Hash(b)}, b
	}
	keys := func() *secretstore.RecipientKeyring { return secretstore.NewRecipientKeyring(gk) }

	It("opens with the gateway key, for its own org and connection only", func() {
		ref, b := seal(org)
		v, err := egress.OpenEnvelope(keys(), ref, b)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal(login))

		moved := ref
		moved.OrgID = other
		_, err = egress.OpenEnvelope(keys(), moved, b)
		Expect(err).To(HaveOccurred())
		asForge := ref
		asForge.ID = forgecredfile.IDPrefix + connID
		_, err = egress.OpenEnvelope(keys(), asForge, b)
		Expect(err).To(HaveOccurred())
	})

	It("is not opened for a request: nothing uses the login yet", func() {
		ref, b := seal(org)
		failures := []string{}
		s := egress.SealedCredentials{Keys: keys(), Envelopes: held{ref: b}, OnOpenFailure: func(r string) { failures = append(failures, r) }}
		v, err := s.Open(route.Credential{
			Name: "org/acme/agent/a1/registry/" + connID, Kind: route.KindRegistry, Org: "acme", Agent: "a1",
			OrgID: ref.OrgID, ID: ref.ID, Hash: ref.Hash, Scheme: route.SchemeBasic, User: "reader",
		})
		Expect(err).To(HaveOccurred())
		Expect(v).To(BeEmpty())
		Expect(err.Error()).NotTo(ContainSubstring(login))
		Expect(failures).NotTo(BeEmpty())
	})
})

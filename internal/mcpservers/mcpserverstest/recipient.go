// SPDX-License-Identifier: Apache-2.0

package mcpserverstest

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2" //nolint:staticcheck // the Ginkgo DSL is dot-imported, as in every spec file
	. "github.com/onsi/gomega"    //nolint:staticcheck // see above

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// Recipient is a gateway key that a spec seals MCP credentials to. It is an mcpservers.RecipientSource: give it
// to Service.WithRecipient. Key is the gateway's side, to open a stored credential.
type Recipient struct {
	Key *secretstore.RecipientKey
}

// Current implements mcpservers.RecipientSource.
func (r Recipient) Current() (secretstore.RecipientPublicKey, error) { return r.Key.Public(), nil }

// NewRecipient makes a gateway key and stores its public row as `retiring`. The database accepts a credential
// sealed to an active or retiring key (migration 00098), and a retiring row never conflicts with the one active
// key that another spec may hold, so every spec can make its own.
func NewRecipient(ctx context.Context, db store.DBTX) Recipient {
	GinkgoHelper()
	k, err := secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
	Expect(err).NotTo(HaveOccurred())
	pub := k.Public()
	_, err = db.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at, retiring_at)
		VALUES ($1, $2, $3, 'retiring', now(), now())`, pub.ID(), pub.Suite(), pub.Bytes())
	Expect(err).NotTo(HaveOccurred())
	return Recipient{Key: k}
}

// Open opens a stored credential with the gateway key, as koinon-gateway does.
func (r Recipient) Open(org, server pgtype.UUID, stored []byte) string {
	GinkgoHelper()
	plain, err := r.TryOpen(org, server, stored)
	Expect(err).NotTo(HaveOccurred())
	return plain
}

// TryOpen is Open that returns the error: a value of another row, org or format does not open.
func (r Recipient) TryOpen(org, server pgtype.UUID, stored []byte) (string, error) {
	var env secretstore.EnvelopeV2
	if err := json.Unmarshal(stored, &env); err != nil {
		return "", err
	}
	plain, err := r.Key.Open(mcpservers.CredentialBinding(org, server), env)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// Seal seals value for the server's row to the key, as koinon-api seals it.
func (r Recipient) Seal(org, server pgtype.UUID, value string) []byte {
	GinkgoHelper()
	env, err := secretstore.SealV2(r.Key.Public(), mcpservers.CredentialBinding(org, server), []byte(value))
	Expect(err).NotTo(HaveOccurred())
	raw, err := json.Marshal(env)
	Expect(err).NotTo(HaveOccurred())
	return raw
}

// KEKSealer seals a value under the KEK (envelope v1), as *secretstore.Keyring does.
type KEKSealer interface {
	Seal(b secretstore.Binding, plaintext []byte) (secretstore.Envelope, error)
}

// StoreV1 writes value as the server's credential in envelope v1, sealed to the KEK ring: the stored form of a
// release before ADR 0097 decision 12 slice 5. No writer makes it any more; specs of the move and of what reads a
// stored value use it. A server with no credential gets the header Authorization.
func StoreV1(ctx context.Context, db store.DBTX, ring KEKSealer, org, server pgtype.UUID, value string) []byte {
	GinkgoHelper()
	env, err := ring.Seal(mcpservers.CredentialBinding(org, server), []byte(value))
	Expect(err).NotTo(HaveOccurred())
	raw, err := json.Marshal(env)
	Expect(err).NotTo(HaveOccurred())
	tag, err := db.Exec(ctx, `UPDATE mcp_servers SET credential = $3, credential_header = coalesce(credential_header, 'Authorization') WHERE org_id = $1 AND id = $2`, org, server, raw)
	Expect(err).NotTo(HaveOccurred())
	Expect(tag.RowsAffected()).To(Equal(int64(1)))
	return raw
}

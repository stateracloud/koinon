// SPDX-License-Identifier: Apache-2.0

package staterev

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/registryconn"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// EnvelopeGrace is how long a sealed envelope stays after the last stored revision that names it is gone
// (ADR 0132 decision 6, slice 1d of #1610). For that time koinon-api still gives the envelope to a copy
// (ListNamedGatewaySealedEnvelopes reads unnamed_at), so a copy that read a revision just before its retention
// can still fetch what it names.
const EnvelopeGrace = 10 * 60 // seconds

// MaxEnvelopeBytes bounds one sealed envelope (the column has the same check).
const MaxEnvelopeBytes = 64 << 10

// ErrEnvelopeMissing is what Publish returns when the State names an envelope that is neither stored nor
// given with it. No revision is stored in that case: a revision never names an envelope that does not exist.
var ErrEnvelopeMissing = errors.New("staterev: the state names a sealed credential that is not stored")

// Envelope is one sealed credential that a revision may name: the bytes of a v2 envelope and the name that
// the State gives it. The value of the credential is never here, only ciphertext.
type Envelope struct {
	Ref gateway.SealedRef
	// Kind is gateway.KindForge, the only kind whose envelope the State stores. A registry login (kind registry)
	// stays in registry_connections, where a gateway copy reads it with its own role (migration 00163): no envelope
	// of it is stored here, and an ID of a registry login (registryconn.ID) is refused.
	Kind string
	// RecipientKeyID is the gateway key that the envelope is sealed to.
	RecipientKeyID string
	// Bytes is the envelope as it is stored and hashed.
	Bytes []byte
}

// Validate checks that the bytes match the hash, the sizes fit, and the bytes are a v2 envelope sealed to
// RecipientKeyID. The stored recipient_key_id is what gateway_recipient_key_in_use counts, so it must be the
// key inside the envelope, or the key-admin Job could retire a key that a stored envelope needs.
func (e Envelope) Validate() error {
	switch {
	case e.Kind != gateway.KindForge:
		return fmt.Errorf("staterev: the State stores no sealed envelope of kind %q", e.Kind)
	case isRegistryID(e.Ref.ID):
		return errors.New("staterev: a sealed envelope of kind forge has the ID of a registry login")
	case len(e.Bytes) == 0 || len(e.Bytes) > MaxEnvelopeBytes:
		return errors.New("staterev: a sealed envelope has 1 to 65536 bytes")
	case forgecredfile.Hash(e.Bytes) != e.Ref.Hash:
		return errors.New("staterev: the hash of a sealed envelope does not match its bytes")
	case e.RecipientKeyID == "":
		return errors.New("staterev: a sealed envelope names no key")
	}
	var env secretstore.EnvelopeV2
	if err := json.Unmarshal(e.Bytes, &env); err != nil || env.Format != secretstore.FormatV2 {
		return errors.New("staterev: a sealed envelope is not a v2 envelope")
	}
	if env.RecipientKeyID != e.RecipientKeyID {
		return errors.New("staterev: a sealed envelope is sealed to another key than the one it names")
	}
	_, err := parseUUID(e.Ref.OrgID)
	return err
}

// isRegistryID reports whether id names a registry login (registryconn.ID).
func isRegistryID(id string) bool {
	_, ok := registryconn.ParseID(id)
	return ok
}

func parseUUID(s string) (pgtype.UUID, error) {
	var u pgtype.UUID
	if err := u.Scan(s); err != nil || !u.Valid || u.String() != s {
		return u, errors.New("staterev: an org ID is not a UUID")
	}
	return u, nil
}

// RefKey is the text that the envelope queries compare: the org ID, the ID and the hash, with a space between.
func RefKey(r gateway.SealedRef) string { return r.OrgID + " " + r.ID + " " + r.Hash }

// ValidRef checks the name of an envelope as a copy may send it: a UUID, an ID of 1 to 128 characters of
// lower case letters, digits and "-", and a hash of "sha256:" and 64 hex digits. The queries rely on it: no
// part holds a space.
func ValidRef(r gateway.SealedRef) error {
	if _, err := parseUUID(r.OrgID); err != nil {
		return err
	}
	if r.ID == "" || len(r.ID) > 128 || strings.Trim(r.ID, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		return errors.New("staterev: a credential ID has 1 to 128 characters of a-z, 0-9 and '-'")
	}
	h, ok := strings.CutPrefix(r.Hash, "sha256:")
	if !ok || len(h) != 64 || strings.Trim(h, "0123456789abcdef") != "" {
		return errors.New("staterev: a credential hash is sha256: and 64 hex digits")
	}
	return nil
}

// storeEnvelopes stores the envelopes that s names (the ones in given) and returns the sorted refs of every
// credential that s names. It runs in the transaction of the revision, BEFORE the revision row gets its time:
// the insert takes a key lock and foreign key locks, which may wait (see Publish).
func storeEnvelopes(ctx context.Context, q *store.Queries, creds []route.Credential, given []Envelope) ([]string, error) {
	if len(creds) == 0 {
		return nil, nil
	}
	refs := make([]string, 0, len(creds))
	byRef := make(map[string]Envelope, len(given))
	for _, e := range given {
		byRef[RefKey(e.Ref)] = e
	}
	for _, c := range creds {
		if err := ValidRef(c.Ref()); err != nil {
			return nil, fmt.Errorf("credential %q: %w", c.Name, err)
		}
		// A registry login has no stored envelope: a gateway copy reads it from registry_connections.
		if !c.IsKind(route.KindForge) {
			continue
		}
		k := RefKey(c.Ref())
		if e, ok := byRef[k]; ok {
			if err := e.Validate(); err != nil {
				return nil, err
			}
			org, _ := parseUUID(e.Ref.OrgID)
			if err := q.InsertGatewaySealedEnvelope(ctx, store.InsertGatewaySealedEnvelopeParams{
				OrgID: org, ID: e.Ref.ID, Hash: e.Ref.Hash, Kind: e.Kind, RecipientKeyID: e.RecipientKeyID, Envelope: e.Bytes,
			}); err != nil {
				return nil, fmt.Errorf("staterev: store a sealed envelope: %w", err)
			}
		}
		refs = append(refs, k)
	}
	slices.Sort(refs)
	return slices.Compact(refs), nil
}

// linkEnvelopes records that revision names each of refs (from storeEnvelopes). It is an index join on the
// primary key and writes only the link rows. ErrEnvelopeMissing when a ref names no stored envelope.
func linkEnvelopes(ctx context.Context, q *store.Queries, rev int64, refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	n, err := q.LinkGatewayStateRevisionEnvelopes(ctx, store.LinkGatewayStateRevisionEnvelopesParams{Revision: rev, Refs: refs})
	if err != nil {
		return fmt.Errorf("staterev: link the sealed envelopes: %w", err)
	}
	if int(n) != len(refs) {
		return ErrEnvelopeMissing
	}
	return nil
}

// pruneEnvelopes is the retention of the envelope tables, in the transaction of the revision retention: an
// envelope that no stored revision names gets the time it was first seen so, and goes EnvelopeGrace later. The
// rows that link a revision go with the revision (ON DELETE CASCADE).
func pruneEnvelopes(ctx context.Context, q *store.Queries) error {
	if _, err := q.ClearNamedGatewaySealedEnvelopes(ctx); err != nil {
		return err
	}
	if _, err := q.MarkUnnamedGatewaySealedEnvelopes(ctx); err != nil {
		return err
	}
	_, err := q.PruneGatewaySealedEnvelopes(ctx, EnvelopeGrace)
	return err
}

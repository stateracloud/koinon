// SPDX-License-Identifier: Apache-2.0

package staterev

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
)

// MaxFaults is the most faults that one half of a copy may list. The server refuses a longer list.
const MaxFaults = 256

// maxFaultField bounds the credential ID and the hash of a fault.
const maxFaultField = 256

// HalfFaults is the complete credential fault list of one half of a copy, as the copy reported it last
// (gateway_state_faults). An empty list says that every credential works.
type HalfFaults struct {
	// Generation is the count of changes that the copy made to its list. A list is stored only when its
	// generation is higher than the stored one.
	Generation int64
	// Revision is the State revision that the copy served when it made the list.
	Revision int64
	Faults   []gateway.CredentialFault
}

// faultRow is the JSON of one fault in the faults column.
type faultRow struct {
	ID     string `json:"credential_id"`
	Hash   string `json:"hash"`
	Reason string `json:"reason"`
}

// ValidateFaults checks a fault list of a Report: its length, the size of each field and the reason.
func ValidateFaults(faults []gateway.CredentialFault) error {
	if len(faults) > MaxFaults {
		return fmt.Errorf("a half lists at most %d faults", MaxFaults)
	}
	for _, f := range faults {
		if err := ValidateFault(f); err != nil {
			return err
		}
	}
	return nil
}

// ValidateFault checks one fault: the size of each field and the reason. The gateway uses it to drop an
// entry that the server would refuse, so one bad entry does not cost the whole list.
func ValidateFault(f gateway.CredentialFault) error {
	switch {
	case f.ID == "" || len(f.ID) > maxFaultField || len(f.Hash) > maxFaultField:
		return errors.New("a fault needs a credential id of 1 to 256 characters and a hash of at most 256")
	case !f.Reason.Valid():
		return errors.New("a fault needs one of the fixed reasons")
	}
	return nil
}

// FaultsFromProto converts the fault list of a wire message. A reason that this build does not know is
// an error, so a newer copy is told at once and nothing unknown is stored.
func FaultsFromProto(in []*gwv1.CredentialFault) ([]gateway.CredentialFault, error) {
	out := make([]gateway.CredentialFault, 0, len(in))
	for _, f := range in {
		r, ok := reasonFromProto(f.GetReason())
		if !ok {
			return nil, fmt.Errorf("unknown fault reason %v", f.GetReason())
		}
		out = append(out, gateway.CredentialFault{ID: f.GetCredentialId(), Hash: f.GetHash(), Reason: r})
	}
	return out, nil
}

// FaultsToProto converts a fault list to its wire form.
func FaultsToProto(in []gateway.CredentialFault) []*gwv1.CredentialFault {
	out := make([]*gwv1.CredentialFault, 0, len(in))
	for _, f := range in {
		out = append(out, &gwv1.CredentialFault{CredentialId: f.ID, Hash: f.Hash, Reason: reasonToProto(f.Reason)})
	}
	return out
}

var reasonPairs = []struct {
	wire gwv1.FaultReason
	r    gateway.FaultReason
}{
	{gwv1.FaultReason_FAULT_REASON_FETCH_UNAVAILABLE, gateway.FaultFetchUnavailable},
	{gwv1.FaultReason_FAULT_REASON_NOT_FOUND, gateway.FaultNotFound},
	{gwv1.FaultReason_FAULT_REASON_UNKNOWN_KEY, gateway.FaultUnknownKey},
	{gwv1.FaultReason_FAULT_REASON_HASH_MISMATCH, gateway.FaultHashMismatch},
	{gwv1.FaultReason_FAULT_REASON_OPEN_FAILED, gateway.FaultOpenFailed},
	{gwv1.FaultReason_FAULT_REASON_FORMAT, gateway.FaultFormat},
}

func reasonFromProto(w gwv1.FaultReason) (gateway.FaultReason, bool) {
	for _, p := range reasonPairs {
		if p.wire == w {
			return p.r, true
		}
	}
	return "", false
}

func reasonToProto(r gateway.FaultReason) gwv1.FaultReason {
	for _, p := range reasonPairs {
		if p.r == r {
			return p.wire
		}
	}
	return gwv1.FaultReason_FAULT_REASON_UNSPECIFIED
}

// StoreFaults stores the fault list of one half of copy when its generation is higher than the stored one,
// and wakes the reconciler when it stored it (so a fault that clears starts the held work at once). It
// stores nothing for generation 0 (the list never changed: no fault was ever reported). It reports whether
// the stored list changed.
func StoreFaults(ctx context.Context, db store.DBTX, copyID string, half gwv1.Half, hf HalfFaults) (bool, error) {
	if hf.Generation <= 0 {
		return false, nil
	}
	h, err := halfName(half)
	if err != nil {
		return false, err
	}
	if err := ValidateFaults(hf.Faults); err != nil {
		return false, fmt.Errorf("staterev: %w", err)
	}
	rows := make([]faultRow, 0, len(hf.Faults))
	for _, f := range hf.Faults {
		rows = append(rows, faultRow{ID: f.ID, Hash: f.Hash, Reason: string(f.Reason)})
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return false, fmt.Errorf("staterev: encode faults: %w", err)
	}
	n, err := store.New(db).UpsertGatewayStateFaults(ctx, store.UpsertGatewayStateFaultsParams{
		CopyID: copyID, Half: h, Generation: hf.Generation, Revision: hf.Revision, Faults: body,
	})
	if err != nil {
		return false, fmt.Errorf("staterev: store faults: %w", err)
	}
	if n > 0 {
		// A failed wake is no failure: the loop's resync reads the faults anyway.
		_, _ = db.Exec(ctx, "SELECT pg_notify($1, '')", ReconcileChannel)
	}
	return n > 0, nil
}

// CopyFaults returns the newest fault list of each of copies for half, by copy id. A copy that never
// reported a list is not in the map: it has no known fault.
func CopyFaults(ctx context.Context, db store.DBTX, half gwv1.Half, copies []string) (map[string]HalfFaults, error) {
	h, err := halfName(half)
	if err != nil {
		return nil, err
	}
	out := map[string]HalfFaults{}
	if len(copies) == 0 {
		return out, nil
	}
	rows, err := store.New(db).ListGatewayStateFaults(ctx, store.ListGatewayStateFaultsParams{Half: h, CopyIds: copies})
	if err != nil {
		return nil, fmt.Errorf("staterev: list faults: %w", err)
	}
	for _, r := range rows {
		var in []faultRow
		if err := json.Unmarshal(r.Faults, &in); err != nil {
			return nil, fmt.Errorf("staterev: decode the faults of a copy: %w", err)
		}
		hf := HalfFaults{Generation: r.Generation, Revision: r.Revision}
		for _, f := range in {
			hf.Faults = append(hf.Faults, gateway.CredentialFault{ID: f.ID, Hash: f.Hash, Reason: gateway.FaultReason(f.Reason)})
		}
		out[r.CopyID] = hf
	}
	return out, nil
}

// CredentialFaults reduces the fault lists of the serving copies of half to the faults of one credential:
// it returns the fault that each copy reports for the credential with this ID and hash, by copy id. A
// credential is "served" only when this map is empty and every serving copy acked the revision (ADR 0132
// decision 6). Transient and permanent faults both appear; the caller reads Reason.Permanent.
func CredentialFaults(ctx context.Context, db store.DBTX, half gwv1.Half, copies []string, id, hash string) (map[string]gateway.FaultReason, error) {
	lists, err := CopyFaults(ctx, db, half, copies)
	if err != nil {
		return nil, err
	}
	out := map[string]gateway.FaultReason{}
	for c, hf := range lists {
		for _, f := range hf.Faults {
			// A fault of another hash is a fault of an older version of the credential: it does not
			// block this one.
			if f.ID == id && f.Hash == hash {
				out[c] = f.Reason
			}
		}
	}
	return out, nil
}

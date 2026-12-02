// SPDX-License-Identifier: Apache-2.0

package gateway

// FaultReason is the fixed reason of a credential fault (ADR 0132 decision 6, #1610): the gateway copy
// lists each credential that it cannot use, with one of these reasons, in the acknowledgement of a half.
// The values are the reasons of gatewaykeys.Metrics, and a reason never carries a byte of an envelope or
// a credential. The set follows the error_detail of Envoy xDS (a check for each resource) and the proxy
// sync status of Istio.
type FaultReason string

const (
	// FaultFetchUnavailable, FaultNotFound and FaultUnknownKey are transient: the copy serves every other
	// credential, the route of this credential stays "not served", and the copy acks again when the fault
	// clears. The reconciler waits.
	FaultFetchUnavailable FaultReason = "fetch_unavailable"
	FaultNotFound         FaultReason = "not_found"
	FaultUnknownKey       FaultReason = "unknown_key"
	// FaultHashMismatch, FaultOpenFailed and FaultFormat are permanent: the same bytes fail again. The
	// reconciler seals the credential again one time; when the fault returns, the run fails with the reason.
	FaultHashMismatch FaultReason = "hash_mismatch"
	FaultOpenFailed   FaultReason = "open_failed"
	FaultFormat       FaultReason = "format"
)

// Valid says whether r is one of the fixed reasons.
func (r FaultReason) Valid() bool {
	switch r {
	case FaultFetchUnavailable, FaultNotFound, FaultUnknownKey, FaultHashMismatch, FaultOpenFailed, FaultFormat:
		return true
	}
	return false
}

// Permanent says whether the fault stays until the credential is sealed again.
func (r FaultReason) Permanent() bool {
	return r == FaultHashMismatch || r == FaultOpenFailed || r == FaultFormat
}

// CredentialFault is one credential that a gateway copy cannot use. ID and Hash are the ones that the State
// names for the credential.
type CredentialFault struct {
	ID     string
	Hash   string
	Reason FaultReason
}

// FaultSource tells the faults of one half of a gateway copy. A gateway implements it when it can find a
// credential that it cannot use (a sealed envelope that does not open, a hash that does not match). The list
// is complete: a credential that is not in it works. A nil or empty list says that every credential works.
// Faults is cheap and never blocks: the client calls it for each Report.
type FaultSource interface {
	Faults() []CredentialFault
}

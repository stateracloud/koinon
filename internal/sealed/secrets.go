// SPDX-License-Identifier: Apache-2.0

package sealed

import (
	"encoding/json"

	"github.com/stateracloud/koinon/internal/tracing/scrub"
)

// MarkLost is the Lost mark of a credential that people can enter again (credential_lost_at).
const MarkLost = "credential_lost_at = now()"

// WholeSecret is a [Column.Secrets] for a column whose opened value is one secret string: the value
// and the token after a known auth scheme (see [scrub.AuthParts]).
func WholeSecret(plain []byte) []string { return scrub.AuthParts(string(plain)) }

// ByteFieldSecrets is a [Column.Secrets] for a column whose opened value is a JSON object of field to
// bytes (a connection's setup-guide fields). A value that is not that object has no secrets.
func ByteFieldSecrets(plain []byte) []string {
	var m map[string][]byte
	if json.Unmarshal(plain, &m) != nil {
		return nil
	}
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, string(v))
	}
	return out
}

// StringFieldSecrets is a [Column.Secrets] for a column whose opened value is a JSON object of field to
// string (a trace destination's credentials). Each value counts with the token after an auth scheme.
func StringFieldSecrets(plain []byte) []string {
	var m map[string]string
	if json.Unmarshal(plain, &m) != nil {
		return nil
	}
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, scrub.AuthParts(v)...)
	}
	return out
}

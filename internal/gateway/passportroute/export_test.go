// SPDX-License-Identifier: Apache-2.0

package passportroute

// RefusalForTest is a refusal of koinon-api with the fixed reason reason.
func RefusalForTest(reason string) error { return &reasoned{ErrRefused, reason} }

// CacheLen is the number of entries of c.
func CacheLen(c *Cache) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// MintRefusalReasons are the fixed reasons of the token service that koinon-api sends as a code.
func MintRefusalReasons() []string {
	out := make([]string, 0, len(refusals))
	for r := range refusals {
		out = append(out, r)
	}
	return out
}

// ClientReasonCount is the number of reasons of client.go in Reasons.
func ClientReasonCount() int { return len(clientReasons) }

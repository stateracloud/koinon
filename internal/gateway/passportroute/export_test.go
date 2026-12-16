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

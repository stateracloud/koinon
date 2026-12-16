// SPDX-License-Identifier: Apache-2.0

package keycache

// Waiters returns how many requests of c wait for the read in flight now.
func Waiters[K any](c *Cache[K]) func() int {
	return func() int {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.waiters
	}
}

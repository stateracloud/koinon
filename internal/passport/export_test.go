// SPDX-License-Identifier: Apache-2.0

package passport

// Waiters returns how many requests of v wait for the read of the keys in flight.
func Waiters(v *Verifier) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.waiters
}

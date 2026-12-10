// SPDX-License-Identifier: Apache-2.0

package passportkeys

import "time"

// SetTimes sets the read timeout and the time for which k holds its key with no successful read (960 s and 10 s in
// koinon-gateway), so that a spec runs in less than a second. Call it before the first Refresh.
func SetTimes(k *Keeper, timeout, staleAfter time.Duration) {
	k.timeout, k.staleAfter = timeout, staleAfter
}

// Stop and Expire run the keeper's stop and the body of its timer.
func Stop(k *Keeper)   { k.stop() }
func Expire(k *Keeper) { k.expire() }

// TimerArmed reports whether the timer of k was set to fire, and stops it.
func TimerArmed(k *Keeper) bool { return k.expiry != nil && k.expiry.Stop() }

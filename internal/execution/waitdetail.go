// SPDX-License-Identifier: Apache-2.0

package execution

import "unicode/utf8"

// MaxWaitDetail bounds the message of a wait detail, in bytes. A kubelet pull error can run to several
// kilobytes.
const MaxWaitDetail = 512

// TruncateWaitDetail cuts s to MaxWaitDetail bytes.
func TruncateWaitDetail(s string) string { return truncate(s, MaxWaitDetail) }

// truncate cuts s to at most n bytes on a rune boundary, marking the cut.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const mark = "..."
	cut := n - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}

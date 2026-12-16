// SPDX-License-Identifier: Apache-2.0

package main

import "strings"

// debCompare orders two Debian version strings as `dpkg --compare-versions` does: epoch, then upstream
// version, then Debian revision; `~` sorts before everything, even the end of the string. It returns a
// negative number, zero or a positive number. It does not validate (dpkg warns on a bad string; the
// bash form read that as "not greater").
func debCompare(a, b string) int {
	ea, ra, rva := splitVersion(a)
	eb, rb, rvb := splitVersion(b)
	if ea != eb {
		if ea < eb {
			return -1
		}
		return 1
	}
	if c := verrevcmp(ra, rb); c != 0 {
		return c
	}
	return verrevcmp(rva, rvb)
}

// debGt is `dpkg --compare-versions a gt b`.
func debGt(a, b string) bool { return debCompare(a, b) > 0 }

// splitVersion cuts "epoch:upstream-revision". The epoch is the digits before the first colon; the
// revision is what follows the last hyphen.
func splitVersion(v string) (epoch int, upstream, revision string) {
	if i := strings.IndexByte(v, ':'); i >= 0 {
		for _, c := range v[:i] {
			if c < '0' || c > '9' {
				epoch = 0
				break
			}
			epoch = epoch*10 + int(c-'0')
		}
		v = v[i+1:]
	}
	if i := strings.LastIndexByte(v, '-'); i >= 0 {
		return epoch, v[:i], v[i+1:]
	}
	return epoch, v, ""
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// order is dpkg's weight of one non-digit character; 0 stands for a digit or the end of the string.
func order(s string, i int) int {
	if i >= len(s) {
		return 0
	}
	c := s[i]
	switch {
	case isDigit(c):
		return 0
	case isAlpha(c):
		return int(c)
	case c == '~':
		return -1
	}
	return int(c) + 256
}

func verrevcmp(a, b string) int {
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		for (i < len(a) && !isDigit(a[i])) || (j < len(b) && !isDigit(b[j])) {
			if ac, bc := order(a, i), order(b, j); ac != bc {
				return ac - bc
			}
			i++
			j++
		}
		for i < len(a) && a[i] == '0' {
			i++
		}
		for j < len(b) && b[j] == '0' {
			j++
		}
		first := 0
		for i < len(a) && isDigit(a[i]) && j < len(b) && isDigit(b[j]) {
			if first == 0 {
				first = int(a[i]) - int(b[j])
			}
			i++
			j++
		}
		if i < len(a) && isDigit(a[i]) {
			return 1
		}
		if j < len(b) && isDigit(b[j]) {
			return -1
		}
		if first != 0 {
			return first
		}
	}
	return 0
}

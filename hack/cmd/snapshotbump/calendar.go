// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// minAgeDays is the cooldown of ADR 0079: a snapshot must be at least this old.
const minAgeDays = 3

// daysFromCivil is the days since 1970-01-01 of a proleptic Gregorian date (Howard Hinnant's algorithm, as
// in the bash form: no time package, so an impossible date can be told by its round trip).
func daysFromCivil(y, m, d int64) int64 {
	if m <= 2 {
		y--
	}
	era := y / 400
	if y < 0 {
		era = (y - 399) / 400
	}
	yoe := y - era*400
	mm := m + 9
	if m > 2 {
		mm = m - 3
	}
	doy := (153*mm+2)/5 + d - 1
	doe := yoe*365 + yoe/4 - yoe/100 + doy
	return era*146097 + doe - 719468
}

// civilFromDays is the inverse of daysFromCivil.
func civilFromDays(n int64) (y, m, d int64) {
	z := n + 719468
	era := z / 146097
	if z < 0 {
		era = (z - 146096) / 146097
	}
	doe := z - era*146097
	yoe := (doe - doe/1460 + doe/36524 - doe/146096) / 365
	y = yoe + era*400
	doy := doe - (365*yoe + yoe/4 - yoe/100)
	mp := (5*doy + 2) / 153
	d = doy - (153*mp+2)/5 + 1
	m = mp - 9
	if mp < 10 {
		m = mp + 3
	}
	if m <= 2 {
		y++
	}
	return y, m, d
}

var (
	snapshotIDRe = regexp.MustCompile(`^([0-9]{4})([0-9]{2})([0-9]{2})T([0-9]{2})([0-9]{2})([0-9]{2})Z$`)
	todayRe      = regexp.MustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2})$`)
)

func atoi(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64) // a digit string of at most 4 digits
	return n
}

// snapshotEpoch is the seconds since the epoch of a snapshot ID (YYYYMMDDTHHMMSSZ); false when id is not one.
func snapshotEpoch(id string) (int64, bool) {
	m := snapshotIDRe.FindStringSubmatch(id)
	if m == nil {
		return 0, false
	}
	return daysFromCivil(atoi(m[1]), atoi(m[2]), atoi(m[3]))*86400 + atoi(m[4])*3600 + atoi(m[5])*60 + atoi(m[6]), true
}

// nowEpoch is the override (YYYY-MM-DD) at 00:00 UTC, else the clock. The error text is the one of the bash form.
func nowEpoch(today string, clock func() time.Time) (int64, error) {
	if today == "" {
		return clock().Unix(), nil
	}
	m := todayRe.FindStringSubmatch(today)
	if m == nil {
		return 0, fmt.Errorf("bad --today '%s' (want YYYY-MM-DD)", today)
	}
	days := daysFromCivil(atoi(m[1]), atoi(m[2]), atoi(m[3]))
	y, mo, d := civilFromDays(days)
	// A day that does not exist (2026-13-40, 2026-02-30) does not survive the round trip.
	if y != atoi(m[1]) || mo != atoi(m[2]) || d != atoi(m[3]) {
		return 0, fmt.Errorf("bad --today '%s' (no such day)", today)
	}
	return days * 86400, nil
}

// pickSnapshot is midnight UTC of (now - 3 days) as a snapshot ID.
func pickSnapshot(now int64) string {
	y, m, d := civilFromDays((now - minAgeDays*86400) / 86400)
	return fmt.Sprintf("%04d%02d%02dT000000Z", y, m, d)
}

// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"strings"
	"time"
)

// This is a port of claude-supervisor's `scripts/standdown-order.py` — the stand-down
// marker's ordering rule. Presence alone was not enough: a row the operator re-flagged
// after stopping it stayed shut, so the rule is ORDERING plus provenance. Asserted
// against fixtures captured from the Python at 77a383fe
// (testdata/leafport/standdown_order.json).

// standdownTruthy is the truthy set both Python readers have always used.
var standdownTruthy = map[string]bool{"true": true, "yes": true, "on": true}

// ParseInstant returns the instant a frontmatter timestamp names.
//
// ok is false for an empty or unreadable value — never "now", which would let a
// malformed page reopen itself. A zone-less value is read as local time, the way the
// vault's own writers mean it.
func ParseInstant(value string) (time.Time, bool) {
	text := strings.TrimSpace(strings.Trim(strings.TrimSpace(value), `"'`))
	if text == "" {
		return time.Time{}, false
	}
	if strings.HasSuffix(text, "Z") {
		text = text[:len(text)-1] + "+00:00"
	}
	if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil {
		return parsed, true
	}
	if parsed, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", text, time.Local); err == nil {
		return parsed, true
	}
	return time.Time{}, false
}

func instantOf(block *string, key string) (time.Time, bool) {
	value := Scalar(block, key)
	if value == nil {
		return time.Time{}, false
	}
	return ParseInstant(*value)
}

// IsStopped reports whether the stand-down marker still stands for this row.
//
// True (skip the row) when `stopped` is truthy AND any of: the stop has no readable
// instant, the flag does not ADMIT the row, the flag has no readable instant, or the
// stop is strictly newer than the flag. A tie opens the row. The re-flag must be
// operator-set: `flag_set_at` is written for an agent-set flag too, and an agent-set
// flag opens nothing.
func IsStopped(block *string) bool {
	if block == nil {
		return false
	}
	stopped := Scalar(block, "stopped")
	if stopped == nil || !standdownTruthy[strings.ToLower(*stopped)] {
		return false
	}
	stoppedAt, stoppedOK := instantOf(block, "stop_date")
	if !stoppedOK {
		return true
	}
	if !FlagAdmits(*block, "task") {
		return true
	}
	flaggedAt, flaggedOK := instantOf(block, "flag_set_at")
	if !flaggedOK {
		return true
	}
	return stoppedAt.After(flaggedAt)
}

// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bborbe/errors"
)

// This is a port of claude-supervisor's `scripts/defer-date.py`, and it keeps that
// module's observable behaviour — including its error text, which reaches an operator
// through `commands/stop.md`. The fixtures in testdata/leafport/defer_date.json were
// captured from the Python at 77a383fe; this file is asserted against them.

var (
	deferDateOnlyPattern = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})$`)
	deferMidnightPattern = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})[T ]00:00(?::00(?:\.0+)?)?Z$`)
)

// DeferStatus is the state `DeferState` reports for a page's `defer_date`.
type DeferStatus string

const (
	// DeferNone means no defer date is set.
	DeferNone DeferStatus = "none"
	// DeferDeferred means the parsed instant is strictly after now.
	DeferDeferred DeferStatus = "deferred"
	// DeferDue means the parsed instant is now or in the past.
	DeferDue DeferStatus = "due"
	// DeferInvalid means the value could not be parsed.
	DeferInvalid DeferStatus = "invalid"
)

// deferDisplayLayout is Python's `isoformat()` with an explicit offset: a UTC instant
// renders as `+00:00`, never as Go's `Z`.
const deferDisplayLayout = "2006-01-02T15:04:05.999999999-07:00"

func cleanDeferValue(value string) string {
	return strings.TrimSpace(strings.Trim(strings.TrimSpace(value), `'"`))
}

// ParseDeferDate returns the instant a `defer_date` names.
//
// ok is false with a nil error when no defer date is set, and false with an error when
// the value is unreadable — the two are different answers and the caller must not
// collapse them. A date-only value, and a `00:00Z` midnight, resolve to LOCAL midnight,
// which is what the vault's writers mean by them.
func ParseDeferDate(ctx context.Context, value string) (time.Time, bool, error) {
	text := cleanDeferValue(value)
	if text == "" {
		return time.Time{}, false, nil
	}
	if match := deferDateOnlyPattern.FindStringSubmatch(text); match != nil {
		return deferLocalMidnight(ctx, match, text)
	}
	if match := deferMidnightPattern.FindStringSubmatch(text); match != nil {
		return deferLocalMidnight(ctx, match, text)
	}
	iso := text
	if strings.HasSuffix(iso, "Z") || strings.HasSuffix(iso, "z") {
		iso = iso[:len(iso)-1] + "+00:00"
	}
	zoned := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999-0700",
	}
	for _, layout := range zoned {
		if parsed, err := time.Parse(layout, iso); err == nil {
			return parsed, true, nil
		}
	}
	// A zone-less value is a local wall-clock time, never UTC.
	local := []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
	for _, layout := range local {
		if parsed, err := time.ParseInLocation(layout, iso, time.Local); err == nil {
			return parsed, true, nil
		}
	}
	return time.Time{}, false, errors.Errorf(ctx,
		"defer_date '%s' is not an ISO date or datetime", text)
}

// deferLocalMidnight mirrors `_local_midnight`, including Python's two validation
// messages verbatim — they are operator-facing text, not internal detail.
func deferLocalMidnight(ctx context.Context, match []string, text string) (time.Time, bool, error) {
	year, _ := strconv.Atoi(match[1])
	month, _ := strconv.Atoi(match[2])
	day, _ := strconv.Atoi(match[3])
	if month < 1 || month > 12 {
		return time.Time{}, false, errors.Errorf(ctx,
			"defer_date '%s' is not a valid date: month must be in 1..12, not %d", text, month)
	}
	if last := daysInMonth(year, month); day < 1 || day > last {
		return time.Time{}, false, errors.Errorf(ctx,
			"defer_date '%s' is not a valid date: day %d must be in range 1..%d for month %d in year %d",
			text, day, last, month, year)
	}
	return time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.Local), true, nil
}

func daysInMonth(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// AsNow normalises a caller's `now` to a local-aware instant.
//
// It accepts the shapes the Python accepted: a time.Time (a zone-less one is read as
// local), a string, and a `[]int{year, month, day}`. The Python also took a `date`,
// which in Go is simply a time.Time already carrying its own midnight.
func AsNow(ctx context.Context, now interface{}) (time.Time, error) {
	switch value := now.(type) {
	case nil:
		return time.Now(), nil
	case time.Time:
		if value.Location() == nil {
			return value.In(time.Local), nil
		}
		return value, nil
	case []int:
		if len(value) >= 3 {
			return time.Date(value[0], time.Month(value[1]), value[2], 0, 0, 0, 0, time.Local), nil
		}
		return time.Time{}, errors.Errorf(ctx, "now has %d components, want at least 3", len(value))
	case string:
		parsed, ok, err := ParseDeferDate(ctx, value)
		if err != nil {
			return time.Time{}, err
		}
		if !ok {
			return time.Time{}, errors.Errorf(ctx, "empty now: '%s'", value)
		}
		return parsed, nil
	default:
		return time.Time{}, errors.Errorf(ctx, "unsupported now type %T", now)
	}
}

// DeferState reports whether a page is deferred, due, unset or unreadable.
//
// The parsed instant is returned for `deferred` and `due`, and the parse error for
// `invalid` — never a zero instant standing in for a failure.
func DeferState(ctx context.Context, value string, now time.Time) (DeferStatus, time.Time, error) {
	parsed, ok, err := ParseDeferDate(ctx, value)
	if err != nil {
		return DeferInvalid, time.Time{}, err
	}
	if !ok {
		return DeferNone, time.Time{}, nil
	}
	if parsed.After(now) {
		return DeferDeferred, parsed, nil
	}
	return DeferDue, parsed, nil
}

// Display is what a reader is shown: `YYYY-MM-DD` for a day-granular defer, else the
// ISO 8601 instant. An unreadable value displays as empty rather than echoing itself.
func Display(ctx context.Context, value string) string {
	parsed, ok, err := ParseDeferDate(ctx, value)
	if err != nil || !ok {
		return ""
	}
	text := cleanDeferValue(value)
	if deferDateOnlyPattern.MatchString(text) || deferMidnightPattern.MatchString(text) {
		return parsed.Format("2006-01-02")
	}
	return parsed.Format(deferDisplayLayout)
}

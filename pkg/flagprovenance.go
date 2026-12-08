// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"regexp"
	"strings"
)

// This completes claude-supervisor's `scripts/flag_provenance.py` in Go. The predicate
// itself — `FlagSet` and `FlagAdmits`, with their per-kind truthiness sets — already
// lives in `flagged_refused.go` and is reused here rather than restated; what was
// missing is the generic scalar accessor and the refusal/approval helpers. Asserted
// against fixtures captured from the Python at 77a383fe
// (testdata/leafport/flag_provenance.json).

// Scalar returns one frontmatter scalar with quotes and an inline comment stripped, or
// nil when the key is absent. Absent is not empty: callers distinguish the two.
func Scalar(block *string, key string) *string {
	if block == nil {
		return nil
	}
	pattern := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(key) + `:[ \t]*(.*)$`)
	match := pattern.FindStringSubmatch(*block)
	if match == nil {
		return nil
	}
	value := strings.TrimSpace(inlineNote.ReplaceAllString(match[1], ""))
	value = strings.Trim(value, `"'`)
	return &value
}

// FlagRefusal names why the flag does not admit the page, or nil when it does. This is
// the module's own three-way answer, distinct from `Refusals`, which reports only the
// provenance token: an agent-set flag must never be reported as merely unflagged.
func FlagRefusal(block *string, kind string) *string {
	if block == nil {
		reason := "unreadable page"
		return &reason
	}
	if !FlagSet(*block, kind) {
		reason := "not flagged"
		return &reason
	}
	if setBy := Scalar(block, "flag_set_by"); setBy != nil {
		for _, actor := range OpeningActors {
			if *setBy == actor {
				return nil
			}
		}
	}
	reason := "agent-set-flag"
	return &reason
}

// IsApproved reports whether the row is approved — by `vault-cli task approve`
// (`approved_at`), or by the operator's own flag. An agent-set flag approves nothing.
func IsApproved(block *string, kind string) bool {
	if block == nil {
		return false
	}
	if approved := Scalar(block, "approved_at"); approved != nil && *approved != "" {
		return true
	}
	return FlagAdmits(*block, kind)
}

// ApprovalInstant is the raw timestamp the approval took effect at, or nil when the
// row is not approved. A `legacy` flag predates `flag_set_at` and returns "" — the
// caller picks its fallback rather than this function inventing a clock.
func ApprovalInstant(block *string, kind string) *string {
	if block == nil {
		return nil
	}
	if approved := Scalar(block, "approved_at"); approved != nil && *approved != "" {
		return approved
	}
	if !FlagAdmits(*block, kind) {
		return nil
	}
	if at := Scalar(block, "flag_set_at"); at != nil {
		return at
	}
	empty := ""
	return &empty
}

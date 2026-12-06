// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// ParkCause is what the record says happened to one park, read at timeout time.
//
// It exists so the timeout denial can say WHY the park went unanswered instead of
// returning one sentence for two different failures. `WakeResult` is the wake
// ledger's `result` token (`delivered`, `send-failed`, `no-manager`, …) and
// `WakeManager` the session it was addressed to; `RefusalTier` / `RefusalForm`
// name the classifier's verdict when a manager was actually refused. Either half
// may be empty: a park can end with no wake line, with no refusal, or with both.
type ParkCause struct {
	WakeResult  string
	WakeManager string
	RefusalTier string
	RefusalForm string
}

// Empty reports whether the record says nothing about this park.
func (c ParkCause) Empty() bool {
	return c.WakeResult == "" && c.RefusalTier == ""
}

// causeClause is the trailing sentence naming what the record says happened.
//
// An empty cause returns "" rather than a "cause unknown" line: a park with no
// record is the ordinary case (the ledger is a measurement, not a requirement),
// and inventing a cause for it would be worse than saying nothing.
func causeClause(cause ParkCause) string {
	switch {
	case cause.RefusalTier != "":
		form := cause.RefusalForm
		if form == "" {
			form = "no form"
		}
		return fmt.Sprintf(
			" Your manager was refused: operator-tier gate (tier %s, form %s), so only the operator "+
				"can release it — it stays on their board.",
			cause.RefusalTier, form,
		)
	case cause.WakeResult != "":
		manager := cause.WakeManager
		if manager == "" {
			manager = "no session"
		}
		return fmt.Sprintf(
			" The wake to your manager was recorded `%s` (addressed to %s) — that is why it went "+
				"unanswered, not that the manager declined it.",
			cause.WakeResult, manager,
		)
	default:
		return ""
	}
}

// ParkCauseReader reads the recorded cause of a park.
type ParkCauseReader interface {
	Cause(gateID string) ParkCause
}

// FileParkCauseReader reads the wake ledger and the tier-refusal ledger. A missing
// file, an unreadable line or a park with no record all yield an empty ParkCause —
// the timeout still denies, it just cannot say why.
type FileParkCauseReader struct {
	WakePath    string
	RefusalPath string
}

// Cause returns the last recorded wake outcome and the last recorded refusal for
// `gateID`.
func (r *FileParkCauseReader) Cause(gateID string) ParkCause {
	if r == nil || gateID == "" {
		return ParkCause{}
	}
	var cause ParkCause
	var wake WakeRecord
	if lastJSONLineFor(r.WakePath, "gate_id", gateID, &wake) {
		cause.WakeResult = wake.Result
		cause.WakeManager = wake.ManagerID
	}
	var refusal RefusalRecord
	if lastJSONLineFor(r.RefusalPath, "gate_id", gateID, &refusal) {
		cause.RefusalTier = refusal.Tier
		cause.RefusalForm = refusal.Form
	}
	return cause
}

// lastJSONLineFor scans `path` for JSON lines whose `key` equals `value` and
// decodes the LAST match into `out`. Scanning to the end rather than stopping at
// the first match is deliberate: a gate can be woken more than once (a retry, a
// coalesced wake), and the last line is the one that decided the outcome.
func lastJSONLineFor(path, key, value string, out any) bool {
	if path == "" {
		return false
	}
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return false
	}
	defer file.Close()
	found := false
	var last []byte
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		var probe map[string]any
		if err := json.Unmarshal(line, &probe); err != nil {
			continue
		}
		if got, ok := probe[key].(string); ok && got == value {
			last = append(last[:0], line...)
			found = true
		}
	}
	if !found {
		return false
	}
	return json.Unmarshal(last, out) == nil
}

// TierRefusalRecordPathFor is the refusal ledger beside a wrapper state dir.
func TierRefusalRecordPathFor(stateDir string) string {
	return TierRefusalRecordPath(stateDir)
}

// ParkCausePathFor is the wake ledger beside a wrapper state dir.
func ParkCausePathFor(stateDir string) string {
	return ParkWakeRecordPath(stateDir)
}

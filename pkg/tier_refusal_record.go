// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"time"
)

// RefusalRecord is one operator-tier refusal the guard produced, keyed to the park
// it refused.
//
// The refusal text is returned to the caller and then lost: `Refusal` computes it,
// hands it back, and nothing anywhere writes it down. That makes the two ways a park
// can end — reached no answerer, or refused as operator-tier — indistinguishable in
// the record, which is what the timeout denial needs in order to name its cause.
// `gate_id` is the join to the park, `tier` and `form` are the classifier's verdict,
// and `session_id` names the worker whose park was refused.
type RefusalRecord struct {
	TS        time.Time `json:"ts"`
	GateID    string    `json:"gate_id"`
	SessionID string    `json:"session_id"`
	Tool      string    `json:"tool"`
	Tier      string    `json:"tier"`
	Form      string    `json:"form"`
	Reason    string    `json:"reason"`
}

// RefusalRecorder records one operator-tier refusal.
type RefusalRecorder interface {
	RecordRefusal(ctx context.Context, record RefusalRecord) error
}

// FileRefusalRecorder appends JSON lines to Path, creating the directory on first
// write. It is the default recorder; a test passes its own.
type FileRefusalRecorder struct {
	Path string
}

// RecordRefusal appends one line. The file is opened per write rather than held
// open, because a daemon that keeps a descriptor across a log rotation writes to
// the rotated file for ever.
func (r *FileRefusalRecorder) RecordRefusal(ctx context.Context, record RefusalRecord) error {
	if r == nil || r.Path == "" {
		return nil
	}
	// ⚠️ A relative path writes wherever the daemon's cwd happens to be — under
	// launchd that is `/`, where the mkdir fails and every record is lost.
	if !filepath.IsAbs(r.Path) {
		log.Printf("tier refusal record refused: path %q is not absolute", r.Path)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(r.Path), 0o750); err != nil {
		log.Printf("tier refusal record: create directory for %s failed: %v", r.Path, err)
		return nil
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		log.Printf("tier refusal record: encode failed: %v", err)
		return nil
	}
	file, err := os.OpenFile(r.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		log.Printf("tier refusal record: open %s failed: %v", r.Path, err)
		return nil
	}
	defer file.Close()
	if _, err := file.Write(append(encoded, '\n')); err != nil {
		log.Printf("tier refusal record: write %s failed: %v", r.Path, err)
	}
	return nil
}

// TierRefusalRecordPath is where the daemon writes refusal records.
func TierRefusalRecordPath(stateDir string) string {
	base := stateDir
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, ".claude", "state", "claude-wrapper")
	}
	return filepath.Join(base, "tier-refusals", "refusals.jsonl")
}

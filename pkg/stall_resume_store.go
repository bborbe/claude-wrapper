// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// stallResumeFileName is the file the spent stall-resume allowances are
// persisted to.
//
// It sits beside the stall clock and for the same reason: the daemon restarts on
// every deploy, and an allowance that reset on each restart was not an allowance
// at all. Measured 2026-12-08: the map was in process only, so every restart
// re-granted the one stall-free pass to every session that had already spent it,
// and a row could be excused indefinitely by restarting the daemon.
const stallResumeFileName = "stall-resumed.json"

// stallResumeStore records, per session id, that the one stall-free resume for a
// session that ended without an exit record has been spent.
//
// It is a store rather than a map because the answer must not depend on daemon
// uptime. The file is loaded once per process and written on every change, the
// same way the stall clock is, so a restart resumes the allowances rather than
// re-granting them.
type stallResumeStore struct {
	dir string

	mu     sync.Mutex
	mem    map[string]bool
	loaded bool
}

// newStallResumeStore builds a store over dir. An empty dir keeps the
// allowances in memory only, which is what a fixture without a state directory
// gets.
func newStallResumeStore(dir string) *stallResumeStore {
	return &stallResumeStore{dir: dir}
}

// Spent reports whether sessionID has already used its one stall-free resume.
func (s *stallResumeStore) Spent(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	return s.mem[sessionID]
}

// Spend records that sessionID has used its one stall-free resume.
func (s *stallResumeStore) Spend(sessionID string) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	if s.mem[sessionID] {
		return
	}
	s.mem[sessionID] = true
	s.persistLocked()
}

func (s *stallResumeStore) loadLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	s.mem = map[string]bool{}
	if s.dir == "" {
		return
	}
	body, err := os.ReadFile(s.path()) // #nosec G304 -- daemon state dir, not request input
	if err != nil {
		return
	}
	// Decode into a local and adopt it only when it is a real map, for the same
	// reason the stall clock does: the JSON literal `null` unmarshals with no
	// error and a nil map, and assigning it would panic on the next write.
	var loaded map[string]bool
	if err := json.Unmarshal(body, &loaded); err != nil || loaded == nil {
		return
	}
	s.mem = loaded
}

func (s *stallResumeStore) persistLocked() {
	if s.dir == "" {
		return
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return
	}
	body, err := json.Marshal(s.mem)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(s.dir, "*.json.tmp")
	if err != nil {
		return
	}
	name := tmp.Name()
	// A successful rename removes the temp name, so this only cleans up a failed
	// write.
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	_ = os.Rename(name, s.path())
}

func (s *stallResumeStore) path() string {
	return filepath.Join(s.dir, stallResumeFileName)
}

// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package fleetsnapshot owns the fleet round's previous-sweep store.
//
// The store is keyed by SESSION ID, not by task: it answers "what did the last
// round see for this session", which is what makes `stall_count` a count across
// rounds rather than a fact about one. It is deliberately not `sweepgate`'s
// `Snapshot`, which is a subject → tracked-tasks resolver — two different
// questions that would be a false friend under one name.
//
// ⚠️ The load guard is the reason this package exists as a type rather than a
// pair of functions: `stall_count` is computed from the PREVIOUS snapshot, so a
// round that persists after a FAILED load resets every counter and makes every
// session read first-seen. The loss is silent — the file it writes is
// well-formed — so the refusal is enforced here rather than left to a caller.
//
// ⚠️ **The guard is about a failed load, never about an absent file.** A fresh
// install's first round has no previous snapshot and MUST still be able to
// create one; refusing there is a deadlock, not a safety property. That is why
// `Persist` takes the load's `error` rather than a boolean: a boolean named
// "loaded" reads the same at both call sites while meaning two different things
// (a file existed / the read succeeded), and the first wiring that used it that
// way made every fresh install persist nothing forever.
package fleetsnapshot

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"os"
	"path/filepath"

	"github.com/bborbe/errors"
)

// ErrCorrupt marks a snapshot that exists and was read, but does not parse.
//
// It is separate from a read failure on purpose. A file that cannot be READ
// (permission, I/O) may hold a perfectly good baseline, so the round must leave
// it alone. A file that cannot be PARSED holds no baseline at all: refusing to
// replace it protects nothing and blocks every later round, which is how one bad
// write on 2026-12-08 stopped the store for hours. Callers test for it with
// `errors.Is` and quarantine the file — see Quarantine.
var ErrCorrupt = stderrors.New("fleet snapshot is corrupt")

// corruptError carries the parser's own error under the ErrCorrupt marker and
// renders both on ONE line: the callers log it, and the wrapper's log is read by
// line.
type corruptError struct {
	cause error
}

func (e corruptError) Error() string {
	return ErrCorrupt.Error() + ": " + e.cause.Error()
}

func (e corruptError) Is(target error) bool { return target == ErrCorrupt }

func (e corruptError) Unwrap() error { return e.cause }

// Entry is one session's row in the fleet snapshot.
type Entry struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	TaskFile   string `json:"task_file"`
	TaskMtime  string `json:"task_mtime"`
	StallCount int    `json:"stall_count"`
}

// Snapshot is the whole store: every session the previous round saw, plus when.
type Snapshot struct {
	SweptAt  string           `json:"swept_at"`
	Sessions map[string]Entry `json:"sessions"`
}

// Load reads the previous snapshot at path.
//
// ⚠️ **A missing file is not an error, and the empty snapshot it returns is a
// legitimate value to diff against.** The first round of a fresh install has no
// previous snapshot; every session correctly reads first-seen and every counter
// starts at zero. Only a file that EXISTS and cannot be read or parsed returns
// an error — that is the case where the round cannot know what it is overwriting.
func Load(ctx context.Context, path string) (Snapshot, error) {
	empty := Snapshot{Sessions: map[string]Entry{}}
	raw, err := os.ReadFile(path) //nolint:gosec // path is the caller's own state file
	if err != nil {
		if os.IsNotExist(err) {
			return empty, nil
		}
		return empty, errors.Wrapf(ctx, err, "read fleet snapshot %q failed", path)
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return empty, errors.Wrapf(
			ctx, corruptError{cause: err}, "parse fleet snapshot %q failed", path,
		)
	}
	if snap.Sessions == nil {
		snap.Sessions = map[string]Entry{}
	}
	return snap, nil
}

// Persist writes snap atomically, refusing when the caller's Load FAILED.
//
// `loadErr` is the error Load returned — pass it through unchanged. It is nil
// for a successful load AND for an absent file, so a fresh install persists
// normally; it is non-nil only when a previous snapshot existed and could not be
// read, which is exactly the case where writing would destroy a baseline the
// round never saw.
//
// The refusal leaves the existing file byte-identical — the same discipline as
// refusing an empty write, reached through the ORDER of the round rather than
// its payload. The write is tmp + rename so a crash mid-write cannot truncate
// the previous snapshot; a truncated file would read as an empty fleet and reset
// every counter.
//
// ⚠️ **The temp file is unique per call, never a fixed name.** Every sweep-gate
// subject ticks in its own process and each one persists this fleet-wide store,
// seconds apart. With one shared `<path>.tmp`, two writers each write from
// offset 0 and the tail of the longer document survives past the end of the
// shorter one: a complete document followed by a stray `}`. That file was
// renamed into place on 2026-12-08 08:47 and every later round refused to
// replace it. The temp file is also parsed back before the rename, so what
// lands is a document this call wrote whole.
func Persist(ctx context.Context, path string, snap Snapshot, loadErr error) error {
	if loadErr != nil {
		return errors.Wrapf(ctx, loadErr,
			"refusing to persist the fleet snapshot: the previous one could not be loaded")
	}
	if len(snap.Sessions) == 0 {
		// A failed read and an empty fleet must not look alike. This is separate
		// from the load guard: a round CAN load correctly and still hold no
		// sessions.
		return errors.Errorf(ctx,
			"refusing to persist an empty fleet snapshot: a failed read and an empty fleet must not look alike")
	}
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return errors.Wrapf(ctx, err, "marshal fleet snapshot failed")
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return errors.Wrapf(ctx, err, "create fleet snapshot dir %q failed", dir)
		}
	}
	tmp, err := writeTemp(ctx, path, raw)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return errors.Wrapf(ctx, err, "replace fleet snapshot %q failed", path)
	}
	return nil
}

// writeTemp writes raw to a uniquely named temp file beside path and returns its
// name once the bytes on disk parse back. The temp file is removed on any
// failure, so a refused write leaves nothing behind. A process killed between
// the create and the rename does leave its temp file; nothing reads it and
// nothing sweeps it.
func writeTemp(ctx context.Context, path string, raw []byte) (string, error) {
	file, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return "", errors.Wrapf(ctx, err, "create fleet snapshot temp for %q failed", path)
	}
	tmp := file.Name()
	_, writeErr := file.Write(raw)
	closeErr := file.Close()
	if err := stderrors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(tmp)
		return "", errors.Wrapf(ctx, err, "write fleet snapshot temp %q failed", tmp)
	}
	written, err := os.ReadFile(tmp) //nolint:gosec // tmp is the file this call just created
	if err != nil {
		_ = os.Remove(tmp)
		return "", errors.Wrapf(ctx, err, "read back fleet snapshot temp %q failed", tmp)
	}
	if !json.Valid(written) {
		_ = os.Remove(tmp)
		return "", errors.Errorf(ctx,
			"refusing to replace the fleet snapshot: temp %q does not parse back", tmp)
	}
	return tmp, nil
}

// Quarantine moves a corrupt snapshot aside as `<path>.corrupt-<stamp>` and
// returns the new name. The bytes are kept, not deleted: they are the only
// evidence of what wrote them.
//
// An absent file returns "" with no error. Subjects tick in separate processes,
// so several can find the same corrupt file in the same second; the rename is
// atomic, exactly one of them moves it, and the others must read "already
// quarantined" rather than a failure — that is also what makes the report one
// per corruption instead of one per subject.
func Quarantine(ctx context.Context, path string, stamp string) (string, error) {
	quarantined := path + ".corrupt-" + stamp
	if err := os.Rename(path, quarantined); err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", errors.Wrapf(ctx, err, "quarantine fleet snapshot %q failed", path)
	}
	return quarantined, nil
}

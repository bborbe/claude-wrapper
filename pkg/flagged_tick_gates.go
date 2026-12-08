// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	"github.com/bborbe/claude-wrapper/pkg/sweepgate"
)

// parkedHold runs the park gate: Evaluate (no write, no record) for a read-only
// caller, Hold for the tick. A nil gate holds nothing.
func (t *FlaggedTick) parkedHold(
	ctx context.Context,
	row FlaggedRow,
	readOnly bool,
) (string, bool) {
	if t.Parked == nil {
		return "", false
	}
	if readOnly {
		return t.Parked.Evaluate(ctx, row)
	}
	return t.Parked.Hold(ctx, row)
}

// progressStalledHold reports whether row is waiting on something no field
// declares: open boxes, execution phase, and a `# Progress` section unchanged for
// progressStallThreshold.
//
// A row that fails any clause is not stalled. In particular a row with no open
// box is finished, and a first sighting starts the clock rather than skipping —
// see progressStallTracker.Stalled.
func (t *FlaggedTick) progressStalledHold(
	ctx context.Context,
	row FlaggedRow,
	now time.Time,
	readOnly bool,
	dead map[string]struct{},
) (string, bool) {
	if row.Kind != "task" {
		return "", false
	}
	if row.Phase != "execution" {
		return "", false
	}
	if sweepgate.OpenBoxCount(row.Met) < 1 {
		return "", false
	}
	// A session that ended WITHOUT an exit record — a reboot, a crash, a killed
	// child — is not evidence that the row is doing nothing: it is evidence that
	// the thing that was doing the work was destroyed. Such a row is given one
	// stall-free resume first, so the clock it inherited across the restart cannot
	// hold it before it has had the chance to run again.
	//
	// A read-only caller (the GET endpoint) must not spend that allowance: it
	// reports the verdict the tick would reach and leaves the allowance intact.
	if t.stallResumeDue(ctx, row.SessionID, dead) {
		if readOnly {
			return "", false
		}
		t.rememberStallResume(ctx, row.SessionID)
		t.logf("flagged-tick: %s row=%s — session ended without an exit record, allowing one resume",
			reasonStallResume, row.Name)
		return "", false
	}
	// The signal is the progress hash PLUS the checkbox reading: ticking a box is
	// progress too, and a page with no `# Progress` section would otherwise hash a
	// constant empty string and stall on that absence alone.
	// A read-only caller (the GET endpoint) must not advance the clock: it reads
	// the current verdict but never stamps it, so a GET cannot reset a row's stall
	// timer or mask a stall from the tick.
	if readOnly {
		if !t.progressStallFor(ctx).StalledRead(row.Key(), row.ProgressHash+"|"+row.Met, now) {
			return "", false
		}
		return reasonProgressStalled, true
	}
	if !t.progressStallFor(ctx).Stalled(row.Key(), row.ProgressHash+"|"+row.Met, now) {
		return "", false
	}
	t.escalateStall(ctx, row)
	return reasonProgressStalled, true
}

// stallResumeDue reports whether the row's session ended without an exit record
// and has not yet been given its one stall-free resume.
//
// `dead` is the set of sessions the LEDGER reports as ended — which is exactly
// the set that carries an exit record. A session that is not in it and is not
// live was destroyed rather than stopped: a reboot, a crash, a killed child. Such
// a session must not be held by a stall clock it inherited, so it is allowed one
// resume first.
//
// The allowance is per session id, so a row that is resumed and then genuinely
// stalls is held on its next session — the fix cannot be used to suppress the
// gate forever.
//
// ⚠️ The allowance is PERSISTED. It used to live in an in-memory map, so a
// daemon restart re-granted every spent allowance and a row could be excused
// indefinitely by restarting. Persisting removes that re-grant; it does not
// remove the grant, because a genuinely new session id still gets its own pass.
func (t *FlaggedTick) stallResumeDue(
	ctx context.Context, sessionID string, dead map[string]struct{},
) bool {
	if sessionID == "" {
		return false
	}
	if _, ended := dead[sessionID]; ended {
		return false
	}
	return !t.stallResumeStoreFor(ctx).Spent(sessionID)
}

// rememberStallResume records that the session's one stall-free resume is spent.
func (t *FlaggedTick) rememberStallResume(ctx context.Context, sessionID string) {
	t.stallResumeStoreFor(ctx).Spend(sessionID)
}

// stallResumeStoreFor returns this tick's spent-allowance store, built once.
func (t *FlaggedTick) stallResumeStoreFor(ctx context.Context) *stallResumeStore {
	t.stallResumeOnce.Do(func() {
		t.stallResume = newStallResumeStore(t.flaggedCacheDir(ctx))
	})
	return t.stallResume
}

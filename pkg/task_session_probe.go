// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"
	"time"

	"github.com/bborbe/errors"
)

// TaskSessionProbe reads the names every live session is registered under, so
// the flagged tick can tell "the spawn is still registering or still running"
// from "the spawn is gone".
//
// The recently-spawned guard is in-process memory keyed on the task name
// (`t.opened`, folded in by mergeOpened), plus a ledger that a tab spawn may
// never reach. Neither carries an exit check, so a row whose spawned session
// registered, ran, and exited without writing `claude_session_id` back to the
// task page is held for the whole 90-minute window — and a row whose in-process
// entry is gone is opened beside a live session. Measured 2026-11-28 on
// `private-personal/task/OPNsense Update - 2026W48-sat`: two live sessions on
// one task.
//
// The registry is the durable answer to both: it lists a session under the task
// name while it runs, and stops listing it once it exits. One read serves every
// row in a tick — see taskSessionLiveness.
type TaskSessionProbe interface {
	// LiveNames returns the names of every live session. An error means the
	// registry could not be read — the caller must treat that as unreadable and
	// keep its rows held, never as "nothing is live".
	LiveNames(ctx context.Context) ([]string, error)
}

// registryTaskSessionProbe answers LiveNames from Claude Code's session
// registry.
//
// The join is the name a spawn registers under. A tab spawn passes the row name
// as the child's `--name`, so the registry records it verbatim (measured:
// `nameSource: user`, `name: "OPNsense Update - 2026W48-sat"`), while the tab
// title carries the `⚙ ` prefix `TabNameFor` adds. Both forms are matched, and
// `matchesTabName` handles the ` (n)` collision suffix.
type registryTaskSessionProbe struct {
	Registry SessionRegistry
}

// NewRegistryTaskSessionProbe creates a TaskSessionProbe over the session
// registry.
func NewRegistryTaskSessionProbe(registry SessionRegistry) TaskSessionProbe {
	return &registryTaskSessionProbe{Registry: registry}
}

// LiveNames returns the tab title of every live registry entry.
//
// ⚠️ Live is pid-checked, so a stale file left by a crashed session does not
// read as a live session — the one false positive that would hold a row for the
// full window. An unreadable registry is returned as an error, never as an
// empty slice.
func (p *registryTaskSessionProbe) LiveNames(ctx context.Context) ([]string, error) {
	if p.Registry == nil {
		return nil, errors.Errorf(ctx, "no session registry is wired")
	}
	live, err := p.Registry.Live(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(live))
	for _, entry := range live {
		names = append(names, entry.Name)
	}
	return names, nil
}

// taskSpawnEnded reports whether a never-opened task row's recorded spawn is
// provably over, so the recently-spawned guard must not hold it.
//
// The guard's two sources cannot tell a spawn that is gone from one still
// registering. The ledger files the spawn under the task label at spawn time and
// leaves the status empty until the session reports an end — measured
// 2026-11-28: `fef01fc6` carried the label with `status: ""` for the whole
// 90-minute hold — and `t.opened` is in-process memory that is never cleared.
// Neither is evidence about liveness, so both hold the row for the full window.
//
// The live registry is: it lists a session under the task name while it runs and
// stops once it exits. This answers true only when every escape is proven — a
// probe is wired, the read succeeded, no live session carries the name, and the
// recorded spawn is older than spawnNotLandedWindow (the registration grace). A
// failed read answers false: unreadable is not evidence of absence, and holding
// the row one more tick is the safe direction.
//
// A row with no recorded spawn at all is admitted too — the normal first open —
// and only a row that carried a record is logged as a spawn that ended.
func (t *FlaggedTick) taskSpawnEnded(
	row FlaggedRow,
	recent map[string]time.Time,
	now time.Time,
	fresh bool,
	taskLive taskSessionLiveness,
) bool {
	if !fresh || row.SessionID != "" {
		return false
	}
	if !taskLive.probed || taskLive.err != nil {
		return false
	}
	// A live session under the task name is the duplicate-open hazard the window
	// exists for, whatever the ledger says: a non-terminal ledger status proves
	// nothing, and a terminal one does not prove the process exited either
	// (measured 2026-11-23 — `done` at 19:14:19, pid alive until 20:13:30).
	if taskLive.has(row.Name) {
		return false
	}
	at, recorded := recent[labelKey(row.Name)]
	// Inside the registration grace the spawn may still be starting.
	if recorded && now.Sub(at) < spawnNotLandedWindow {
		return false
	}
	// A row with no recorded spawn is admitted the same way, silently: nothing
	// ended, so saying so would name a spawn that never happened. Every read-only
	// caller of the decision reaches this line too, so the statement would repeat
	// for as long as the row stays unopened.
	if recorded {
		t.logf("flagged-tick: spawn ended row=%s — admitting past recently-spawned", row.Name)
	}
	return true
}

// taskSessionLiveness is one registry read serving every row of a tick.
//
// It exists because the registry read walks the whole sessions directory: the
// bulk reader measured 126 files over 62 live sessions at 13.1 s for 62
// per-row reads (see SessionRegistry.Entries), so a 50-row tick must not probe
// per row.
type taskSessionLiveness struct {
	// names is every live session's registered name. Nil with a nil err means
	// no probe is wired.
	names []string
	// err is a failed read. Unreadable is not evidence of absence: a row whose
	// probe errored stays held.
	err error
	// probed records that a probe is wired at all, so a nil TaskSessions is
	// distinguishable from a probe that returned nothing.
	probed bool
}

// has reports whether a live session is registered under name, matching the raw
// name and the `⚙ `-prefixed tab title.
func (l taskSessionLiveness) has(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, base := range []string{name, TabNameFor(name)} {
		for _, entry := range l.names {
			if matchesTabName(entry, base) {
				return true
			}
		}
	}
	return false
}

// taskSessionLiveness reads the live session names once for the caller's tick.
func (t *FlaggedTick) taskSessionLiveness(ctx context.Context) taskSessionLiveness {
	if t.TaskSessions == nil {
		return taskSessionLiveness{}
	}
	names, err := t.TaskSessions.LiveNames(ctx)
	if err != nil {
		t.logf("flagged-tick: task registry read failed, recently-spawned stays ledger-only: %v", err)
		return taskSessionLiveness{err: err, probed: true}
	}
	return taskSessionLiveness{names: names, probed: true}
}

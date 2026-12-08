// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"

	"github.com/bborbe/errors"
)

// NewParkEventRelease releases every session of the due watch that carries the
// task, so the watch stops being due.
//
// ⚠️ **Release is per session, and the watch disappears only when its last
// session leaves.** `park-event.py release --event <slug> --session <id>` drops
// one member; the watch is removed when no members remain. Releasing the watch's
// sessions in order is therefore what makes the next `due` read omit it.
//
// A task that is no longer in any due watch is a no-op: the watch was already
// consumed (by a successful resume or a prior release), and releasing again would
// be a lie about what this tick did.
func NewParkEventRelease(run KeepaliveScriptRunner) func(ctx context.Context, task string) error {
	return func(ctx context.Context, task string) error {
		if run == nil {
			return errors.New(ctx, "park-event release has no script runner")
		}
		watches, err := readDueWatches(ctx, run)
		if err != nil {
			return err
		}
		for _, watch := range watches {
			if !watchCarriesTask(watch, task) {
				continue
			}
			if releaseErr := releaseWatch(ctx, run, watch, task); releaseErr != nil {
				return releaseErr
			}
		}
		return nil
	}
}

// readDueWatches reads `park-event.py due --json` and returns the due watches.
func readDueWatches(ctx context.Context, run KeepaliveScriptRunner) ([]ParkEventWatch, error) {
	output, code, err := run(ctx, "due", "--json")
	if err != nil {
		return nil, errors.Wrap(ctx, err, "park-event due failed before release")
	}
	if code != 0 {
		return nil, errors.Errorf(ctx, "park-event due exited %d before release", code)
	}
	var parsed ParkEventDue
	if unmarshalErr := json.Unmarshal([]byte(output), &parsed); unmarshalErr != nil {
		return nil, errors.Wrap(ctx, unmarshalErr, "park-event due printed unparseable JSON before release")
	}
	if parsed.Store == "unreadable" {
		return nil, errors.Errorf(ctx, "park-event store unreadable before release: %s", parsed.Reason)
	}
	return parsed.Due, nil
}

// releaseWatch drops the sessions of one watch that carry the task. A watch can
// carry sessions for several tasks; releasing a sibling's session would lose a
// live row's resume, so only the terminal task's own sessions leave.
func releaseWatch(ctx context.Context, run KeepaliveScriptRunner, watch ParkEventWatch, task string) error {
	for _, session := range watch.Sessions {
		if watch.Tasks[session] != task {
			continue
		}
		_, relCode, relErr := run(ctx, "release", "--event", watch.Slug, "--session", session)
		if relErr != nil {
			return errors.Wrapf(ctx, relErr, "release %s from %s failed", session, watch.Slug)
		}
		if relCode != 0 {
			return errors.Errorf(ctx, "release %s from %s exited %d", session, watch.Slug, relCode)
		}
	}
	return nil
}

// watchCarriesTask reports whether the watch names the task in any of its
// session→task entries.
func watchCarriesTask(watch ParkEventWatch, task string) bool {
	for _, name := range watch.Tasks {
		if name == task {
			return true
		}
	}
	return false
}

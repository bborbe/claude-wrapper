// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
)

// DueParkWatchProcedure resumes a worker whose park watch has come due.
//
// A park watch is a session that parked itself with a re-check time. Nothing else
// wakes it: the worker is not lapsed (its process may be gone) and no round owns
// it, so a missed re-check leaves the row parked forever. This procedure is the
// only leg that resumes one.
//
// ⚠️ **The watch is CONSUMED by the resume, and that is the de-duplication.**
// There is no separate claim store here, because the store the watch lives in is
// the same store the resume writes: once the row is resumed it is no longer due,
// so a second writer finds nothing. That is why this procedure does not take
// `--claim-resume` — the script's claim covers the topic tier's recorded session
// ids, and a park watch is not one of those.
type DueParkWatchProcedure struct {
	// DueTasks reports every TASK whose watch has come due, sorted.
	//
	// ⚠️ A task NAME, not a session id. `park-event.py due` prints one line per
	// watch naming the task — several sessions parked on one watch are still ONE
	// line — and the act is `/supervisor:open --task "<name>"`, which takes a name.
	// Naming a session here would make the act open the wrong thing.
	DueTasks func(ctx context.Context) ([]string, error)
	// Blockers returns the row's UNRESOLVED `blocked_by` entries, resolved through
	// the same vault-api read the flagged tick uses. A non-empty result skips the
	// task. nil means no check, which is the pre-fix behaviour and is wired only by
	// a caller that genuinely has no index.
	Blockers func(ctx context.Context, task string) ([]string, error)
	// TaskStatus returns the task's status from the same index the blockers read.
	// A terminal status (completed/aborted/hold) means the watch has nothing left
	// to resume, so the tick releases it instead of retrying forever. nil means no
	// check, which is the pre-fix behaviour and is wired only by a caller that
	// genuinely has no index.
	TaskStatus func(ctx context.Context, task string) (string, error)
	// Release drops the watch that carries the task, so a terminal-task watch
	// stops being due. It is required whenever TaskStatus is wired: a terminal
	// task with no release seam would be skipped forever and the watch would stay
	// due.
	Release func(ctx context.Context, task string) error
	// Resume opens the task BY NAME through the open surface (`OpenRow{Kind: task,
	// Vault, Name}` — the vault resolved by first hit across the filtered vault
	// list). It takes the TASK, not a session id: the watch names a task, and the
	// resume opens that task so a fresh session picks it up.
	Resume func(ctx context.Context, task string) error
}

// Name is the `action=` value this procedure writes.
func (p *DueParkWatchProcedure) Name() string { return "due-park-watch" }

// Run resumes at most one due watch per tick.
//
// One per tick for the same reason the dead-worker procedure resumes one: a
// backlog of due watches after a long outage must not fire at once.
func (p *DueParkWatchProcedure) Run(ctx context.Context) (KeepaliveEffect, error) {
	if p.DueTasks == nil {
		return KeepaliveEffect{}, errors.New(ctx, "due-park-watch has no watch source")
	}
	if p.Resume == nil {
		return KeepaliveEffect{}, errors.New(ctx, "due-park-watch has no resume action")
	}
	if p.TaskStatus != nil && p.Release == nil {
		return KeepaliveEffect{}, errors.New(ctx, "due-park-watch has a status source but no release action")
	}
	tasks, err := p.DueTasks(ctx)
	if err != nil {
		return KeepaliveEffect{}, errors.Wrap(ctx, err, "read park watches failed")
	}
	if len(tasks) == 0 {
		return KeepaliveEffect{Result: KeepaliveResultNone}, nil
	}
	return p.actOnFirstFree(ctx, tasks)
}

// taskAction is what actOnTask did with one due task.
type taskAction int

const (
	taskResumed taskAction = iota
	taskReleased
	taskSkipped
	taskReleaseFailed
)

// taskOutcome is the result of handling one due task: the action taken, the
// effect that describes it, and — for a failed release — the error it carried.
type taskOutcome struct {
	action taskAction
	effect KeepaliveEffect
	err    error
}

// actOnFirstFree resumes the first due task that is not gated, releases terminal
// watches, and reports the first release, gated skip or release failure when
// nothing resumed.
//
// ⚠️ **No head-of-line blocking, and no silent stall.** A gated or terminal task
// must not stop the scan: `DueTasks` is sorted, so the same task would otherwise
// be first every tick and the leg would resume nothing at all while it stayed
// open. Handle it, remember it for the log, continue — and a release that fails
// is remembered, never allowed to abort the scan, or the failure recreates the
// very stall this procedure removes.
func (p *DueParkWatchProcedure) actOnFirstFree(
	ctx context.Context,
	tasks []string,
) (KeepaliveEffect, error) {
	var firstSkip *KeepaliveEffect
	var firstRelease *KeepaliveEffect
	var firstReleaseErr error
	for _, task := range tasks {
		if task == "" {
			return KeepaliveEffect{}, errors.New(ctx, "due park watch names no task")
		}
		outcome, err := p.actOnTask(ctx, task)
		if err != nil {
			return KeepaliveEffect{}, err
		}
		switch outcome.action {
		case taskResumed:
			return outcome.effect, nil
		case taskReleased:
			if firstRelease == nil {
				firstRelease = &outcome.effect
			}
		case taskSkipped:
			if firstSkip == nil {
				firstSkip = &outcome.effect
			}
		case taskReleaseFailed:
			if firstReleaseErr == nil {
				firstReleaseErr = outcome.err
			}
		}
	}
	if firstRelease != nil {
		return *firstRelease, nil
	}
	if firstSkip != nil {
		return *firstSkip, nil
	}
	if firstReleaseErr != nil {
		return KeepaliveEffect{}, firstReleaseErr
	}
	return KeepaliveEffect{Result: KeepaliveResultNone}, nil
}

// actOnTask handles one due task: release a terminal watch, skip a gated row, or
// resume. Exactly one action is taken.
func (p *DueParkWatchProcedure) actOnTask(ctx context.Context, task string) (taskOutcome, error) {
	status, err := p.taskStatus(ctx, task)
	if err != nil {
		return taskOutcome{}, err
	}
	if isTerminalTaskStatus(status) {
		if releaseErr := p.release(ctx, task); releaseErr != nil {
			return taskOutcome{action: taskReleaseFailed, err: releaseErr}, nil
		}
		return taskOutcome{action: taskReleased, effect: *releasedEffect(task)}, nil
	}
	blockers, err := p.blockers(ctx, task)
	if err != nil {
		return taskOutcome{}, err
	}
	if len(blockers) > 0 {
		return taskOutcome{action: taskSkipped, effect: *blockedSkip(task, blockers)}, nil
	}
	if resumeErr := p.Resume(ctx, task); resumeErr != nil {
		return taskOutcome{}, errors.Wrapf(ctx, resumeErr, "resume %s failed", task)
	}
	return taskOutcome{
		action: taskResumed,
		effect: KeepaliveEffect{Result: KeepaliveResultResumed, SessionID: task},
	}, nil
}

// blockers returns the task's unresolved blockers, or nil when no check is wired.
func (p *DueParkWatchProcedure) blockers(ctx context.Context, task string) ([]string, error) {
	if p.Blockers == nil {
		return nil, nil
	}
	blockers, err := p.Blockers(ctx, task)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "read blockers for %s failed", task)
	}
	return blockers, nil
}

// taskStatus returns the task's status, or "" when no status source is wired.
func (p *DueParkWatchProcedure) taskStatus(ctx context.Context, task string) (string, error) {
	if p.TaskStatus == nil {
		return "", nil
	}
	status, err := p.TaskStatus(ctx, task)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "read status for %s failed", task)
	}
	return status, nil
}

// release drops the watch that carries the task.
func (p *DueParkWatchProcedure) release(ctx context.Context, task string) error {
	if p.Release == nil {
		return errors.New(ctx, "due-park-watch has no release action")
	}
	if err := p.Release(ctx, task); err != nil {
		return errors.Wrapf(ctx, err, "release watch for %s failed", task)
	}
	return nil
}

// isTerminalTaskStatus reports whether a task status means the watch has nothing
// left to resume. `hold` is included because a held row is a deliberate operator
// park, not a due resume: releasing its watch is what stops the tick retrying it.
func isTerminalTaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "aborted", "hold":
		return true
	default:
		return false
	}
}

// releasedEffect builds the attributable release: the watch's task and the reason
// it was terminal.
func releasedEffect(task string) *KeepaliveEffect {
	return &KeepaliveEffect{
		Result:    KeepaliveResultReleased,
		SessionID: task,
		Reason:    "terminal-task",
	}
}

// blockedSkip builds the attributable skip: the row, the reason, and the blockers
// that caused it.
func blockedSkip(task string, blockers []string) *KeepaliveEffect {
	return &KeepaliveEffect{
		Result:    KeepaliveResultSkipped,
		SessionID: task,
		Reason:    "blocked",
		Blockers:  blockers,
	}
}

// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bufio"
	"context"
	"log"
	"os"
	"regexp"
	"strings"

	"github.com/bborbe/claude-wrapper/pkg/sweepgate"
)

// continuationLimit is how many consecutive continuations a session may take with
// no change to its row's progress fingerprint before it is stopped.
//
// It is the bound the criterion names: continuation=1, 2 and 3 are sent, and the
// fourth turn ending the same way stops the session with reason `resume-churn`.
// The absence of a `continuation=4` line is the assertion, so this number is
// load-bearing — a log-only implementation that never bounds the loop would keep
// climbing past it.
const continuationLimit = 3

// continuationPrompt is the turn a continuation sends.
//
// It names the worker's own closing line rather than restating the task, so the
// worker resumes the step it already chose instead of re-planning it.
const continuationPrompt = "Continue with the next step you named in your last message. " +
	"Do not stop to summarise — take the step."

// waitingVerbPatterns are the `👤 You:` forms that mean the worker is waiting on
// someone else. A closer carrying any of them is never continued: the worker
// asked for an answer, not for another turn.
//
// ⚠️ Every pattern is word-anchored. A substring match would read ordinary own-
// step words as waits — `decide` contains `ci`, `discard` contains `card`,
// `preview` contains `review`, `awaiting` contains `wait` — and stop a worker
// that had a step to take. That is the defect this anchoring exists to prevent.
var waitingVerbPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bpick\b`),
	regexp.MustCompile(`(?i)\bapprove:`),
	regexp.MustCompile(`(?i)\byou run:`),
	regexp.MustCompile(`(?i)\breview:`),
	regexp.MustCompile(`(?i)\blater\b`),
}

// otherActorPatterns are the markers that make an `⏰ Next:` line someone else's
// step — the operator, a card, a pull request or CI, a clock, a manager, a
// reply. Word-anchored for the same reason as waitingVerbPatterns.
var otherActorPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\boperator\b`),
	regexp.MustCompile(`(?i)\bcard\b`),
	regexp.MustCompile(`(?i)\bpr #`),
	regexp.MustCompile(`(?i)\bpull request\b`),
	regexp.MustCompile(`(?i)\bci\b`),
	regexp.MustCompile(`(?i)\byou run\b`),
	regexp.MustCompile(`(?i)\bpick\b`),
	regexp.MustCompile(`(?i)\bapprove\b`),
	regexp.MustCompile(`(?i)\breview\b`),
	regexp.MustCompile(`(?i)\blater\b`),
	regexp.MustCompile(`(?i)\bwait(?:ing)?\b`),
	regexp.MustCompile(`(?i)\bclock\b`),
	regexp.MustCompile(`(?i)\bdeadline\b`),
	regexp.MustCompile(`(?i)\bmanager\b`),
	regexp.MustCompile(`(?i)\breply\b`),
}

// closerWantsContinuation reports whether closer asks this session to take the
// next step itself.
//
// The rule is fixed rather than left to the caller: the closer must carry NO
// waiting verb on its `👤 You:` line, and its `⏰ Next:` line must name the
// session — not the operator, a card, a pull request or CI, or a clock. A closer
// with no `⏰ Next:` line names no step, so it is not continued either.
func closerWantsContinuation(closer string) bool {
	if strings.TrimSpace(closer) == "" {
		return false
	}
	you, next := closerLines(closer)
	if you != "" {
		for _, pattern := range waitingVerbPatterns {
			if pattern.MatchString(you) {
				return false
			}
		}
	}
	if next == "" {
		return false
	}
	for _, pattern := range otherActorPatterns {
		if pattern.MatchString(next) {
			return false
		}
	}
	return true
}

// closerLines returns the last `👤 You:` and `⏰ Next:` lines of a closer.
func closerLines(closer string) (you, next string) {
	scanner := bufio.NewScanner(strings.NewReader(closer))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "👤 You:"):
			you = strings.TrimSpace(strings.TrimPrefix(line, "👤 You:"))
		case strings.HasPrefix(line, "⏰ Next:"):
			next = strings.TrimSpace(strings.TrimPrefix(line, "⏰ Next:"))
		}
	}
	return you, next
}

// continuationStep decides the count a continuation lands on, and whether that
// count is past the bound.
//
// A fingerprint that moved since the previous turn restarts the count at 1, so a
// worker that makes progress is never stopped. An unreadable fingerprint counts
// as unchanged, which keeps the bound in force when the row cannot be resolved —
// fail-closed, because the alternative is an unbounded nudge loop.
func continuationStep(prevFingerprint string, prevCount int, fingerprint string) (int, bool) {
	if fingerprint != "" && prevFingerprint != fingerprint {
		return 1, false
	}
	count := prevCount + 1
	return count, count > continuationLimit
}

// continuationClaim is what one turn-end evaluation got from the single-flight
// reservation.
type continuationClaim int

const (
	// continuationNotDue means this turn end does not continue: no own-step
	// closer, or a keep reason holds the child. The caller's stop path decides.
	continuationNotDue continuationClaim = iota
	// continuationInFlight means another evaluation in the same window already
	// holds the slot. This one must not send a second turn, and must not stop
	// the child either — the holder owns the next move.
	continuationInFlight
	// continuationClaimed means this evaluation owns the slot.
	continuationClaimed
)

// claimContinuation reserves this turn end's continuation slot and advances the
// count. It is the single-flight gate the zero-turn retry has as `retrying`.
//
// The keep reasons are re-read under the same lock: a turn written while the
// closer and the fingerprint were read must not be duplicated by a continuation.
func (c *child) claimContinuation(fingerprint string) (int, bool, continuationClaim) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.continuationPending {
		return 0, false, continuationInFlight
	}
	if _, keep := c.keepReasonLocked(); keep {
		return 0, false, continuationNotDue
	}
	count, over := continuationStep(c.continuationFingerprint, c.continuations, fingerprint)
	c.continuations = count
	c.continuationFingerprint = fingerprint
	if over {
		return count, true, continuationClaimed
	}
	c.continuationPending = true
	return count, false, continuationClaimed
}

// releaseContinuation clears the single-flight reservation, once the send has
// returned.
func (c *child) releaseContinuation() {
	c.mutex.Lock()
	c.continuationPending = false
	c.mutex.Unlock()
}

// tryContinuation continues a headless worker whose closer names its own next
// step, instead of stopping it. It reports whether it took that decision; a false
// return leaves the caller on the stop path.
//
// A true return means the turn end is handled — either this call sent the
// continuation, or another evaluation in the same window already owns it. Either
// way the caller must not stop the child.
func (c *child) tryContinuation(ctx context.Context) bool {
	closer := LastCloser(c.eventsPath)
	if !closerWantsContinuation(closer) {
		return false
	}
	fingerprint := c.rowProgress(ctx)
	count, over, claim := c.claimContinuation(fingerprint)
	switch claim {
	case continuationInFlight:
		log.Printf("agent %s: continuation already in flight — not sending a second turn", c.id)
		return true
	case continuationNotDue:
		return false
	}
	if over {
		log.Printf(
			"agent %s: resume-churn — %d consecutive continuations with no progress; stopping the session",
			c.id, count,
		)
		return false
	}
	defer c.releaseContinuation()
	log.Printf("agent %s: continuation=%d — the closer names the session's own next step", c.id, count)
	if err := c.send(ctx, continuationPrompt); err != nil {
		log.Printf("WARNING: continuation=%d for %s could not be sent, stopping instead: %v", count, c.id, err)
		return false
	}
	return true
}

// rowProgress resolves the session's anchored task and returns its progress
// fingerprint, or "" when the row cannot be read.
func (c *child) rowProgress(ctx context.Context) string {
	if c.taskResolver == nil {
		return ""
	}
	task, err := c.taskResolver.Resolve(ctx, c.id)
	if err != nil || task.Matches != 1 {
		return ""
	}
	return task.Progress
}

// progressReadingFor returns the page's progress fingerprint — the same pair the
// stall clock and the resume cap key on, so all three agree about what "progress"
// means.
func progressReadingFor(path string) string {
	body, err := readPageBody(path)
	if err != nil {
		return ""
	}
	return sweepgate.ProgressHash(body) + "|" + sweepgate.CheckboxCount(body, "")
}

// readPageBody returns the file's text after its frontmatter block.
func readPageBody(path string) (string, error) {
	content, err := os.ReadFile(path) // #nosec G304 -- path comes from the task resolver
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(content), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return string(content), nil
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			return strings.Join(lines[i+1:], "\n"), nil
		}
	}
	return string(content), nil
}

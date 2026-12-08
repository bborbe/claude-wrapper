// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// RowState is the answer to "what is this flagged row doing", and the whole of
// what the broken-row count reports.
//
// It exists because the tick line's three buckets (`opened`, `refused`,
// `skipped`) answer "what did the tick do", not "is this row running". A row can
// skip every tick for six different reasons, three of which mean it is working
// fine and three of which mean nothing will ever move it — and the buckets
// cannot tell them apart. Measured 2026-12-02: 39 of 56 operator-flagged
// in-progress rows were not running, and no line said so.
type RowState string

const (
	// RowStateRunning is a row with a live session that is making progress, or a
	// row this tick just started or nudged.
	RowStateRunning RowState = "running"
	// RowStateWaitingOnOperator is a row an open attention card names: it is not
	// running, and it is not broken either — the operator is the next actor.
	RowStateWaitingOnOperator RowState = "waiting-on-operator"
	// RowStateWaiting is a row with no live session and a named observable that can
	// still change: a non-terminal blocker, a future date, an open PR, a host, an
	// open in flight.
	RowStateWaiting RowState = "waiting"
	// RowStateBroken is everything else: no live session and nothing that can move
	// the row without an operator or a fix.
	RowStateBroken RowState = "broken"
	// RowStateExcluded is a row this loop does not count at all — another vault
	// family's row, which its own loop classifies.
	RowStateExcluded RowState = "excluded"
)

// AvailableRowStates is the counted set, in the order the line and the card
// print. It excludes RowStateExcluded, which is never counted.
var AvailableRowStates = []RowState{
	RowStateRunning,
	RowStateWaitingOnOperator,
	RowStateWaiting,
	RowStateBroken,
}

// The reasons the classifier names for the two positive outcomes, so the card
// and the log use one vocabulary rather than a sentence per call site.
const (
	// rowReasonOpened / rowReasonNudged are the two positive buckets: the tick
	// itself is the proof the row is running, so no session probe is consulted.
	rowReasonOpened = "opened-this-tick"
	rowReasonNudged = "nudged-this-tick"
	// rowReasonLiveProgress is a live session whose progress moved inside the
	// window.
	rowReasonLiveProgress = "live-progress"
	// rowReasonLiveNoChange is a live session that has produced nothing for
	// progressStallThreshold: it holds a process but is doing no work.
	rowReasonLiveNoChange = "live-no-change"
	// rowReasonUnflagged marks a considered row nobody flagged; it is excluded
	// from the count, never classified.
	rowReasonUnflagged = "unflagged"
	// reasonAwaitingApproval is the operator-approval inbox hold. It is a bare
	// literal in heldStateReason; named here so the classifier and the hold cannot
	// drift apart on its spelling.
	reasonAwaitingApproval = "awaiting-approval"
)

// RowStateInput is everything the classifier may consult for ONE row.
//
// It is a plain struct rather than the FlaggedRow itself because the tick has
// already spent its reads by the time it classifies: the bucket, the reason and
// the live verdict are its own results, and a classifier that re-probed would
// disagree with the tick that acted on the row.
type RowStateInput struct {
	// Reason is the reason CLASS the tick recorded (`blocked`, `parked-on-pr`, …),
	// already cut from the `key: reason` entry. Empty for an eligible row.
	Reason string
	// Opened and Nudged are set by the caller from the tick's own result lists.
	Opened bool
	Nudged bool
	// Live is whether the row has a live session, as the tick's liveness verdict
	// reported it.
	Live bool
	// ChangedInWindow is whether the live session's progress moved inside
	// progressStallThreshold.
	ChangedInWindow bool
	// CardOpen is whether an open attention card names the row.
	CardOpen bool
	// BlockedNonTerminal is whether the row's blocker is still in progress. A
	// blocker that is aborted or missing reads false — it will never complete, so
	// the row cannot move without an operator.
	BlockedNonTerminal bool
	// BlockedNeverClears names the blocker behind a row that cannot clear, and
	// why, when the row source computed it. It is set together with a false
	// BlockedNonTerminal and empty only for a cache written by an older build,
	// which then falls back to the bare class.
	BlockedNeverClears string
	// Deferred is a future `defer_date` — a row the eligibility query hides.
	Deferred bool
	// ForeignVault is a row another vault family's loop owns.
	ForeignVault bool
	// Unflagged is a row the tick considers but nobody flagged. The goal/topic
	// query admits every `in_progress` goal and topic, flagged or not, so the
	// manager-admission path can see an absent one; those rows are refused
	// `flag-provenance-unrecorded`, and counting them would inflate `broken` with
	// rows the measure is not about. The population is FLAGGED rows only (SC1).
	Unflagged bool
	// StatedWait is the wait the row's last session declared in its closing text,
	// already classified: non-empty means the session ended by naming something
	// that can still change. It is the signal that separates a row waiting on the
	// operator from one nothing will move.
	StatedWait string
	// WaitOnOperator is set with StatedWait when the named wait is the operator's
	// move (a `pick —`, a `you run:`, a card), as opposed to another session, a PR
	// or a date.
	WaitOnOperator bool
}

// reasonStatedWait is the reason a row carries when its last session ended by
// naming a wait. It is one token for both waiting states; which state it maps to
// is decided by WaitOnOperator.
const reasonStatedWait = "stated-wait"

// ClassifyRowState maps one row to exactly one state, and names the reason.
//
// The order is the operator-facing contract, not an implementation detail: a
// LIVE session decides before any hold, because a busy session is running
// whatever the tick's hold says, and counting it broken would make "broken = 0"
// unreachable during every long turn — which trains the reader to ignore the
// card, the exact failure this measure exists to end.
func ClassifyRowState(in RowStateInput) (RowState, string) {
	if in.ForeignVault {
		return RowStateExcluded, reasonForeignVault
	}
	if in.Unflagged {
		return RowStateExcluded, rowReasonUnflagged
	}
	// Case 0: the tick itself started or nudged the row. No probe needed, and no
	// probe could be more current than the action.
	if in.Opened {
		return RowStateRunning, rowReasonOpened
	}
	if in.Nudged {
		return RowStateRunning, rowReasonNudged
	}
	// Case 1: a live session making progress is running, whatever the hold says.
	if in.Live && in.ChangedInWindow {
		return RowStateRunning, rowReasonLiveProgress
	}
	// Case 2: a live session that has produced nothing for the window is a stuck
	// process, not a working one.
	if in.Live {
		return RowStateBroken, rowReasonLiveNoChange
	}
	// Case 3: no live session — the hold reason decides.
	return classifyHeldRow(in)
}

// classifyHeldRow is case 3: the row has no live session, so what the tick held
// it for is the whole answer.
//
// The test every `waiting` arm must pass: does the row carry a NAMED observable
// that can still change without an operator? A capacity hold, a throttle or a
// stall clock does not — nothing on the row moves those — so they are broken
// here even though they are not the row's fault.
func classifyHeldRow(in RowStateInput) (RowState, string) {
	if in.Deferred {
		// A future `defer_date` is a date that will pass on its own.
		return RowStateWaiting, "deferred"
	}
	switch in.Reason {
	case reasonBlocked:
		if in.BlockedNonTerminal {
			return RowStateWaiting, reasonBlocked
		}
		// An aborted blocker or a blocker title that does not exist: nothing will
		// ever complete it, so the row waits on an operator, not on time. The
		// blocker's name and the reason it cannot clear ride on the card, so the
		// reader does not have to re-derive which blocker is dead.
		if in.BlockedNeverClears != "" {
			return RowStateBroken, "blocked-never-clears: " + in.BlockedNeverClears
		}
		return RowStateBroken, "blocked-never-clears"
	case reasonSleeping:
		// A `.sleeping` marker names a future instant: the row waits on a date that
		// will pass on its own, exactly like `deferred`.
		return RowStateWaiting, reasonSleeping
	case reasonSleepingUnreadable:
		// The marker could not be read. The row is held (the open path fails closed
		// on the same read), but nothing clears an unreadable marker, so it is
		// broken rather than waiting — the false `broken=0` this measure prevents.
		return RowStateBroken, reasonSleepingUnreadable
	case string(ParkedOnCard):
		return RowStateWaitingOnOperator, string(ParkedOnCard)
	case string(ParkedOnPR), string(ParkedOnHost), string(ParkedUntil):
		return RowStateWaiting, in.Reason
	case reasonAwaitingApproval:
		// A non-operator flag on a `todo` row: the approval inbox is the operator's
		// move, but only while a card actually names the row.
		if in.CardOpen {
			return RowStateWaitingOnOperator, reasonAwaitingApproval
		}
		return RowStateBroken, reasonAwaitingApproval + "-uncarded"
	}
	if state, ok := classifyOpenRefusal(in.Reason); ok {
		return state, in.Reason
	}
	// A session that ended by naming a wait has a named observable, so the row is
	// waiting on it — not broken. This is the arm that fixes the misfiling the
	// stall clock alone cannot see: a resumed session that closes with "blocked on
	// your observation line" leaves the `# Progress` hash untouched, so the clock
	// fires while the row is in fact waiting on the operator.
	if in.StatedWait != "" {
		if in.WaitOnOperator {
			return RowStateWaitingOnOperator, reasonStatedWait
		}
		return RowStateWaiting, reasonStatedWait
	}
	// Everything else has no observable that can move it without an operator or a
	// fix: `progress-stalled`, `caps refused`, `unconsidered`, `row budget`,
	// `admission-capped`, `recently-spawned`, `stopped`, the provenance refusals,
	// the unreadable stores, the page/config defects, and a `parked-*` whose probe
	// errored.
	return RowStateBroken, brokenReason(in.Reason)
}

// classifyOpenRefusal handles the open endpoint's refusals, which reach the tick
// as `<reason>: <message>` rather than a bare reason — so an exact match on the
// reason string never fires for them. It reports ok=false for any reason it does
// not own, leaving the caller's default to decide.
//
// Only two open refusals are a wait: an open already in flight for this row, and
// a `parked` refusal whose marker is a `.sleeping` window or a future
// `defer_date` — both clear on their own. A `parked` refusal from a `.stopped`
// marker, or from a marker read that failed, is broken: nothing clears it
// without an operator. The marker is read from the message the open decision
// writes (`open_decision.go`, `decideOpenPark`): `"<name>" is parked: <marker>
// <instant> — …`.
func classifyOpenRefusal(reason string) (RowState, bool) {
	class, message, _ := strings.Cut(reason, ": ")
	switch class {
	case OpenReasonInFlight:
		return RowStateWaiting, true
	case OpenReasonParked:
		_, marker, found := strings.Cut(message, " is parked: ")
		if !found {
			// The marker read failed (`read park state … failed`): fail closed.
			return RowStateBroken, true
		}
		if strings.HasPrefix(marker, "defer_date ") || strings.Contains(marker, ".sleeping ") {
			return RowStateWaiting, true
		}
		return RowStateBroken, true
	}
	return "", false
}

// brokenReason keeps the tick's own reason on the card when it has one, so a
// broken row is diagnosable from the card alone.
func brokenReason(reason string) string {
	if reason == "" {
		return "eligible-but-not-opened"
	}
	return reason
}

// RowStateEntry is one row's classification, as the card and the read endpoint
// carry it.
type RowStateEntry struct {
	// Kind is the row's kind (`task`, `goal`, `topic`). With Key it is the row's
	// identity: a key is the session id when one is recorded, and one session can
	// serve a task and a goal, so two distinct rows may share a Key.
	Kind string `json:"kind"`
	// Key is the row's session id, or its vault/kind/name key when no session is
	// recorded — the same one the tick line names.
	Key string `json:"key"`
	// State and Reason are the classifier's answer.
	State  RowState `json:"state"`
	Reason string   `json:"reason"`
}

// FlaggedStatesSnapshot is one family tick's last classification, as the read
// endpoint serves it.
//
// It is per FAMILY and never merged across families: each tick's population is
// its own vault family, so a summed total would match no single listing.
type FlaggedStatesSnapshot struct {
	// Family is the tick's own vault name, the identity the card's producer id
	// carries too.
	Family string `json:"family"`
	// TickedAt is when the classified tick ran. A reader uses it to tell a stale
	// snapshot from a current one.
	TickedAt time.Time       `json:"ticked_at"`
	Counts   RowStateCounts  `json:"counts"`
	Total    int             `json:"total"`
	Rows     []RowStateEntry `json:"rows"`
}

// FlaggedStates returns this tick's last classification, and false until the
// first tick has classified anything.
//
// The false case is load-bearing: before a tick runs there is no measurement, and
// a zero-valued snapshot would read as "nothing broken" — the one wrong answer
// this measure exists to make impossible.
func (t *FlaggedTick) FlaggedStates() (FlaggedStatesSnapshot, bool) {
	t.statesMu.Lock()
	defer t.statesMu.Unlock()
	if t.lastStates == nil {
		return FlaggedStatesSnapshot{Family: t.OwnVault.Name}, false
	}
	return *t.lastStates, true
}

// storeStates keeps the tick's classification for the read endpoint. The rows are
// copied so a later tick cannot mutate a snapshot a reader already holds.
func (t *FlaggedTick) storeStates(entries []RowStateEntry, counts RowStateCounts, at time.Time) {
	rows := make([]RowStateEntry, len(entries))
	copy(rows, entries)
	snapshot := FlaggedStatesSnapshot{
		Family:   t.OwnVault.Name,
		TickedAt: at,
		Counts:   counts,
		Total:    counts.Total(),
		Rows:     rows,
	}
	t.statesMu.Lock()
	defer t.statesMu.Unlock()
	t.lastStates = &snapshot
}

// RowStateCounts is the per-state tally published on every tick.
type RowStateCounts struct {
	Running           int `json:"running"`
	WaitingOnOperator int `json:"waiting_on_operator"`
	Waiting           int `json:"waiting"`
	Broken            int `json:"broken"`
}

// Total is the number of counted rows, excluded ones not included.
func (c RowStateCounts) Total() int {
	return c.Running + c.WaitingOnOperator + c.Waiting + c.Broken
}

// Count adds one entry's state.
func (c *RowStateCounts) Count(state RowState) {
	switch state {
	case RowStateRunning:
		c.Running++
	case RowStateWaitingOnOperator:
		c.WaitingOnOperator++
	case RowStateWaiting:
		c.Waiting++
	case RowStateBroken:
		c.Broken++
	}
}

// AggregateRowStates tallies a set of entries.
func AggregateRowStates(entries []RowStateEntry) RowStateCounts {
	var counts RowStateCounts
	for _, entry := range entries {
		counts.Count(entry.State)
	}
	return counts
}

// formatRowStateCounts renders the tally in a fixed order so the line is stable
// across runs of the same tick. A state with no rows is still printed: a zero is
// the reading a reader most needs ("nothing is broken"), and omitting it would
// make "absent" and "zero" indistinguishable.
func formatRowStateCounts(c RowStateCounts) string {
	return strings.Join([]string{
		fmt.Sprintf("%s=%d", RowStateRunning, c.Running),
		fmt.Sprintf("%s=%d", RowStateWaitingOnOperator, c.WaitingOnOperator),
		fmt.Sprintf("%s=%d", RowStateWaiting, c.Waiting),
		fmt.Sprintf("%s=%d", RowStateBroken, c.Broken),
	}, ",")
}

// countedEntries drops the excluded rows, keeping input order, so every entry
// left is one the four counts include and `len(rows) == total` holds.
func countedEntries(entries []RowStateEntry) []RowStateEntry {
	out := make([]RowStateEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.State != RowStateExcluded {
			out = append(out, entry)
		}
	}
	return out
}

// BrokenEntries returns only the broken rows, in the input order, which is what
// the card names.
func BrokenEntries(entries []RowStateEntry) []RowStateEntry {
	out := make([]RowStateEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.State == RowStateBroken {
			out = append(out, entry)
		}
	}
	return out
}

// rowStateChangeFileName is the file the per-row progress clock is persisted to.
//
// It sits beside `progress-stall.json` and for the same reason: the daemon
// restarts on every deploy, and a change clock that reset on each restart could
// never age past its window.
//
// ⚠️ It is a SEPARATE file from the stall clock, deliberately. The stall clock
// decides whether the tick HOLDS a row; stamping it from the classifier would
// change what the tick opens, and this task observes only.
const rowStateChangeFileName = "row-state-change.json"

// rowStateChangeStamp is one row's progress clock.
type rowStateChangeStamp struct {
	// Hash is the progress reading the clock was started for.
	Hash string `json:"hash"`
	// Since is when that hash was first seen.
	Since time.Time `json:"since"`
}

// rowStateChangeTracker answers whether a live row's progress moved inside the
// window.
//
// It is a clock, not a verdict: the caller supplies `now` and the window, so a
// test can drive it without sleeping.
type rowStateChangeTracker struct {
	dir string

	mu     sync.Mutex
	mem    map[string]rowStateChangeStamp
	loaded bool
}

// newRowStateChangeTracker builds a tracker over dir. An empty dir keeps the
// clock in memory only, which is what a fixture gets.
func newRowStateChangeTracker(dir string) *rowStateChangeTracker {
	return &rowStateChangeTracker{dir: dir}
}

// Changed reports whether key's progress reading differs from the one its clock
// was started for, or the clock is younger than window.
//
// First sight — no prior stamp — reports CHANGED. It fails OPEN to `running`, the
// same direction progressStallTracker.Stalled fails open to "not stalled": a row
// the daemon has just met must not be reported broken on no evidence, and the
// count's job is to name rows that are provably stuck, not to punish a restart.
func (t *rowStateChangeTracker) Changed(key, hash string, now time.Time, window time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.load()
	prev, ok := t.mem[key]
	if !ok || prev.Hash != hash {
		t.mem[key] = rowStateChangeStamp{Hash: hash, Since: now}
		t.save()
		return true
	}
	return now.Sub(prev.Since) < window
}

// load reads the persisted clock once per process.
func (t *rowStateChangeTracker) load() {
	if t.loaded {
		return
	}
	t.loaded = true
	t.mem = map[string]rowStateChangeStamp{}
	if t.dir == "" {
		return
	}
	body, err := os.ReadFile(filepath.Join(t.dir, rowStateChangeFileName))
	if err != nil {
		return
	}
	_ = json.Unmarshal(body, &t.mem)
}

// save persists the clock atomically — temp file, then rename — the same way
// progressStallTracker.persistLocked does, so a crash mid-write cannot leave a
// truncated file that reloads as an empty clock. A failed write leaves the
// in-memory clock correct for this process, so it is not an error the caller can
// act on.
func (t *rowStateChangeTracker) save() {
	if t.dir == "" {
		return
	}
	if err := os.MkdirAll(t.dir, 0o700); err != nil {
		return
	}
	body, err := json.Marshal(t.mem)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(t.dir, "*.json.tmp")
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
	_ = os.Rename(name, filepath.Join(t.dir, rowStateChangeFileName))
}

// progressReading is the progress signal a row's change clock is keyed on: the
// `# Progress` content hash plus the checkbox reading.
//
// Ticking a box is progress too, and a page with no `# Progress` section would
// otherwise hash a constant empty string and read as stuck on that absence
// alone. It is the same reading the stall clock uses, so the two clocks cannot
// disagree about what "progress" means.
func progressReading(row FlaggedRow) string {
	return row.ProgressHash + "|" + row.Met
}

// attachRowStates classifies every counted row and writes the entries and the
// tally onto the tick result.
//
// The rows the eligibility query HIDES are counted too: without them the four
// counts would silently omit every future-deferred row — measured 2026-12-05,
// 30 of 77 flagged in-progress tasks never reached the tick at all.
func (t *FlaggedTick) attachRowStates(
	ctx context.Context, rows []FlaggedRow, result *FlaggedTickResult, now time.Time,
) {
	entries := t.classifyRowStates(ctx, rows, result, now)
	// The deferred pass dedupes against EVERY considered key, excluded ones
	// included, so it runs before the excluded rows are dropped.
	entries = t.appendDeferredStates(ctx, entries)
	// Excluded rows (another family's, or unflagged) are not part of the measure.
	// Keeping them in RowStates made the endpoint's `rows` disagree with its
	// `total` — on a family with no flagged rows, ~119 rows beside `total=0`.
	entries = countedEntries(entries)
	result.RowStates = entries
	result.RowStateCounts = AggregateRowStates(entries)
	t.storeStates(entries, result.RowStateCounts, now)
	t.publishBrokenCard(ctx, entries)
}

// DeferredRowSource lists the flagged rows the eligibility query hides because
// their `defer_date` is in the future.
//
// Optional on purpose: it is a count-only read, so a source that cannot answer it
// (a fixture, the exec source) still ticks — its deferred rows are simply not
// counted, which the line shows as a smaller total rather than a silent zero.
type DeferredRowSource interface {
	DeferredRows(ctx context.Context) ([]FlaggedRow, error)
}

// appendDeferredStates adds one entry per deferred row not already counted.
//
// These rows classify as `waiting` on their own date. The live check is NOT
// applied to them: `DeferredRows` cannot resolve a transcript, because a session's
// transcript is keyed by the session's cwd and the vault-api list projection
// serves no cwd for any kind — so there is no signal here to tell a deferred row
// something is already working on from one that is simply scheduled. The date is
// the row's named observable, which is what `waiting` means.
func (t *FlaggedTick) appendDeferredStates(
	ctx context.Context, entries []RowStateEntry,
) []RowStateEntry {
	source, ok := t.Source.(DeferredRowSource)
	if !ok {
		return entries
	}
	rows, err := source.DeferredRows(ctx)
	if err != nil {
		// A failed count-only read must not fail the tick: the rows it would have
		// named are the ones that are NOT being opened, so dropping the tick over
		// them would be strictly worse than under-reporting them.
		t.logf("flagged-tick: deferred count read failed: %v", err)
		return entries
	}
	// The identity is (kind, key), never the key alone. A key is the session id
	// when one is recorded, and one session may serve a task AND a goal: measured
	// live on v0.93.2 (2026-12-07), a deferred flagged task shared its session with
	// a considered flagged goal, so a key-only subtraction dropped the task as
	// "already considered" and `total` read one short for as long as they shared it.
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		seen[rowStateIdentity(entry.Kind, entry.Key)] = true
	}
	for _, row := range rows {
		key := row.Key()
		if seen[rowStateIdentity(row.Kind, key)] {
			continue
		}
		// `DeferredRows` reads every vault in the index, so without this each family
		// tick would count every family's deferred rows — the same row once per
		// family, and a family with no flagged rows of its own reporting a waiting
		// count. Same name-only family compare the tick's own `foreign-vault` skip
		// uses (`classify`).
		if err := RefuseForeignVault(ctx, t.OwnVault, row.Vault, ""); err != nil {
			continue
		}
		state, reason := ClassifyRowState(RowStateInput{Deferred: true})
		entries = append(entries, RowStateEntry{Kind: row.Kind, Key: key, State: state, Reason: reason})
	}
	return entries
}

// sessionCloser returns the row's last session's closing text, or "".
//
// The store is resolved through sessionStore, never read off the field: main.go
// wires no Sessions, so in the daemon the field is always nil and a direct read
// would make every closer "" — the classification would silently never fire.
// An unresolvable store still yields "" — the same fail-open direction every
// other read here takes: no closer means the row keeps the verdict the tick's
// own hold produced.
func (t *FlaggedTick) sessionCloser(ctx context.Context, row FlaggedRow) string {
	if row.SessionID == "" {
		return ""
	}
	store := t.sessionStore(ctx)
	if store == nil {
		return ""
	}
	return LastCloser(filepath.Join(store.Dir(row.SessionID), sessionEventsName))
}

// rowStateIdentity is a row's identity in the count: its kind plus its key.
func rowStateIdentity(kind, key string) string {
	return kind + "\x00" + key
}

// rowStatesField renders the `row_states=` tick-line field, or "" when no row was
// counted.
//
// It answers "is this row running", which no action bucket can: a skipped row may
// be working fine or stuck forever. The four counts sum to `total`, so a row
// cannot go missing from the measure unnoticed.
func (r FlaggedTickResult) rowStatesField() string {
	if r.RowStateCounts.Total() == 0 {
		return ""
	}
	return fmt.Sprintf(
		" row_states=%s total=%d",
		formatRowStateCounts(r.RowStateCounts), r.RowStateCounts.Total(),
	)
}

// rowStateChangeTrackerFor returns this tick's change clock, built once.
func (t *FlaggedTick) rowStateChangeTrackerFor(ctx context.Context) *rowStateChangeTracker {
	t.rowStateChangeOnce.Do(func() {
		t.rowStateChange = newRowStateChangeTracker(t.flaggedCacheDir(ctx))
	})
	return t.rowStateChange
}

// classifyRowStates builds one entry per considered row, in the tick's own order.
//
// It runs AFTER the decision pass, so the bucket it reads is the one the tick
// acted on rather than a second opinion.
func (t *FlaggedTick) classifyRowStates(
	ctx context.Context, rows []FlaggedRow, result *FlaggedTickResult, now time.Time,
) []RowStateEntry {
	opened := stringSet(result.Opened)
	nudged := stringSet(result.Nudged)
	// `key: reason` entries are the only place a skipped or refused row's cause
	// survives, so both lists are indexed once.
	skipped := reasonByKey(result.Skipped)
	refused := reasonByKey(result.Refused)
	change := t.rowStateChangeTrackerFor(ctx)
	entries := make([]RowStateEntry, 0, len(rows))
	for _, row := range rows {
		key := row.Key()
		in := RowStateInput{
			Reason:       firstNonEmpty(skipped[key], refused[key]),
			Opened:       opened[key],
			Nudged:       nudged[key],
			Deferred:     row.Deferred,
			ForeignVault: inReason(skipped, refused, key, reasonForeignVault),
			Unflagged:    !row.Flag,
		}
		// A live SESSION is any of: the two not-absent reasons (liveness could not
		// prove the session gone), and `already-live` — the open endpoint found the
		// row's recorded session in the live registry, or a goal/topic's manager
		// chain is live. All of them take the case 1/2 change check; none is a hold.
		// Sending `already-live` down the hold path reported every live manager as
		// broken.
		if isLiveReason(in.Reason) {
			in.Live = true
			in.ChangedInWindow = t.liveRowChanged(row, now, change)
		}
		if in.Reason == reasonBlocked {
			in.BlockedNonTerminal = len(row.BlockedBy) > 0 && !row.BlockedUnresolvable
			in.BlockedNeverClears = row.BlockedNeverClears
		}
		// A row with no live session and a hold reason is the only case the closer
		// can settle, so it is the only case read: a live row is judged by its
		// progress, and an eligible row is being opened.
		if row.Kind == "task" && !in.Live && in.Reason != "" {
			if onOperator, ok := ClassifyStatedWait(t.sessionCloser(ctx, row)); ok {
				in.StatedWait = reasonStatedWait
				in.WaitOnOperator = onOperator
			}
		}
		state, reason := ClassifyRowState(in)
		entries = append(entries, RowStateEntry{Kind: row.Kind, Key: key, State: state, Reason: reason})
	}
	return entries
}

// changeTranscriptMtime is the transcript mtime the row-state change check reads.
//
// It is `transcriptMtime`, plus a fallback for a row whose page records no `cwd`:
// the session id alone names the transcript, so one glob across the project
// directories finds it. Without the fallback the transcript arm never fired for a
// cwd-less page, and a working live session read `broken live-no-change` (measured
// live on v0.89.4, 2026-12-07: a transcript written 5 minutes before the tick).
//
// The fallback is used ONLY here. The tick's liveness decision keeps the cwd-only
// `transcriptMtime`, because changing what the tick opens or holds is not this
// count's business.
func (t *FlaggedTick) changeTranscriptMtime(row FlaggedRow) (time.Time, error) {
	mtime, err := t.transcriptMtime(row)
	if err != nil || !mtime.IsZero() {
		return mtime, err
	}
	// A session id is a UUID; refuse anything that would widen the glob.
	if row.SessionID == "" || strings.ContainsAny(row.SessionID, `*?[]\/`) {
		return time.Time{}, nil
	}
	dir, err := t.projectsDir()
	if err != nil {
		return time.Time{}, err
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*", row.SessionID+".jsonl"))
	if err != nil {
		return time.Time{}, err
	}
	var newest time.Time
	for _, match := range matches {
		info, statErr := os.Stat(match)
		if statErr != nil {
			continue
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	return newest, nil
}

// liveRowChanged reports whether a live row's progress moved inside the window:
// a transcript write, or a `# Progress` / checkbox change.
//
// ⚠️ A goal or topic is running whenever its session is live, and the window never
// applies to it. Only a TASK has a progress clock — `progressStalledHold` reads one
// only for `kind == "task"`, and the page fields behind it (`ProgressHash`, `Met`)
// are populated by `taskFields`, which reads a task's record endpoint alone. For a
// goal or topic the reading is therefore the constant `"|"` forever, so judging it
// by "unchanged for the window" would report every live manager as broken 30
// minutes after the daemon first met it — the exact failure the precedence order
// exists to prevent.
func (t *FlaggedTick) liveRowChanged(
	row FlaggedRow, now time.Time, change *rowStateChangeTracker,
) bool {
	if row.Kind != "task" {
		return true
	}
	if mtime, err := t.changeTranscriptMtime(row); err == nil && !mtime.IsZero() {
		if now.Sub(mtime) < progressStallThreshold {
			return true
		}
	}
	return change.Changed(row.Key(), progressReading(row), now, progressStallThreshold)
}

// isLiveReason reports whether the tick's reason means the row has a live
// session, so the change check — not the hold reason — decides its state.
func isLiveReason(reason string) bool {
	return isNotAbsentReason(reason) || reason == reasonAlreadyLive
}

// stringSet indexes a list of row keys.
func stringSet(keys []string) map[string]bool {
	out := make(map[string]bool, len(keys))
	for _, key := range keys {
		out[key] = true
	}
	return out
}

// reasonByKey turns `key: reason` entries into a lookup.
func reasonByKey(entries []string) map[string]string {
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		key, reason, ok := strings.Cut(entry, ": ")
		if !ok {
			continue
		}
		out[key] = reason
	}
	return out
}

// inReason reports whether either bucket recorded reason for key.
func inReason(skipped, refused map[string]string, key, reason string) bool {
	return skipped[key] == reason || refused[key] == reason
}

// firstNonEmpty returns a when it is set, else b.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
)

// openWriteBackTimeout bounds one `vault-cli task set` invocation.
const openWriteBackTimeout = 30 * time.Second

// openCallerMode is chosen by the entry point and by nothing in a request.
type openCallerMode int

const (
	openModeRequest openCallerMode = iota
	openModeTick
)

// OpenExecutor opens rows through the open decision, one verdict per row in
// request order.
//
// The two methods ARE the caller modes, and nothing in a row selects one:
// OpenRequest serves POST /api/1.0/open and open_rows and runs the
// answer-path probe and pane activation; OpenTick serves the flagged reopen
// tick, which is the daemon rather than a session, so it runs no probe and
// focuses no pane (docs/open-endpoint.md § Decision order item 6,
// § Answer-path probe). Rows are validated by the caller (OpenSurface,
// prompt 4) before either is reached.
type OpenExecutor interface {
	OpenRequest(ctx context.Context, rows []OpenRow, callerSessionID string) []OpenVerdict
	OpenTick(ctx context.Context, rows []OpenRow) []OpenVerdict
}

// OpenExecutorDeps are the executor's collaborators. Every one is required
// in the daemon; a test supplies fakes.
type OpenExecutorDeps struct {
	Vaults VaultLister
	// OwnVault is the vault family this daemon serves. A row from another family
	// is refused `vault-mismatch` before any side effect, so a daemon cannot resume
	// a worker whose parks its own manager will never query. The zero value
	// disables the guard.
	OwnVault DaemonVault
	Registry SessionRegistry
	Panes    PaneJoiner
	RoleMap  RoleMapReader
	// Tabs activates a live pane on a request-mode jump.
	Tabs      TabClient
	TabOpener OpenTabOpener
	Headless  OpenHeadlessSpawner
	// Runner runs the vault-cli write-back.
	Runner CommandRunner
	// Park reads a subject's park state before any spawn or resume. A nil reader
	// leaves the guard off, which is only correct in a test that does not exercise
	// the park path; the daemon always wires one.
	Park ParkReader
	// Scripts runs the answer-path probe.
	Scripts          ScriptRunner
	AnswerPathScript string
	// Stall resolves the progress clock a resume must clear. It is the SAME
	// instance the row's vault family tick reads, so the reset is not undone by
	// the tick's next write. Nil is legal — a test that does not exercise the
	// clock gets no reset, and a daemon that cannot resolve its state dir keeps
	// the pre-existing behaviour rather than inventing a location.
	Stall StallClocksReader
	// Logf receives the per-row log line and every WARNING; nil means log.Printf.
	Logf func(format string, args ...any)
}

// StallClocksReader resolves the progress clock for a row's vault family.
type StallClocksReader interface {
	For(vaultName string) ProgressStallClock
}

// NewOpenExecutor creates the open executor.
func NewOpenExecutor(deps OpenExecutorDeps) OpenExecutor {
	return &openExecutor{
		deps:     deps,
		inFlight: map[string]struct{}{},
	}
}

type openExecutor struct {
	deps OpenExecutorDeps
	mu   sync.Mutex
	// inFlight is the per-daemon duplicate-open guard. It is in-memory only,
	// which is the accepted limitation docs/open-endpoint.md records.
	inFlight map[string]struct{}
}

// OpenRequest opens rows as a caller with a session.
func (e *openExecutor) OpenRequest(
	ctx context.Context,
	rows []OpenRow,
	callerSessionID string,
) []OpenVerdict {
	return e.openBatch(ctx, rows, openModeRequest, callerSessionID)
}

// OpenTick opens rows as the daemon's tick.
func (e *openExecutor) OpenTick(ctx context.Context, rows []OpenRow) []OpenVerdict {
	return e.openBatch(ctx, rows, openModeTick, "")
}

// openBatch lists the vaults once and opens each row in order. A client that
// disconnects stops the batch before the next row; a row already being opened
// finishes its side effects on a detached context.
func (e *openExecutor) openBatch(
	ctx context.Context,
	rows []OpenRow,
	mode openCallerMode,
	callerSessionID string,
) []OpenVerdict {
	verdicts := make([]OpenVerdict, 0, len(rows))
	vaults, err := e.listVaults(ctx)
	if err != nil {
		// An unreadable vault list is the same daemon-wide fault as an unreadable
		// vault root: every row would fail identically, so it is answered once.
		return e.refuseDaemon(ctx, rows, err)
	}
	// Probe the vault roots this batch actually touches, once, before any per-row
	// read. Without this, a daemon that cannot read its vault at all reports one
	// `row-unreadable` per row and the single fault is named nowhere. Scoped to the
	// batch rather than to every configured vault: an unrelated vault the daemon
	// cannot read must not refuse a batch whose own rows are readable, which is the
	// same over-broad refusal this change exists to remove, one level up.
	if err := ProbeVaults(ctx, batchVaults(vaults, rows)); err != nil {
		return e.refuseDaemon(ctx, rows, err)
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			break
		}
		sideCtx := context.WithoutCancel(ctx)
		verdicts = append(
			verdicts,
			e.openRow(ctx, sideCtx, vaults, row, mode, callerSessionID),
		)
	}
	return verdicts
}

// refuseDaemon refuses the whole batch with ONE verdict when the daemon cannot
// read its own vault.
//
// A vault-wide read failure is not a property of any row: every row would fail
// the same way. Returning one refusal per row is what made a single broken
// daemon read as N broken pages, with a diagnosis cost proportional to the row
// count. The response therefore carries exactly one verdict, and its message
// names the vault and the OS error. The log gets one line, not one per row.
func (e *openExecutor) refuseDaemon(
	_ context.Context,
	rows []OpenRow,
	err error,
) []OpenVerdict {
	verdict := OpenVerdict{Path: OpenPathNone}
	verdict.refuse(OpenRefusal{
		Reason:  OpenReasonDaemonUnreadable,
		Message: fmt.Sprintf("daemon cannot read its vault: %v", err),
	})
	e.logf("open: reason=%s rows=%d error=%v", OpenReasonDaemonUnreadable, len(rows), err)
	return []OpenVerdict{verdict}
}

// openRow decides and applies one row. Every return passes through finish, so
// exactly one log line is written per row, refusals included.
func (e *openExecutor) openRow(
	ctx context.Context,
	sideCtx context.Context,
	vaults []Vault,
	row OpenRow,
	mode openCallerMode,
	callerSessionID string,
) OpenVerdict {
	// A request-mode row with no calling session has no spawner to record, so
	// opening it would manufacture exactly the unadoptable gate the ownership
	// predicate refuses. Fail the row by name; the tick mode (the daemon) has no
	// caller by design and is unaffected.
	if mode == openModeRequest && callerSessionID == "" {
		verdict := newOpenVerdict(row)
		verdict.refuse(*newOpenRefusal(
			OpenReasonNoCallerSession,
			"no X-Claude-Code-Session-Id header, so this row has no calling session to record as its spawner",
		))
		return e.finish(verdict)
	}
	key := openRowKey(row)
	if !e.claim(key) {
		verdict := newOpenVerdict(row)
		verdict.refuse(OpenRefusal{
			Reason:  OpenReasonInFlight,
			Message: fmt.Sprintf("another open of %s is in progress in this daemon", key),
		})
		return e.finish(verdict)
	}
	defer e.release(key)

	vault, ok := openVaultByName(vaults, row.Vault)
	if !ok {
		verdict := newOpenVerdict(row)
		verdict.refuse(OpenRefusal{
			Reason:  OpenReasonRowUnreadable,
			Message: fmt.Sprintf("vault %q is not configured", row.Vault),
		})
		return e.finish(verdict)
	}

	// The vault-family guard runs before the page read and every side effect: a
	// daemon serves one vault family, so a row from another family must be refused
	// rather than resumed under a daemon whose manager never queries its parks.
	// It covers both the REST/MCP request path and the flagged reopen tick, which
	// share this executor.
	if err := RefuseForeignVault(ctx, e.deps.OwnVault, row.Vault, vault.Path); err != nil {
		verdict := newOpenVerdict(row)
		verdict.refuse(OpenRefusal{Reason: OpenReasonVaultMismatch, Message: err.Error()})
		return e.finish(verdict)
	}

	facts := e.openRowFacts(ctx, *vault, row)
	decision := DecideOpen(facts)
	return e.finish(
		e.applyOpenDecision(ctx, sideCtx, *vault, row, facts.Page, decision, mode, callerSessionID),
	)
}

// openRowFacts reads the page, the live registry and (lazily) the panes.
func (e *openExecutor) openRowFacts(
	ctx context.Context,
	vault Vault,
	row OpenRow,
) OpenRowFacts {
	page := readOpenPage(ctx, vault, row.Kind, row.Name)
	entries, liveErr := e.liveEntries(ctx)
	live, pids := openLiveFacts(entries)
	park, parkErr := e.park(ctx, row, page)
	return OpenRowFacts{
		Row:     row,
		Page:    page,
		Live:    live,
		LiveErr: liveErr,
		PaneFor: e.paneLookup(ctx, pids),
		Park:    park,
		ParkErr: parkErr,
	}
}

// park reads the subject's park state. A nil reader leaves the guard off; a
// reader error is carried into the facts so the decision fails closed.
func (e *openExecutor) park(
	ctx context.Context,
	row OpenRow,
	page OpenPage,
) (OpenPark, error) {
	if e.deps.Park == nil {
		return OpenPark{}, nil
	}
	return e.deps.Park.Park(ctx, row, page)
}

// liveEntries reads the registry's live set.
func (e *openExecutor) liveEntries(ctx context.Context) ([]RegistryEntry, error) {
	if e.deps.Registry == nil {
		return nil, nil
	}
	return e.deps.Registry.Live(ctx)
}

// openLiveFacts splits registry entries into the decision's shape and its pids.
func openLiveFacts(entries []RegistryEntry) ([]OpenLiveEntry, []int) {
	live := make([]OpenLiveEntry, 0, len(entries))
	pids := make([]int, 0, len(entries))
	for _, entry := range entries {
		live = append(live, OpenLiveEntry{
			PID:       entry.PID,
			SessionID: entry.SessionID,
			Name:      entry.Name,
		})
		pids = append(pids, entry.PID)
	}
	return live, pids
}

// paneLookup runs the pid → pane join once, on the first question the decision
// asks. An agent row never asks, so its batch pays no join at all.
func (e *openExecutor) paneLookup(ctx context.Context, pids []int) func(int) string {
	var once bool
	var panes map[int]string
	return func(pid int) string {
		if !once {
			once = true
			panes = e.joinPanes(ctx, pids)
		}
		return panes[pid]
	}
}

// joinPanes runs the join and degrades a failure to "no pane".
func (e *openExecutor) joinPanes(ctx context.Context, pids []int) map[int]string {
	if e.deps.Panes == nil {
		return map[int]string{}
	}
	panes, err := e.deps.Panes.PanesForPIDs(ctx, pids)
	if err != nil {
		e.logf("WARNING: open: pane join failed, live rows read as pane-less: %v", err)
		return map[int]string{}
	}
	return panes
}

// applyOpenDecision performs the side effect the decision selected, then records
// a `force` override on the verdict it actually returns.
//
// ⚠️ The override message is applied AFTER the branch switch, never before: a
// forced row that is then refused for an unrelated reason (answer-path, a
// spawn failure) must report THAT reason, not "forced over …". The override is
// still recorded — in the log line below — so nothing about it is lost.
func (e *openExecutor) applyOpenDecision(
	ctx context.Context,
	sideCtx context.Context,
	vault Vault,
	row OpenRow,
	page OpenPage,
	decision OpenDecision,
	mode openCallerMode,
	callerSessionID string,
) OpenVerdict {
	e.logParkOverride(row, decision.ParkOverride)
	verdict := e.applyOpenBranch(
		ctx, sideCtx, vault, row, page, decision, mode, callerSessionID,
	)
	if decision.ParkOverride != nil && verdict.Branch != OpenBranchRefused &&
		verdict.Message == "" {
		verdict.Message = parkOverrideMessage(*decision.ParkOverride)
	}
	return verdict
}

// applyOpenBranch performs the side effect the decision selected.
func (e *openExecutor) applyOpenBranch(
	ctx context.Context,
	sideCtx context.Context,
	vault Vault,
	row OpenRow,
	page OpenPage,
	decision OpenDecision,
	mode openCallerMode,
	callerSessionID string,
) OpenVerdict {
	switch decision.Verdict.Branch {
	case OpenBranchRefused, OpenBranchYours:
		return decision.Verdict
	case OpenBranchLive:
		e.writeBack(sideCtx, row, decision)
		return decision.Verdict
	case OpenBranchJump:
		return e.applyJump(sideCtx, row, decision, mode)
	case OpenBranchResume, OpenBranchCreate:
		return e.applySpawn(
			ctx, sideCtx, vault, row, page, decision, mode, callerSessionID,
		)
	}
	return decision.Verdict
}

// applyJump writes back and, in request mode only, focuses the live pane.
func (e *openExecutor) applyJump(
	sideCtx context.Context,
	row OpenRow,
	decision OpenDecision,
	mode openCallerMode,
) OpenVerdict {
	e.writeBack(sideCtx, row, decision)
	verdict := decision.Verdict
	if mode == openModeTick {
		return verdict
	}
	if e.deps.Tabs == nil {
		verdict.refuse(OpenRefusal{
			Reason:  OpenReasonSpawnRefused,
			Message: fmt.Sprintf("activate pane %s: no tab client is wired", verdict.PaneID),
		})
		return verdict
	}
	if err := e.deps.Tabs.Activate(sideCtx, verdict.PaneID); err != nil {
		verdict.refuse(OpenRefusal{
			Reason:  OpenReasonSpawnRefused,
			Message: fmt.Sprintf("activate pane %s: %v", verdict.PaneID, err),
		})
	}
	return verdict
}

// applySpawn routes a resume/create row to its headless or tab path.
func (e *openExecutor) applySpawn(
	ctx context.Context,
	sideCtx context.Context,
	vault Vault,
	row OpenRow,
	page OpenPage,
	decision OpenDecision,
	mode openCallerMode,
	callerSessionID string,
) OpenVerdict {
	var verdict OpenVerdict
	switch decision.Verdict.Path {
	case OpenPathHeadless:
		verdict = e.openHeadlessRow(ctx, sideCtx, row, decision, mode, callerSessionID)
	case OpenPathTab:
		verdict = e.openTabRow(
			ctx, sideCtx, vault, row, page, decision, mode, callerSessionID,
		)
	default:
		return decision.Verdict
	}
	e.resetResumedClock(row, decision, verdict)
	return verdict
}

// resetResumedClock clears the resumed row's progress clock.
//
// The open endpoint is a resume path outside the flagged tick. Before this, a
// row resumed here kept the `since` it already had, so the next tick judged it
// stalled on a window that predated the new turn and resumed it again — the row
// never left the `progress-stalled` set. The tick's own commitOpened/nudgeRow
// already reset; this is the same reset, on the third resume path, through the
// same clock instance.
//
// Only a RESUME that actually spawned is cleared. A create starts a session
// that has no clock, and a refused verdict spawned nothing — its SessionID still
// carries the id it WOULD have resumed, so the refusal is read from Branch, not
// from an empty id.
func (e *openExecutor) resetResumedClock(
	row OpenRow,
	decision OpenDecision,
	verdict OpenVerdict,
) {
	if e.deps.Stall == nil || decision.Resume == "" {
		return
	}
	if verdict.Branch == OpenBranchRefused {
		return
	}
	clock := e.deps.Stall.For(row.Vault)
	if clock == nil {
		return
	}
	// The stale window is keyed by the session that was resumed. A resume that
	// came back with a different session id clears both, so neither key can keep
	// an inherited clock.
	clock.Reset(decision.Resume)
	if verdict.SessionID != "" && verdict.SessionID != decision.Resume {
		clock.Reset(verdict.SessionID)
	}
}

// openHeadlessRow probes (request mode), writes back, then spawns headless.
func (e *openExecutor) openHeadlessRow(
	ctx context.Context,
	sideCtx context.Context,
	row OpenRow,
	decision OpenDecision,
	mode openCallerMode,
	callerSessionID string,
) OpenVerdict {
	verdict := decision.Verdict
	if mode == openModeRequest {
		if refusal := e.answerPathProbe(ctx, callerSessionID); refusal != nil {
			verdict.refuse(*refusal)
			return verdict
		}
	}
	e.writeBack(sideCtx, row, decision)
	if e.deps.Headless == nil {
		verdict.refuse(OpenRefusal{
			Reason:  OpenReasonSpawnRefused,
			Message: "open executor is not wired: no headless spawner",
		})
		return verdict
	}
	session, bind, err := e.deps.Headless.SpawnOpenHeadless(sideCtx, OpenHeadlessRequest{
		Vault:           row.Vault,
		Task:            row.Name,
		Resume:          decision.Resume,
		Prompt:          workCommand(row),
		Shipping:        decision.Shipping,
		OperatorNamed:   decision.OperatorNamed,
		CallerSessionID: callerSessionIDFor(mode, callerSessionID),
		ModeSource:      openModeSourceFor(mode),
	})
	if err != nil {
		verdict.refuse(OpenRefusal{Reason: OpenReasonSpawnRefused, Message: err.Error()})
		return verdict
	}
	verdict.SessionID = session.ID
	verdict.Bind = bind
	return verdict
}

// openTabRow reads the role map per row, resolves the window, writes back and
// opens the tab.
func (e *openExecutor) openTabRow(
	ctx context.Context,
	sideCtx context.Context,
	vault Vault,
	row OpenRow,
	page OpenPage,
	decision OpenDecision,
	mode openCallerMode,
	callerSessionID string,
) OpenVerdict {
	verdict := decision.Verdict
	if key, ok := rolePurposes[verdict.Role]; ok {
		verdict.WindowKey = key
	}
	entries, readErr := e.readRoleMap(ctx)
	window, refusal := ResolveOpenWindow(verdict.Role, row.Vault, entries, readErr)
	if refusal != nil {
		verdict.refuse(*refusal)
		return verdict
	}
	e.writeBack(sideCtx, row, decision)
	if e.deps.TabOpener == nil {
		verdict.refuse(OpenRefusal{
			Reason:  OpenReasonSpawnRefused,
			Message: "open executor is not wired: no tab opener",
		})
		return verdict
	}
	result, err := e.deps.TabOpener.Open(sideCtx, OpenTabRequest{
		Kind:             row.Kind,
		Role:             verdict.Role,
		Subject:          row.Name,
		PagePath:         page.Path,
		Vault:            vault,
		WindowID:         window.ID,
		Chip:             window.Chip,
		Resume:           decision.Resume,
		FirstStep:        row.FirstStep,
		TaskStatus:       page.Fields["status"],
		OperatorNamed:    decision.OperatorNamed,
		SpawnerSessionID: callerSessionIDFor(mode, callerSessionID),
		ModeSource:       openModeSourceFor(mode),
	})
	if err != nil {
		verdict.refuse(OpenRefusal{Reason: OpenReasonSpawnRefused, Message: err.Error()})
		return verdict
	}
	windowID := window.ID
	verdict.WindowID = &windowID
	verdict.SessionID = result.SessionID
	verdict.PaneID = result.PaneID
	// The opener's note is a convenience, not a record: a forced open already
	// carries the park override in Message, and overwriting it would erase the
	// only evidence that a park was overridden.
	if verdict.Message == "" {
		verdict.Message = result.Note
	}
	// The tab opener binds a goal manager's page itself, before its start
	// commands run, so a start command that never lands cannot cost the stamp.
	verdict.Bind = result.Bind
	return verdict
}

// readRoleMap reads the role map for one row. It is never cached.
func (e *openExecutor) readRoleMap(ctx context.Context) (map[string]RoleMapEntry, error) {
	if e.deps.RoleMap == nil {
		return nil, errors.Errorf(ctx, "no role map reader is wired")
	}
	return e.deps.RoleMap.Read(ctx)
}

// answerPathProbe runs the probe that gates every request-mode headless spawn.
func (e *openExecutor) answerPathProbe(
	ctx context.Context,
	callerSessionID string,
) *OpenRefusal {
	if callerSessionID == "" {
		return newOpenRefusal(
			OpenReasonAnswerPath,
			"no X-Claude-Code-Session-Id header, so the answer-path probe has no session to check",
		)
	}
	if e.deps.Scripts == nil {
		return newOpenRefusal(OpenReasonAnswerPath, "the answer-path probe is not wired")
	}
	result, err := e.deps.Scripts.RunScript(
		ctx, openPython, e.deps.AnswerPathScript, "--session-id", callerSessionID,
	)
	if err != nil {
		return newOpenRefusal(OpenReasonAnswerPath, err.Error())
	}
	if result.ExitCode == 0 {
		return nil
	}
	message := strings.TrimSpace(result.Stdout)
	if message == "" {
		message = strings.TrimSpace(result.Stderr)
	}
	if message == "" {
		message = fmt.Sprintf("answer-path-check.py exited %d", result.ExitCode)
	}
	return newOpenRefusal(OpenReasonAnswerPath, message)
}

// writeBack writes a defaulted or normalised task value. A failure is a
// WARNING and never changes the verdict.
func (e *openExecutor) writeBack(ctx context.Context, row OpenRow, decision OpenDecision) {
	if row.Kind != OpenKindTask || e.deps.Runner == nil {
		return
	}
	e.writeBackField(ctx, row, "role", decision.WriteRole)
	e.writeBackField(ctx, row, "mode", decision.WriteMode)
}

// writeBackField runs one `vault-cli task set` as an argv, never a shell.
func (e *openExecutor) writeBackField(
	ctx context.Context,
	row OpenRow,
	field string,
	value string,
) {
	if value == "" {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, openWriteBackTimeout)
	defer cancel()
	_, err := e.deps.Runner.Run(
		writeCtx, "vault-cli", "--vault", row.Vault, "task", "set", row.Name, field, value,
	)
	if err != nil {
		e.logf(
			"WARNING: open: write-back %s=%s for %s/%s failed: %v",
			field, value, row.Vault, row.Name, err,
		)
	}
}

// finish logs the row's one line and returns the verdict.
func (e *openExecutor) finish(verdict OpenVerdict) OpenVerdict {
	e.logf("%s", FormatOpenLogLine(verdict))
	return verdict
}

// parkOverrideMessage is the verdict message a successful `force` open carries.
func parkOverrideMessage(park OpenPark) string {
	return fmt.Sprintf("forced over %s %s", park.Marker, park.Instant)
}

// logParkOverride records a `force` open's override in one log line, so an open
// that ignored a park is never silent — even when the row is then refused for
// an unrelated reason and its verdict message carries that refusal instead.
func (e *openExecutor) logParkOverride(row OpenRow, override *OpenPark) {
	if override == nil {
		return
	}
	e.logf("open forced over %q %q row=%q", override.Marker, override.Instant, openRowKey(row))
}

// logf writes through the injected logger, or log.Printf when none is given.
func (e *openExecutor) logf(format string, args ...any) {
	if e.deps.Logf != nil {
		e.deps.Logf(format, args...)
		return
	}
	//nolint:gosec // G706: callers pass a constant format and %q for any file-derived value; gosec's taint analysis flags the sink regardless of the verb (same reasoning as roster_mcp.go's RecordAnswerReach log).
	log.Printf(format, args...)
}

// listVaults reads the configured vaults once per batch.
func (e *openExecutor) listVaults(ctx context.Context) ([]Vault, error) {
	if e.deps.Vaults == nil {
		return nil, errors.Errorf(ctx, "no vault lister is wired")
	}
	return e.deps.Vaults.List(ctx)
}

// openVaultByName resolves the row's vault from the batch's list.
func openVaultByName(vaults []Vault, name string) (*Vault, bool) {
	for i := range vaults {
		if vaults[i].Name == name {
			return &vaults[i], true
		}
	}
	return nil, false
}

// batchVaults returns the configured vaults this batch's rows name, in first-seen
// order and without duplicates.
//
// A row naming a vault that is not configured contributes nothing here: that row
// gets its own verdict, and probing a vault that does not exist would refuse a
// batch that never touches it.
func batchVaults(vaults []Vault, rows []OpenRow) []Vault {
	seen := make(map[string]struct{}, len(rows))
	out := make([]Vault, 0, len(rows))
	for _, row := range rows {
		if _, ok := seen[row.Vault]; ok {
			continue
		}
		seen[row.Vault] = struct{}{}
		if vault, ok := openVaultByName(vaults, row.Vault); ok {
			out = append(out, *vault)
		}
	}
	return out
}

// newOpenVerdict is the verdict a row carries before any fact is read.
func newOpenVerdict(row OpenRow) OpenVerdict {
	return OpenVerdict{
		Kind:  row.Kind,
		Vault: row.Vault,
		Name:  row.Name,
		Path:  OpenPathNone,
	}
}

// openRowKey is the in-flight guard's identity for a row.
func openRowKey(row OpenRow) string {
	return row.Vault + "/" + row.Kind + "/" + row.Name
}

// workCommand is the opening turn an agent row receives.
func workCommand(row OpenRow) string {
	command := fmt.Sprintf(`/vault-cli:work-on-task "%s"`, row.Name)
	if row.FirstStep == "" {
		return command
	}
	return row.FirstStep + "\n\n" + command
}

// callerSessionIDFor gives the tick mode no caller: the tick is the daemon.
func callerSessionIDFor(mode openCallerMode, callerSessionID string) string {
	if mode == openModeRequest {
		return callerSessionID
	}
	return ""
}

// openModeSourceFor is the ledger's `mode_source` for a spawn the executor makes
// in this caller mode: `flagged-tick` for the daemon's tick, `open` for a request.
//
// ⚠️ Without it every tick spawn was filed `open`, because `SpawnOpenHeadless`
// hardcoded that constant. The bucket then mixed the manager's `/supervisor:open`
// with the daemon's reopen, and the tick's empty-spawner rows read as a defect in
// the request path. Measured 2026-11-26.
func openModeSourceFor(mode openCallerMode) string {
	if mode == openModeTick {
		return modeSourceFlaggedTick
	}
	return OpenModeSource
}

// claim takes the row's in-flight key, or reports that another open holds it.
func (e *openExecutor) claim(key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.inFlight[key]; ok {
		return false
	}
	e.inFlight[key] = struct{}{}
	return true
}

// release frees the row's in-flight key.
func (e *openExecutor) release(key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.inFlight, key)
}

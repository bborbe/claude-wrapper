// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bborbe/errors"
)

// ToolRestartSession is the roster face's restart verb.
//
// It replaces `scripts/restart-worker.py`: kill one session's pid and resume the
// same session id, in the mode it had or in the one the caller names. It lives
// here rather than in the plugin because the ledger write, the caps and the
// guards are the wrapper's, and a shell path that writes none of them cannot be
// counted.
const ToolRestartSession ToolName = "restart_session"

// The values `mode` accepts on restart_session.
const (
	// RestartModeCarried keeps the session's recorded mode (the default).
	RestartModeCarried = "carried"
	// RestartModeHeadless resumes the session as a headless child.
	RestartModeHeadless = "headless"
	// RestartModeInteractive resumes the session as a tab.
	RestartModeInteractive = "interactive"
)

// Restart refusal tokens, ported from `scripts/restart-worker.py`.
//
// Each is the first word of the refusal's message, so a caller can branch on it
// without parsing prose. `headless-target` is deliberately absent: this verb
// restarts a headless session, which is the capability the old refusal stood in
// for.
const (
	RestartRefusalUnknownSessionID = "unknown-session-id"
	RestartRefusalAmbiguousPID     = "ambiguous-pid"
	RestartRefusalBusyTarget       = "busy-target"
	RestartRefusalHeldSession      = "held-session"
	RestartRefusalRoleUndetermined = "role-undetermined"
	RestartRefusalStaleLoadPath    = "stale-load-path"
	RestartRefusalKillNotConfirmed = "kill-not-confirmed"
	// RestartRefusalOverrideNotPermitted refuses a mode override from a caller
	// that is neither the operator's own route nor a manager/human session.
	RestartRefusalOverrideNotPermitted = "override-not-permitted"
	// RestartRefusalNotAbsent refuses an absent resume of a session the registry
	// still names — it has a process, so the live path applies.
	RestartRefusalNotAbsent = "not-absent"
)

// The two mode_source values a restart row carries, so a reader can tell a mode
// the session already had from one the operator overrode.
const (
	RestartModeSourceCarried  = "carried"
	RestartModeSourceOverride = "override"
)

// restartKillTimeout bounds the wait for a SIGTERMed pid to disappear.
const restartKillTimeout = 10 * time.Second

// restartSessionArgs is every argument restart_session accepts.
type restartSessionArgs struct {
	SessionID string `json:"session_id"`
	// Mode is carried (default), headless or interactive. headless/interactive
	// OVERRIDE Rule 2 deliberately: an explicit operator restart may pull a
	// headless worker into a tab, or the reverse, and the ledger records the
	// override so the census stays honest about it.
	Mode   string `json:"mode"`
	Prompt string `json:"prompt"`
	Reason string `json:"reason"`
	// AllowBusyLapse lifts busy-target for the one caller that resumes a session
	// mid-turn by design. It lifts nothing else.
	AllowBusyLapse bool `json:"allow_busy_lapse"`
	// OperatorNamed is the caller's assertion that the operator named this task by
	// hand — the exemption that lets a restart open between the soft and hard caps.
	OperatorNamed bool `json:"operator_named"`
	// Absent resumes a session that has NO live process: no registry entry, no pid
	// to kill. The ledger row supplies its role, cwd and label. This is the
	// fleet-keeper's `--absent` path, which the kill+resume verb cannot otherwise
	// serve. ⚠️ It is verified against the registry: a session the registry still
	// names is refused `not-absent`, so the flag cannot bypass busy-target or the
	// hold.
	Absent bool `json:"absent"`
}

// restartSession restarts one existing session id.
//
// The order is the Python script's: resolve the target, run every refusal before
// the first side effect, kill, then resume. The resume itself goes through
// startHeadless (which files the ledger row, enforces the caps and writes
// resumed_from) or the tab spawner (which files its own row), so neither a
// second kill mechanism nor a second ledger writer exists here.
func (s *RosterToolServer) restartSession(
	ctx context.Context,
	args json.RawMessage,
	callerSessionID string,
) (string, error) {
	var body restartSessionArgs
	if err := json.Unmarshal(args, &body); err != nil {
		return "", errors.Wrapf(ctx, err, "decode arguments failed")
	}
	sessionID := strings.TrimSpace(body.SessionID)
	if sessionID == "" {
		return "", errors.Errorf(ctx, "session_id is required")
	}
	if !body.Absent && s.Registry == nil {
		return "", errors.Errorf(ctx, "restart_session is not wired: this daemon has no session registry")
	}
	plan, err := s.restartPlanFor(ctx, body, sessionID, callerSessionID)
	if err != nil {
		return "", err
	}
	// Every resume precondition runs BEFORE the kill: a refused resume must never
	// leave the target dead. The headless preflight also reserves the start slot,
	// and startHeadless skips its own run because PreflightDone is set.
	if err := s.restartPreflight(ctx, body, plan, sessionID, callerSessionID); err != nil {
		return "", err
	}
	// An absent session has no process to kill; every other target is killed here.
	if !body.Absent {
		if err := s.killRestartTarget(ctx, plan.entry.PID); err != nil {
			return "", err
		}
	}
	if plan.mode == SpawnModeInteractive {
		return s.resumeTabRestart(ctx, body, sessionID, plan, callerSessionID)
	}
	return s.resumeHeadlessRestart(ctx, body, sessionID, plan, callerSessionID)
}

// restartPlan is everything the refusals resolved, before any side effect.
type restartPlan struct {
	entry      RegistryEntry
	row        *LedgerRow
	role       string
	label      string
	cwd        string
	mode       string
	modeSource string
	prompt     string
}

// planRestart runs every refusal before the first side effect and returns the
// resolved target.
func (s *RosterToolServer) planRestart(
	ctx context.Context,
	body restartSessionArgs,
	sessionID string,
	callerSessionID string,
) (restartPlan, error) {
	entries, err := s.Registry.Entries(ctx)
	if err != nil {
		return restartPlan{}, errors.Wrapf(ctx, err, "read the session registry failed")
	}
	entry, refusal := resolveRestartTarget(sessionID, entries)
	if refusal != "" {
		return restartPlan{}, restartRefusal(
			ctx, refusal, sessionID, "the session registry does not resolve the id",
		)
	}
	if entry.Status != "idle" && !body.AllowBusyLapse {
		return restartPlan{}, restartRefusal(
			ctx, RestartRefusalBusyTarget, sessionID,
			"the target is mid-turn (status "+entry.Status+"); a mid-turn kill loses the in-flight work",
		)
	}
	if refusal, holdErr := s.restartHoldRefusal(ctx, sessionID); holdErr != nil {
		return restartPlan{}, holdErr
	} else if refusal != "" {
		return restartPlan{}, restartRefusal(
			ctx, refusal, sessionID, "the session is held, and only the operator releases a hold",
		)
	}
	row, err := s.restartLedgerRow(ctx, sessionID)
	if err != nil {
		return restartPlan{}, err
	}
	role, label, cwd := restartRowFields(entry, row)
	if row == nil {
		return restartPlan{}, restartRefusal(
			ctx, RestartRefusalRoleUndetermined, sessionID,
			"no spawn-ledger row could be read, so the session's role is unknown; fail closed "+
				"rather than guess worker or manager",
		)
	}
	// ⚠️ An EMPTY role is the spawn default — an ordinary worker — so it defaults to
	// agent. Only the ledger's own record is consulted; a caller-named role would let
	// an agent mint a manager, which is the defect the absent path already refuses.
	if role == "" {
		role = RoleAgent
	}
	mode, modeSource, err := resolveRestartMode(ctx, body.Mode, restartRowMode(row), role)
	if err != nil {
		return restartPlan{}, err
	}
	// A mode OVERRIDE is an operator act. The MCP face is reachable by any local
	// session, so the override is gated on the CALLER: the operator's own route
	// (no session header) or a manager/human session. A carried restart keeps the
	// recorded mode and needs no gate — it cannot change what the session is.
	if modeSource == RestartModeSourceOverride && !s.callerMayOverride(ctx, callerSessionID) {
		return restartPlan{}, restartRefusal(
			ctx, RestartRefusalOverrideNotPermitted, sessionID,
			"a mode override is an operator act: the caller is neither the operator's route "+
				"nor a manager/human session",
		)
	}
	// A mode override is a genuine difference even when nothing on disk changed: the
	// session comes back as a headless child instead of a tab (or the reverse), so the
	// stale-load-path guard — which asks "would a restart reload identical code and buy
	// nothing?" — does not apply. A CARRIED restart keeps the mode, so for it the guard
	// still stands: nothing new to load, nothing to do.
	if modeSource != RestartModeSourceOverride && s.restartLoadPathStale(ctx, row, cwd) {
		return restartPlan{}, restartRefusal(
			ctx, RestartRefusalStaleLoadPath, sessionID,
			"nothing would load differently: no load-path copy, MCP config or launcher script is newer "+
				"than the session's own start, so restarting it buys nothing",
		)
	}
	plan := restartPlan{
		entry: entry, row: row, role: role, label: label, cwd: cwd,
		mode: mode, modeSource: modeSource,
	}
	plan.prompt = s.restartPrompt(ctx, body, plan)
	if mode == SpawnModeHeadless && plan.prompt == "" {
		return restartPlan{}, errors.Errorf(
			ctx,
			"restart_session of a headless session requires `prompt` — a headless resume carries no "+
				"opening turn, so the child would close one empty turn and be reaped without doing any work",
		)
	}
	return plan, nil
}

// restartPlanFor dispatches to the live or the absent planner.
func (s *RosterToolServer) restartPlanFor(
	ctx context.Context,
	body restartSessionArgs,
	sessionID string,
	callerSessionID string,
) (restartPlan, error) {
	if body.Absent {
		return s.planAbsentRestart(ctx, body, sessionID, callerSessionID)
	}
	return s.planRestart(ctx, body, sessionID, callerSessionID)
}

// planAbsentRestart plans a resume of a session with NO live process.
//
// There is no registry entry and no pid: the spawn ledger's row supplies the
// role, cwd and label, and the caller supplies the opening turn. This is the
// fleet-keeper's `--absent` path, which the kill+resume verb cannot serve.
func (s *RosterToolServer) planAbsentRestart(
	ctx context.Context,
	body restartSessionArgs,
	sessionID string,
	callerSessionID string,
) (restartPlan, error) {
	// ⚠️ Absence is VERIFIED, never trusted: a session the registry still names has
	// a process, so the absent path would bypass busy-target and the kill-confirmation.
	// The registry is the same authority the live path uses. The hold is NOT implied by
	// absence — a held session can have exited and left no registry entry — so it is
	// checked separately below rather than assumed.
	if s.Registry != nil {
		entries, err := s.Registry.Entries(ctx)
		if err != nil {
			return restartPlan{}, errors.Wrapf(ctx, err, "read the session registry failed")
		}
		for _, entry := range entries {
			if entry.SessionID == sessionID {
				return restartPlan{}, restartRefusal(
					ctx, RestartRefusalNotAbsent, sessionID,
					"the registry still names the session, so it is not absent — use a live "+
						"restart, which kills the pid and checks busy/hold first",
				)
			}
		}
	}
	// ⚠️ The hold applies to THIS path too: absence proves there is no live process,
	// not that the session is unheld. A held session that has exited leaves no registry
	// entry, so without this check `absent: true` would resume exactly the session the
	// operator's hold exists to keep down — the one bypass this path must not offer.
	if refusal, holdErr := s.restartHoldRefusal(ctx, sessionID); holdErr != nil {
		return restartPlan{}, holdErr
	} else if refusal != "" {
		return restartPlan{}, restartRefusal(
			ctx, refusal, sessionID, "the session is held, and only the operator releases a hold",
		)
	}
	row, err := s.restartLedgerRow(ctx, sessionID)
	if err != nil {
		return restartPlan{}, err
	}
	if row == nil {
		return restartPlan{}, restartRefusal(
			ctx, RestartRefusalUnknownSessionID, sessionID,
			"absent resume: the spawn ledger holds no row for the session, so its cwd and role "+
				"cannot be resolved",
		)
	}
	// The role is the LEDGER's, never the caller's: a caller-named role would let an
	// agent session mint a manager by asking for one.
	role := strings.TrimSpace(row.Role)
	// An empty role is the spawn default — an ordinary worker, never a caller's word.
	if role == "" {
		role = RoleAgent
	}
	cwd := strings.TrimSpace(row.Cwd)
	if cwd == "" {
		return restartPlan{}, errors.Errorf(
			ctx, "absent resume of %s: its ledger row carries no cwd, so the child has no working directory", sessionID,
		)
	}
	mode, modeSource, err := resolveRestartMode(ctx, body.Mode, strings.TrimSpace(row.Mode), role)
	if err != nil {
		return restartPlan{}, err
	}
	if modeSource == RestartModeSourceOverride && !s.callerMayOverride(ctx, callerSessionID) {
		return restartPlan{}, restartRefusal(
			ctx, RestartRefusalOverrideNotPermitted, sessionID,
			"a mode override is an operator act: the caller is neither the operator's route "+
				"nor a manager/human session",
		)
	}
	plan := restartPlan{
		row: row, role: role, label: strings.TrimSpace(row.Label), cwd: cwd,
		mode: mode, modeSource: modeSource,
	}
	plan.prompt = s.restartPrompt(ctx, body, plan)
	if plan.prompt == "" {
		return restartPlan{}, errors.Errorf(
			ctx,
			"absent resume of %s requires `prompt` — a resumed child carries no opening turn, so it "+
				"would close one empty turn and be reaped without doing any work",
			sessionID,
		)
	}
	return plan, nil
}

// restartPrompt returns the opening turn a resumed session works.
//
// The caller's prompt wins. Otherwise an agent session's own task supplies the
// work-on command — the wrapper can resolve it by session id, which is the join
// the caller would otherwise have to perform. A manager's prompt names its
// subject, which only the caller can resolve, so an empty caller prompt on a
// manager is refused by the headless check rather than guessed.
func (s *RosterToolServer) restartPrompt(
	ctx context.Context,
	body restartSessionArgs,
	plan restartPlan,
) string {
	if strings.TrimSpace(body.Prompt) != "" {
		return body.Prompt
	}
	if plan.role != RoleAgent || s.Vaults == nil {
		return ""
	}
	vaults, err := s.Vaults.List(ctx)
	if err != nil {
		return ""
	}
	ref := TaskBySessionID(ctx, vaults, body.SessionID)
	if ref == nil || strings.TrimSpace(ref.Title) == "" {
		return ""
	}
	return `/vault-cli:work-on-task "` + ref.Title + `"`
}

// restartPreflight runs every resume precondition BEFORE the kill, so a refused
// resume leaves the target alive.
func (s *RosterToolServer) restartPreflight(
	ctx context.Context,
	body restartSessionArgs,
	plan restartPlan,
	sessionID string,
	callerSessionID string,
) error {
	if plan.mode == SpawnModeInteractive {
		if s.Spawner == nil {
			return errors.Errorf(ctx, "restart_session cannot resume interactive: this daemon has no tab spawner")
		}
		if err := s.enforceCaps(ctx, spawnAgentArgs{
			OperatorNamed: body.OperatorNamed,
		}, SpawnModeInteractive); err != nil {
			return err
		}
		return s.refuseUnresolvableTabTarget(ctx, plan.cwd)
	}
	return s.headlessPreflight(ctx, spawnAgentArgs{
		Resume:             sessionID,
		Cwd:                plan.cwd,
		Label:              plan.label,
		Role:               plan.role,
		Prompt:             plan.prompt,
		OperatorNamed:      body.OperatorNamed,
		AllowRule2Override: true,
	}, callerSessionID, false)
}

// refuseUnresolvableTabTarget resolves the vault a tab restart would open in, so
// an unresolvable target refuses before the kill rather than after it.
func (s *RosterToolServer) refuseUnresolvableTabTarget(ctx context.Context, cwd string) error {
	if s.Vaults == nil {
		return nil
	}
	vaults, err := s.Vaults.List(ctx)
	if err != nil {
		return errors.Wrapf(ctx, err, "read the vault list failed")
	}
	serverCwd, _ := os.Getwd()
	if _, err := ResolveWorkerTarget(ctx, vaults, cwd, "", serverCwd); err != nil {
		return err
	}
	return nil
}

// callerMayOverride reports whether the caller may cross Rule 2 with a mode flag:
// the operator's own route (empty caller), or a manager/human session. An unknown
// caller, or an agent session, may not.
func (s *RosterToolServer) callerMayOverride(ctx context.Context, callerSessionID string) bool {
	if strings.TrimSpace(callerSessionID) == "" {
		return true
	}
	row, err := s.restartLedgerRow(ctx, callerSessionID)
	if err != nil || row == nil {
		return false
	}
	role := strings.TrimSpace(row.Role)
	return role == RoleManager || role == "human"
}

// restartRowFields reads the role, label and cwd a restart targets, preferring
// the spawn-ledger row over the registry entry.
func restartRowFields(entry RegistryEntry, row *LedgerRow) (string, string, string) {
	role, label := "", ""
	cwd := strings.TrimSpace(entry.Cwd)
	if row == nil {
		return role, label, cwd
	}
	role = strings.TrimSpace(row.Role)
	label = strings.TrimSpace(row.Label)
	if strings.TrimSpace(row.Cwd) != "" {
		cwd = row.Cwd
	}
	return role, label, cwd
}

// restartRowMode returns the recorded mode, or "" when no row carries one.
func restartRowMode(row *LedgerRow) string {
	if row == nil {
		return ""
	}
	return strings.TrimSpace(row.Mode)
}

// restartRefusal builds one refusal whose first word is the stable token.
//
// It wraps ErrRestartRefused, so the HTTP route answers 400 and the caller sees the
// token instead of a bare 500.
func restartRefusal(ctx context.Context, token, sessionID, detail string) error {
	return errors.Wrapf(ctx, ErrRestartRefused, "%s: session %s — %s", token, sessionID, detail)
}

// resolveRestartTarget picks the one registry entry for a session id.
//
// The refusal tokens are the Python script's: no entry is unknown-session-id,
// more than one is ambiguous-pid. A single entry is returned.
func resolveRestartTarget(
	sessionID string,
	entries []RegistryEntry,
) (RegistryEntry, string) {
	var matches []RegistryEntry
	for _, entry := range entries {
		if entry.SessionID == sessionID {
			matches = append(matches, entry)
		}
	}
	switch len(matches) {
	case 0:
		return RegistryEntry{}, RestartRefusalUnknownSessionID
	case 1:
		if matches[0].PID <= 0 {
			return RegistryEntry{}, RestartRefusalAmbiguousPID
		}
		return matches[0], ""
	default:
		return RegistryEntry{}, RestartRefusalAmbiguousPID
	}
}

// restartHoldRefusal reports the held-session token when the session is held or
// its heldness cannot be read.
func (s *RosterToolServer) restartHoldRefusal(
	ctx context.Context,
	sessionID string,
) (string, error) {
	if s.Hold == nil {
		return "", nil
	}
	state, err := s.Hold(ctx, sessionID)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "hold check %s failed", sessionID)
	}
	if state == HoldHeld || state == HoldUnknown {
		return RestartRefusalHeldSession, nil
	}
	return "", nil
}

// restartLedgerRow returns the spawn-ledger row for a session, or nil.
func (s *RosterToolServer) restartLedgerRow(
	ctx context.Context,
	sessionID string,
) (*LedgerRow, error) {
	if s.Ledger == nil {
		return nil, nil
	}
	rows, err := s.Ledger.Rows(ctx)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "read the spawn ledger failed")
	}
	for index := range rows {
		if rows[index].SessionID == sessionID {
			return &rows[index], nil
		}
	}
	return nil, nil
}

// resolveRestartMode turns the requested mode into the resolved mode and its
// ledger source.
//
// `carried` (and an empty mode) keeps the row's recorded mode, falling back to
// the role's Rule 2 mode when the row carries none. An explicit headless or
// interactive is an override: the ledger records `override`, never the policy
// mode, so a census can tell a tab Rule 2 would not have opened.
func resolveRestartMode(
	ctx context.Context,
	requested string,
	recorded string,
	role string,
) (string, string, error) {
	requested = strings.TrimSpace(requested)
	switch requested {
	case "", RestartModeCarried:
		if recorded == SpawnModeHeadless || recorded == SpawnModeInteractive {
			return recorded, RestartModeSourceCarried, nil
		}
		if role == RoleManager || role == "human" {
			return SpawnModeInteractive, RestartModeSourceCarried, nil
		}
		return SpawnModeHeadless, RestartModeSourceCarried, nil
	case RestartModeHeadless:
		return SpawnModeHeadless, RestartModeSourceOverride, nil
	case RestartModeInteractive:
		return SpawnModeInteractive, RestartModeSourceOverride, nil
	default:
		return "", "", errors.Errorf(
			ctx, "mode %q is not a restart mode — use carried, headless or interactive", requested,
		)
	}
}

// restartLoadPathStale reports whether nothing the session would load has
// changed since it started.
//
// It is the `stale-load-path` guard: a restart that would reload identical code
// buys nothing, so it is refused rather than performed. An unparseable start
// time returns false — the guard fails open only when it cannot prove the
// session is current, never on a guess.
//
// ⚠️ It is consulted for a CARRIED restart only. A mode override is skipped by the
// caller (planRestart) before this is called: the session comes back in a different
// mode, which is a genuine change even when every load-path candidate is older than
// the session's start — the "nothing would load differently" premise is false there.
func (s *RosterToolServer) restartLoadPathStale(
	ctx context.Context,
	row *LedgerRow,
	cwd string,
) bool {
	if row == nil {
		return false
	}
	started, err := time.Parse(time.RFC3339, strings.TrimSpace(row.SpawnedAt))
	if err != nil {
		return false
	}
	candidates := restartLoadPathCandidates(ctx, s, cwd)
	if len(candidates) == 0 {
		return false
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err != nil {
			continue
		}
		if info.ModTime().After(started) {
			return false
		}
	}
	return true
}

// restartLoadPathCandidates lists the files a resumed session would load.
//
// The plugin cache is the load path every supervisor session serves from, and
// the launcher script carries the model and MCP config the session started with.
// A candidate that cannot be resolved is skipped, which the caller treats as
// "cannot prove nothing changed" only when every candidate is missing.
func restartLoadPathCandidates(
	ctx context.Context,
	s *RosterToolServer,
	cwd string,
) []string {
	if s.LoadPathCandidates != nil {
		return s.LoadPathCandidates(ctx, cwd)
	}
	candidates := make([]string, 0, 2)
	if newest := restartPluginCacheCandidate(); newest != "" {
		candidates = append(candidates, newest)
	}
	if launcher := restartLauncherCandidate(ctx, s, cwd); launcher != "" {
		candidates = append(candidates, launcher)
	}
	return candidates
}

// restartPluginCacheCandidate returns the newest supervisor plugin version dir.
func restartPluginCacheCandidate() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	cacheRoot := filepath.Join(home, ".claude", "plugins", "cache", "claude-supervisor", "supervisor")
	return newestDir(cacheRoot)
}

// restartLauncherCandidate resolves the launcher script the session would load.
func restartLauncherCandidate(ctx context.Context, s *RosterToolServer, cwd string) string {
	if s.Vaults == nil {
		return ""
	}
	vaults, err := s.Vaults.List(ctx)
	if err != nil {
		return ""
	}
	serverCwd, _ := os.Getwd()
	target, err := ResolveWorkerTarget(ctx, vaults, cwd, "", serverCwd)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(target.Launcher)
}

// newestDir returns the newest entry of dir, or "" when it cannot be read.
func newestDir(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	newest := ""
	var newestTime time.Time
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if newest == "" || info.ModTime().After(newestTime) {
			newest = filepath.Join(dir, entry.Name())
			newestTime = info.ModTime()
		}
	}
	return newest
}

// killRestartTarget SIGTERMs the pid and waits for it to disappear.
//
// SIGTERM, not SIGKILL: the Python script's choice, and the reason its refusal
// list can say a mid-turn kill loses in-flight work. A pid that outlives the
// bound is reported rather than SIGKILLed — a process that ignored SIGTERM is a
// fact the caller must see.
func (s *RosterToolServer) killRestartTarget(ctx context.Context, pid int) error {
	kill := s.KillProcess
	if kill == nil {
		kill = func(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }
	}
	if err := kill(pid); err != nil {
		return errors.Wrapf(ctx, err, "kill pid %d failed", pid)
	}
	if s.waitPIDGone(ctx, pid, restartKillTimeout) {
		return nil
	}
	return restartRefusal(
		ctx, RestartRefusalKillNotConfirmed, "",
		"pid "+itoa(pid)+" did not exit within the bound after SIGTERM",
	)
}

// waitPIDGone polls until the pid is gone, or the timeout elapses.
//
// The clock is the daemon's injected one, never time.Now: the repo's time rule
// (and its test clock) owns every read of "now", including a poll's deadline.
func (s *RosterToolServer) waitPIDGone(
	ctx context.Context,
	pid int,
	timeout time.Duration,
) bool {
	now := s.currentDateTime()
	deadline := now.Now().Time().Add(timeout)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			return true
		}
		if now.Now().Time().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// itoa is strconv.Itoa without the import at every call site.
func itoa(value int) string {
	return strconv.Itoa(value)
}

// resumeHeadlessRestart resumes the killed session as an in-process headless
// child, reusing startHeadless so the ledger row, the caps and the terminal-task
// guard have one implementation.
func (s *RosterToolServer) resumeHeadlessRestart(
	ctx context.Context,
	body restartSessionArgs,
	sessionID string,
	plan restartPlan,
	callerSessionID string,
) (string, error) {
	session, mode, permissionSource, err := s.startHeadless(ctx, spawnAgentArgs{
		Resume:             sessionID,
		Cwd:                plan.cwd,
		Label:              plan.label,
		Role:               plan.role,
		Prompt:             plan.prompt,
		OperatorNamed:      body.OperatorNamed,
		AllowRule2Override: true,
		// The preflight already ran (before the kill), so the slot is reserved and
		// the guards are not re-run here.
		PreflightDone: true,
	}, callerSessionID, SpawnModeResolution{
		Mode:   SpawnModeHeadless,
		Source: plan.modeSource,
	}, false)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "resume headless failed")
	}
	return marshalJSON(ctx, map[string]any{
		"session_id":      session.ID,
		"resumed_from":    sessionID,
		"mode":            mode,
		"mode_source":     plan.modeSource,
		"permission_mode": permissionSource,
		"reason":          body.Reason,
		"state":           string(session.State),
	})
}

// resumeTabRestart resumes the killed session in a WezTerm tab.
//
// The tab spawner's Rule 2 refusal is lifted by AllowAgentTab, which ONLY this
// path sets: an explicit operator restart may pull an agent session into a tab,
// and the ledger records the override so the tab is visible as one Rule 2 would
// not have opened.
func (s *RosterToolServer) resumeTabRestart(
	ctx context.Context,
	body restartSessionArgs,
	sessionID string,
	plan restartPlan,
	callerSessionID string,
) (string, error) {
	// The spawner-nil and cap checks already ran in restartPreflight, before the
	// kill; re-checking the wiring here is a cheap guard, never a second cap slot.
	if s.Spawner == nil {
		return "", errors.Errorf(ctx, "restart_session cannot resume interactive: this daemon has no tab spawner")
	}
	result, err := s.Spawner.Spawn(ctx, TabSpawnRequest{
		Resume:           sessionID,
		Prompt:           plan.prompt,
		Label:            plan.label,
		Cwd:              plan.cwd,
		Role:             plan.role,
		SpawnerSessionID: callerSessionID,
		ModeSource:       plan.modeSource,
		AllowAgentTab:    true,
	})
	if err != nil {
		return "", errors.Wrapf(ctx, err, "resume tab failed")
	}
	return marshalJSON(ctx, map[string]any{
		"session_id":   result.SessionID,
		"resumed_from": sessionID,
		"mode":         SpawnModeInteractive,
		"mode_source":  plan.modeSource,
		"pane_id":      result.PaneID,
		"tab_name":     result.TabName,
		"reason":       body.Reason,
	})
}

// restartSessionToolDefinition describes restart_session to an MCP client.
func restartSessionToolDefinition() any {
	return toolDef(ToolRestartSession,
		"Restart ONE existing session id: kill its pid and resume the same conversation. "+
			"`mode` is `carried` (default), `headless` or `interactive`; headless/interactive "+
			"is an explicit OPERATOR OVERRIDE of Rule 2 (an agent may be pulled into a tab, or "+
			"the reverse) and the ledger records `mode_source: override`. A headless resume "+
			"requires `prompt` — the opening turn the resumed session works. Refusals carry a "+
			"stable token as their first word: unknown-session-id, ambiguous-pid, busy-target, "+
			"held-session, role-undetermined, stale-load-path. The resume writes a ledger row "+
			"with `resumed_from`, so the session is counted.",
		map[string]any{
			"session_id": stringProp("the session id to restart"),
			"mode": map[string]any{
				"type":        "string",
				"enum":        []string{RestartModeCarried, RestartModeHeadless, RestartModeInteractive},
				"description": "carried keeps the session's mode; headless/interactive override Rule 2 explicitly",
			},
			"prompt":           stringProp("the opening turn the resumed session works; required for headless"),
			"reason":           stringProp("why the restart was requested, recorded in the reply"),
			"allow_busy_lapse": boolProp("lift busy-target for the one caller that resumes mid-turn by design"),
			"operator_named":   boolProp("the operator named this task by hand — the soft-to-hard cap exemption"),
		},
		"session_id")
}

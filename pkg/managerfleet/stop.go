// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package managerfleet

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bborbe/errors"

	"github.com/bborbe/claude-wrapper/pkg"
)

// The results a stop can answer with, beside a refused close, which is
// `refused:` plus close-worker.py's own token.
const (
	// StopStopped is a page stopped with no session recorded: nothing live to close.
	StopStopped = "stopped"
	// StopClosed is a page stopped and its recorded session closed.
	StopClosed = "closed"
	// StopRefusedPageUnreadable is a page whose claude_session_id could not be
	// read. That read runs first and is the page-existence check, so nothing is
	// written: no marker, no flag change, no close.
	StopRefusedPageUnreadable = "refused:page-unreadable"
	// StopRefusedCloseUnrunnable is a close-worker.py that could not be run or did
	// not finish.
	StopRefusedCloseUnrunnable = "refused:close-worker-unrunnable"
	// StopRefusedGateHeld is a wrapper child parked on an unanswered permission or
	// question. It is close-worker.py's own `gate-held` token: closing discards a
	// question the operator never answered.
	StopRefusedGateHeld = "refused:gate-held"
	// StopRefusedBusyTarget is a wrapper child that is mid-turn. It is
	// close-worker.py's own `busy-target` token: a close loses the in-flight work.
	StopRefusedBusyTarget = "refused:busy-target"
	// StopRefusedLiveWorkers is a wrapper-child manager that still has live
	// workers. It is close-worker.py's own `live-workers` token: closing it leaves
	// them without an answer path for their permission gates.
	StopRefusedLiveWorkers = "refused:live-workers"
	// StopRefusedLivenessUnknown is a wrapper-child manager whose live workers
	// could not be counted. It is close-worker.py's own `liveness-unknown` token.
	StopRefusedLivenessUnknown = "refused:liveness-unknown"
)

// roleManager is the spawn role a goal or topic manager runs under.
const roleManager = "manager"

// StopJobName is the `job=` value of the one line every stop logs.
const StopJobName = "stop"

// maxStopLogDetail caps the detail a stop's log line carries.
const maxStopLogDetail = 200

// The step names a stop reports, in the order they run.
const (
	StopStepReadSession   = "read-session"
	StopStepMarker        = "stop-marker"
	StopStepTaskStanddown = "task-standdown"
	StopStepGoalStanddown = "goal-standdown"
	StopStepClearFlag     = "clear-flag"
	StopStepClose         = "close"
)

const (
	// StopTimeout bounds one whole stop once the slot is held. close-worker.py
	// alone is allowed CloseWorkerTimeout (3 min); around it sit three script
	// runs and two vault-cli calls. The bound is detached from the request, so a
	// client that disconnects cannot kill close-worker.py halfway.
	StopTimeout = 4 * time.Minute
	// MaxStopFieldBytes caps the vault and the name of one stop request.
	MaxStopFieldBytes = 512
)

// The claude-supervisor scripts a stop runs, by file name inside ScriptsDir.
const (
	stopMarkerScript    = "manager-liveness.py"
	taskStanddownScript = "task-standdown.py"
	goalStanddownScript = "goal-standdown.py"
	// standdownStopped is the stand-down scripts' one success verdict.
	standdownStopped = "stopped"
)

// StopStep is one step a stop ran and what it said.
type StopStep struct {
	Step   string `json:"step"`
	OK     bool   `json:"ok"`
	Output string `json:"output"`
}

// StopResult is the answer to one stop.
type StopResult struct {
	Vault     string `json:"vault"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	SessionID string `json:"session_id"`
	// Result is `stopped`, `closed` or a `refused:` token.
	Result string `json:"result"`
	// Detail says more where the token alone does not.
	Detail string     `json:"detail"`
	Steps  []StopStep `json:"steps"`
}

// Stopper serves the operator's Stop click on one task, goal or topic page.
//
// It does what `/supervisor:stop <name>` does by name — the stand-down marker,
// plus the page stamp for a task or goal — then clears the page's own flag, reads
// the page's recorded session and closes it behind close-worker.py's guards. There
// is no owner check: the click is the operator's own act.
//
// Every step is idempotent, so a second call re-writes the markers harmlessly and
// retries the close; that is how a Close button retries a refused close.
//
// One drive, one park or one stop runs at a time: the stop takes the Driver's
// slot, as Parker.Park does, so it never closes a session a drive is typing into
// or a park is closing.
type Stopper struct {
	// Driver is the daemon's drive; the stop takes its slot.
	Driver *Driver
	// Scripts runs the claude-supervisor marker and stand-down scripts.
	Scripts pkg.ScriptRunner
	// Python is the interpreter the scripts run under.
	Python string
	// ScriptsDir is claude-supervisor's scripts directory: the one close-worker.py
	// sits in.
	ScriptsDir string
	// VaultCLI runs vault-cli for the flag write and the session read.
	VaultCLI pkg.CommandRunner
	// Closer closes the page's recorded session when it is not one of this
	// daemon's own children.
	Closer SessionCloser
	// Children is this daemon's own child table. A recorded session it holds is
	// closed here, behind the same guards close-worker.py applies, because
	// close-worker.py reads only the supervisor registry and refuses every
	// wrapper-spawned headless child `unknown-session-id`. Nil sends every close to
	// Closer.
	Children OwnChildren
	// Registry answers whether a live process still carries a session id. A child
	// record that reads exited is NOT proof the session is gone: a session resumed
	// as an interactive tab keeps the old headless child record while the harness
	// registry lists the tab with a live pid. When the registry lists the id live
	// the close falls through to Closer (close-worker.py), which resolves the pid
	// and closes it. Nil trusts the child record alone, which is the pre-fix
	// behaviour.
	Registry pkg.SessionRegistry
	// LiveWorkers lists the live sessions a manager spawned (the spawn ledger's
	// edge against the liveness verdicts). It is read before a wrapper-child
	// manager is stopped, as close-worker.py's `live-workers` guard does. Nil skips
	// the check.
	LiveWorkers func(ctx context.Context, managerID string) ([]string, error)
	// Logf writes the stop's one log line. Nil means log.Printf.
	Logf func(line string)
}

// OwnChildren is what a stop needs from the daemon's child table:
// pkg.Supervisor satisfies it.
type OwnChildren interface {
	// Get returns the child's current view; an id the table does not hold wraps
	// pkg.ErrSessionNotFound.
	Get(ctx context.Context, id string) (*pkg.Session, error)
	// Stop kills the child; an already-exited child wraps pkg.ErrSessionExited.
	Stop(ctx context.Context, id string) error
}

// stopRequest is the body of one stop.
type stopRequest struct {
	Vault string `json:"vault"`
	Kind  string `json:"kind"`
	Name  string `json:"name"`
}

// Serve decodes a `{"vault": "…", "kind": "task|goal|topic", "name": "…"}`
// request, stops that page and returns the result as JSON. A body that is not
// that request wraps pkg.ErrInvalidStopRequest, before anything is written.
func (s *Stopper) Serve(ctx context.Context, body []byte) ([]byte, error) {
	var request stopRequest
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, errors.Wrapf(ctx, pkg.ErrInvalidStopRequest,
			"body is not a JSON stop request: %v", err)
	}
	request.Vault = strings.TrimSpace(request.Vault)
	request.Kind = strings.TrimSpace(request.Kind)
	request.Name = strings.TrimSpace(request.Name)
	if err := validateStopRequest(ctx, request); err != nil {
		return nil, errors.Wrapf(ctx, err, "validate stop request")
	}
	result, err := s.Stop(ctx, request.Vault, request.Kind, request.Name)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "stop %s %q", request.Kind, request.Name)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "marshal stop result")
	}
	return encoded, nil
}

// validateStopRequest refuses a request that names no page, an unknown kind, a
// value that could be read as a flag or split a line, or a vault or name longer
// than MaxStopFieldBytes.
func validateStopRequest(ctx context.Context, request stopRequest) error {
	switch request.Kind {
	case "task", "goal", "topic":
	default:
		return errors.Wrapf(ctx, pkg.ErrInvalidStopRequest,
			"kind %q is not task, goal or topic", request.Kind)
	}
	if request.Vault == "" || strings.HasPrefix(request.Vault, "-") ||
		strings.ContainsAny(request.Vault, "\r\n\x00") {
		return errors.Wrapf(ctx, pkg.ErrInvalidStopRequest, "vault %q is empty or unsafe",
			request.Vault)
	}
	if request.Name == "" || strings.ContainsAny(request.Name, "\r\n\x00") {
		return errors.Wrapf(ctx, pkg.ErrInvalidStopRequest, "name %q is empty or unsafe",
			request.Name)
	}
	if len(request.Vault) > MaxStopFieldBytes {
		return errors.Wrapf(ctx, pkg.ErrInvalidStopRequest, "vault is %d bytes, over %d",
			len(request.Vault), MaxStopFieldBytes)
	}
	if len(request.Name) > MaxStopFieldBytes {
		return errors.Wrapf(ctx, pkg.ErrInvalidStopRequest, "name is %d bytes, over %d",
			len(request.Name), MaxStopFieldBytes)
	}
	return nil
}

// Stop stops one page and says what happened.
//
// It waits for the Driver's slot as Parker.Park does; a request whose context
// ends while it is queued gets an error and nothing is written. That, and a
// Stopper with no Driver, are the only errors: once the slot is held every
// failure is a step that reports it.
//
// With the slot held the whole stop runs under StopTimeout, detached from the
// request's cancellation, so a client that disconnects cannot stop it between
// the markers and the close.
func (s *Stopper) Stop(ctx context.Context, vault, kind, name string) (StopResult, error) {
	if s.Driver == nil {
		return StopResult{}, errors.Errorf(ctx, "stop has no driver slot configured")
	}
	if err := s.Driver.acquire(ctx); err != nil {
		s.logf(stopLogLine(StopResult{Vault: vault, Kind: kind, Name: name, Result: "error"},
			"queue", err.Error()))
		return StopResult{}, errors.Wrapf(ctx, err, "queue stop of %s %q", kind, name)
	}
	defer s.Driver.release()
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), StopTimeout)
	defer cancel()
	result := s.stop(bounded, vault, kind, name)
	step, detail := firstFailedStep(result)
	s.logf(stopLogLine(result, step, detail))
	return result, nil
}

// firstFailedStep names the first step that failed and its output, or `-` and
// the result's detail when every step passed.
func firstFailedStep(result StopResult) (string, string) {
	for _, step := range result.Steps {
		if !step.OK {
			return step.Step, step.Output
		}
	}
	return "-", result.Detail
}

// stopLogLine renders the one line a stop logs:
//
//	job=stop action=stop vault=<v> kind=<k> name="<n>" session=<sid or -> result=<r> failed_step=<step or -> detail="<first 200 chars>"
//
// The name and detail are quoted, so a title with spaces or an output with line
// breaks stays one parseable line.
func stopLogLine(result StopResult, failedStep, detail string) string {
	session := result.SessionID
	if session == "" {
		session = "-"
	}
	return pkg.JobLine(StopJobName, "stop",
		"vault", result.Vault,
		"kind", result.Kind,
		"name", strconv.Quote(result.Name),
		"session", session,
		"result", result.Result,
		"failed_step", failedStep,
		"detail", strconv.Quote(truncateRunes(detail, maxStopLogDetail)),
	)
}

// truncateRunes keeps the first n runes of s.
func truncateRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

// logf writes one rendered line. Nil Logf means log.Printf.
func (s *Stopper) logf(line string) {
	if s.Logf != nil {
		s.Logf(line)
		return
	}
	log.Printf("%s", line)
}

// stop is Stop with the slot held and the bound applied.
func (s *Stopper) stop(ctx context.Context, vault, kind, name string) StopResult {
	result := StopResult{Vault: vault, Kind: kind, Name: name, Steps: []StopStep{}}

	// 1. The page's recorded session. It runs first because it is the
	// page-existence check: a page that cannot be read gets nothing written.
	read := s.runVaultCLI(ctx, StopStepReadSession,
		"--vault", vault, kind, "get", "--", name, "claude_session_id")
	result.Steps = append(result.Steps, read)
	if !read.OK {
		result.Result = StopRefusedPageUnreadable
		result.Detail = read.Output
		return result
	}
	result.SessionID = read.Output

	// 2. The stand-down markers. A `--key=value` argv keeps a name that begins
	// with a dash a value.
	result.Steps = append(result.Steps, s.runScript(ctx, StopStepMarker, stopMarkerScript,
		"--stop", "--subject="+name, "--branch="+kind))
	switch kind {
	case "task":
		result.Steps = append(result.Steps, s.runStanddown(ctx, StopStepTaskStanddown,
			taskStanddownScript, "--subject="+name, "--vault="+vault))
	case "goal":
		result.Steps = append(result.Steps, s.runStanddown(ctx, StopStepGoalStanddown,
			goalStanddownScript, "--subject="+name, "--vault="+vault))
	}

	// 3. The page's own flag. `--by` is accepted for task and goal only.
	flagArgs := []string{"--vault", vault, kind, "set"}
	if kind != "topic" {
		flagArgs = append(flagArgs, "--by", "operator")
	}
	flagArgs = append(flagArgs, "--", name, "flag", "false")
	result.Steps = append(result.Steps, s.runVaultCLI(ctx, StopStepClearFlag, flagArgs...))

	if result.SessionID == "" {
		result.Result = StopStopped
		result.Detail = "no claude_session_id recorded: nothing live to close"
		return result
	}

	// 4. The close: this daemon's own child here, anything else behind
	// close-worker.py's own guards.
	result.Result, result.Detail = s.close(ctx, kind, result.SessionID)
	result.Steps = append(result.Steps, StopStep{
		Step:   StopStepClose,
		OK:     result.Result == StopClosed,
		Output: result.Detail,
	})
	return result
}

// close closes the session and maps the answer onto a result token and detail.
// A session in this daemon's own child table is closed here; any other goes to
// close-worker.py.
func (s *Stopper) close(ctx context.Context, kind, sessionID string) (string, string) {
	if result, detail, handled := s.closeOwnChild(ctx, kind, sessionID); handled {
		return result, detail
	}
	if s.Closer == nil {
		return StopRefusedCloseUnrunnable, "close-worker.py is not configured"
	}
	refusal, detail, err := s.Closer.Close(ctx, sessionID)
	if err != nil {
		return StopRefusedCloseUnrunnable, err.Error()
	}
	if refusal != "" {
		return "refused:" + refusal, detail
	}
	return StopClosed, detail
}

// runScript runs one claude-supervisor script. A non-zero exit is a failed step
// whose output is the script's own verdict line and sentence.
func (s *Stopper) runScript(ctx context.Context, step, script string, args ...string) StopStep {
	if s.Scripts == nil || strings.TrimSpace(s.ScriptsDir) == "" {
		return StopStep{Step: step, Output: "claude-supervisor scripts are not configured"}
	}
	path := filepath.Join(s.ScriptsDir, script)
	run, err := s.Scripts.RunScript(ctx, s.Python, append([]string{path}, args...)...)
	if err != nil {
		return StopStep{Step: step, Output: joinOutput(err.Error(), run.Stderr)}
	}
	output := strings.TrimSpace(run.Stdout)
	if run.ExitCode != 0 {
		output = joinOutput(output, run.Stderr)
	}
	return StopStep{Step: step, OK: run.ExitCode == 0, Output: output}
}

// runStanddown runs a page stand-down script. Its first stdout field is the
// verdict; only `stopped` with exit 0 is a stamped page — `no-task`, `no-goal`,
// `ambiguous` and `cannot-tell` are failed steps, never a stamp.
func (s *Stopper) runStanddown(ctx context.Context, step, script string, args ...string) StopStep {
	result := s.runScript(ctx, step, script, args...)
	if !result.OK {
		return result
	}
	first, _, _ := strings.Cut(result.Output, "\n")
	verdict, _, _ := strings.Cut(strings.TrimSpace(first), "\t")
	if verdict != standdownStopped {
		result.OK = false
	}
	return result
}

// runVaultCLI runs one vault-cli verb. A failed run's output carries vault-cli's
// own stderr, so the real reason reaches the caller.
func (s *Stopper) runVaultCLI(ctx context.Context, step string, args ...string) StopStep {
	if s.VaultCLI == nil {
		return StopStep{Step: step, Output: "vault-cli runner is not configured"}
	}
	out, err := s.VaultCLI.Run(ctx, "vault-cli", args...)
	if err != nil {
		var stderr string
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			stderr = string(exitErr.Stderr)
		}
		return StopStep{Step: step, Output: joinOutput(err.Error(), stderr)}
	}
	return StopStep{Step: step, OK: true, Output: strings.TrimSpace(string(out))}
}

// joinOutput appends a non-empty stderr to a step's output, one per line.
func joinOutput(output, stderr string) string {
	output = strings.TrimSpace(output)
	stderr = strings.TrimSpace(stderr)
	if stderr == "" {
		return output
	}
	if output == "" {
		return stderr
	}
	return output + "\n" + stderr
}

// closeOwnChild closes a session this daemon spawned, with close-worker.py's
// guard semantics and tokens. handled is false for a session the child table does
// not hold, which then goes to close-worker.py unchanged.
//
//   - exited with no live registry pid → `closed`: the session already ended,
//     nothing to close. Exited WITH a live registry pid falls through to
//     close-worker.py — see closeExitedChild.
//   - parked on a permission or question → `refused:gate-held`.
//   - mid-turn (not idle, or a turn written and not closed) → `refused:busy-target`.
//   - a manager (role `manager`, or a goal or topic page) with live workers →
//     `refused:live-workers`; workers that cannot be counted → `refused:liveness-unknown`.
//   - idle → Supervisor.Stop, then `closed`.
//
// A pending turn past pkg.DefaultPendingTurnStaleAfter with no question is a lost
// turn, not one on its way — the idle reaper's own rule — and does not refuse.
func (s *Stopper) closeOwnChild(
	ctx context.Context,
	kind, sessionID string,
) (string, string, bool) {
	if s.Children == nil {
		return "", "", false
	}
	session, err := s.Children.Get(ctx, sessionID)
	if err != nil || session == nil {
		// Not in the table (or unreadable): close-worker.py and its guards decide.
		return "", "", false
	}
	if session.State == pkg.StateExited || session.ExitCode != nil {
		return s.closeExitedChild(ctx, sessionID, session)
	}
	result, detail := s.closeChild(ctx, kind, sessionID, session)
	return result, detail, true
}

// closeExitedChild answers a child record that reads exited, which is not by
// itself proof the session is gone.
//
// A session resumed as an interactive tab keeps the old headless child record
// (`state: exited`) while the harness registry lists the tab with a live pid.
// Only the registry tells those apart: when it lists the id live, the close falls
// through to close-worker.py (handled false), which resolves the pid and closes
// it; when it does not, the record was right and there is nothing to close. A
// registry that cannot be read refuses rather than answering "nothing to close"
// on no evidence.
func (s *Stopper) closeExitedChild(
	ctx context.Context,
	sessionID string,
	session *pkg.Session,
) (string, string, bool) {
	if s.Registry == nil {
		return StopClosed, alreadyEnded(sessionID, session), true
	}
	live, err := s.registryLive(ctx, sessionID)
	if err != nil {
		return StopRefusedLivenessUnknown, fmt.Sprintf(
			"wrapper child %s reads exited and the session registry could not be read "+
				"(%v); refusing to answer nothing-to-close on no evidence",
			sessionID, err), true
	}
	if live {
		return "", "", false
	}
	return StopClosed, alreadyEnded(sessionID, session) +
		" (no live process carries this session id)", true
}

// registryLive reports whether the harness registry lists the session with a
// live pid.
func (s *Stopper) registryLive(ctx context.Context, sessionID string) (bool, error) {
	entries, err := s.Registry.Live(ctx)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.SessionID == sessionID {
			return true, nil
		}
	}
	return false, nil
}

// closeChild applies the guards to one child the table holds and stops it when
// they pass.
func (s *Stopper) closeChild(
	ctx context.Context,
	kind, sessionID string,
	session *pkg.Session,
) (string, string) {
	if question := session.Question; question != nil {
		return StopRefusedGateHeld, fmt.Sprintf(
			"wrapper child %s holds an unanswered %s (%s); closing it discards a "+
				"question the operator never answered",
			sessionID, questionKind(question), questionLabel(question))
	}
	if session.State != pkg.StateIdle || turnInFlight(session) {
		return StopRefusedBusyTarget, fmt.Sprintf(
			"wrapper child %s is %s with %d pending turn(s), not idle; a close loses "+
				"the in-flight work",
			sessionID, session.State, session.PendingTurns)
	}
	if isManager(kind, session) {
		if result, detail := s.workerGuard(ctx, sessionID); result != "" {
			return result, detail
		}
	}
	if err := s.Children.Stop(ctx, sessionID); err != nil {
		if errors.Is(err, pkg.ErrSessionExited) {
			return StopClosed, fmt.Sprintf(
				"wrapper child %s had already ended before the stop reached it", sessionID)
		}
		return StopRefusedCloseUnrunnable, fmt.Sprintf(
			"stop wrapper child %s: %v", sessionID, err)
	}
	return StopClosed, fmt.Sprintf("wrapper child %s stopped (it was idle)", sessionID)
}

// alreadyEnded is the detail for a child that had exited before the stop.
func alreadyEnded(sessionID string, session *pkg.Session) string {
	if session.ExitCode != nil {
		return fmt.Sprintf(
			"wrapper child %s had already ended (state %s, exit code %d): nothing to close",
			sessionID, session.State, *session.ExitCode)
	}
	return fmt.Sprintf("wrapper child %s had already ended (state %s): nothing to close",
		sessionID, session.State)
}

// turnInFlight reports a turn written to the child and not yet closed, unless it
// is a lost turn: no question, a known age, and silent past the stale bound.
func turnInFlight(session *pkg.Session) bool {
	if session.PendingTurns <= 0 {
		return false
	}
	if session.LastEventAgeSeconds == nil {
		return true
	}
	age := time.Duration(*session.LastEventAgeSeconds) * time.Second
	return age < pkg.DefaultPendingTurnStaleAfter
}

// questionKind names what the child is parked on.
func questionKind(question *pkg.Question) string {
	if question.Kind == pkg.AnswerKindQuestion {
		return "question"
	}
	return "permission request"
}

// questionLabel identifies the parked request: its tool and request id.
func questionLabel(question *pkg.Question) string {
	tool := question.ToolName
	if tool == "" {
		tool = "-"
	}
	return "tool " + tool + ", request " + question.RequestID
}

// isManager reports a child that may have spawned workers: one that ran under
// the manager role, or the recorded session of a goal or topic page.
func isManager(kind string, session *pkg.Session) bool {
	return session.Role == roleManager || kind == "goal" || kind == "topic"
}

// workerGuard refuses a manager that still has live workers, or whose workers
// cannot be counted, with close-worker.py's tokens and wording. An empty result
// lets the close go on.
func (s *Stopper) workerGuard(ctx context.Context, sessionID string) (string, string) {
	if s.LiveWorkers == nil {
		return "", ""
	}
	workers, err := s.LiveWorkers(ctx, sessionID)
	if err != nil {
		return StopRefusedLivenessUnknown, fmt.Sprintf(
			"the spawn ledger or liveness read failed (%v), so %s's live workers cannot "+
				"be counted — refusing to close a session that may still be a manager on "+
				"no evidence", err, sessionID)
	}
	if len(workers) == 0 {
		return "", ""
	}
	short := make([]string, 0, len(workers))
	for _, worker := range workers {
		if len(worker) > 8 {
			worker = worker[:8]
		}
		short = append(short, worker)
	}
	return StopRefusedLiveWorkers, fmt.Sprintf(
		"session %s still has %d live worker(s) (%s); closing it would leave them without "+
			"an answer path for their permission gates",
		sessionID, len(workers), strings.Join(short, ", "))
}

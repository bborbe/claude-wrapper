// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/claude-wrapper/pkg"
	"github.com/bborbe/claude-wrapper/pkg/handler"
	"github.com/bborbe/claude-wrapper/pkg/managerfleet"
	"github.com/bborbe/claude-wrapper/pkg/sweepgate"
)

// runFleetPusherOnce runs one scoped wake tick and exits.
//
// It is the probe entry point: `--sessions A,B --send` types only into A and B, so
// the operator's live sessions are untouched, and the default without `--send` is
// a dry run that types nothing at all.
// runOneShotMode runs the sweep-gate and fleet-pusher probe modes, both of which
// must run before the supervisor is built so they never bind the listener and can
// be invoked beside the live daemon.
//
// It reports whether one ran, in which case the caller must stop: the sweep-gate
// mode exits the process itself with its own status, and the fleet-pusher probe
// is a single wake tick with no daemon behind it. Neither writes a heartbeat — a
// probe must not make the watchdog believe the production cadence is alive.
func runOneShotMode(
	ctx context.Context,
	sweepGate sweepGateFlags,
	fleetPusher fleetPusherFlags,
	attentionURL string,
) bool {
	maybeRunReloadFleetCLI(ctx, reloadFleetConfig)
	maybeRunFleetSlashCommandCLI(ctx, fleetSlashCommandConfig)
	maybeRunRestartCLI(ctx, restartConfig)
	if *vaultCoverageCheckFlag {
		os.Exit(runVaultCoverageCheck(ctx, *servedVaultFamiliesFlag))
	}
	if *sweepGate.mode != "" {
		os.Exit(runSweepGateMode(ctx, sweepGateConfigFromFlags(sweepGate), *sweepGate.mode))
	}
	if !*fleetPusher.once {
		return false
	}
	runFleetPusherOnce(ctx, attentionURL, *fleetPusher.sessions, *fleetPusher.send)
	return true
}

func runFleetPusherOnce(
	ctx context.Context,
	attentionURL string,
	sessions string,
	send bool,
) {
	now := libtime.NewCurrentDateTime()
	store := pkg.NewBoardStore(attentionURL, nil)
	pusher := newFleetPusher(pkg.NewSessionRegistry(""), pkg.NewTabClient(""), store, now)
	pusher.Sessions = splitSessions(sessions)
	pusher.Send = send
	pusher.TickOnce(ctx)
}

// runVaultCoverageCheck reports every configured vault whose flagged rows no
// daemon serves. It returns the exit code: 0 when every such vault is served, 1
// when one is not, 2 when the check itself could not run.
//
// The served set is the operator's recorded deployment fact (--served-vault-families),
// not something this process can derive: each daemon knows only its own family.
func runVaultCoverageCheck(ctx context.Context, servedCSV string) int {
	served := make([]string, 0)
	for _, part := range strings.Split(servedCSV, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			served = append(served, trimmed)
		}
	}
	if len(served) == 0 {
		fmt.Fprintln(os.Stderr,
			"vault-coverage-check: --served-vault-families is required, e.g. 'private,seibert'")
		return 2
	}
	vaults, err := pkg.NewVaultCLILister().List(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "vault-coverage-check: read vault config failed: %v\n", err)
		return 2
	}
	issues, err := pkg.CheckVaultCoverage(ctx, vaults, served)
	if err != nil {
		fmt.Fprintf(os.Stderr, "vault-coverage-check: %v\n", err)
		return 2
	}
	for _, issue := range issues {
		fmt.Fprintf(os.Stderr,
			"UNSERVED vault=%s family=%s flagged_page=%q — no daemon serves family %q\n",
			issue.Vault, issue.Family, issue.Page, issue.Family)
	}
	if len(issues) > 0 {
		fmt.Fprintf(os.Stderr,
			"vault-coverage-check: FAIL — %d configured vault(s) hold flagged rows in an "+
				"unserved family\n", len(issues))
		return 1
	}
	fmt.Fprintf(os.Stdout,
		"vault-coverage-check: OK — served families %s cover every configured vault holding "+
			"flagged rows\n", strings.Join(served, ","))
	return 0
}

// runReloadFleetCLI POSTs a fleet reload to the running daemon and prints the
// report as JSON-lines, a summary, and the population diff. It returns the exit
// code: 0 when every session reloaded, 1 otherwise, 2 on a transport error.
func runReloadFleetCLI(ctx context.Context, daemonURL, sessionsCSV string) int {
	return reloadFleetCLI(ctx, daemonURL, sessionsCSV, os.Stdout, os.Stderr)
}

// reloadFleetCLI is runReloadFleetCLI with injectable writers, so the JSON-lines
// rendering and the exit-code mapping are testable.
func reloadFleetCLI(ctx context.Context, daemonURL, sessionsCSV string, stdout, stderr io.Writer) int {
	raw, ok := postFleetRoute(
		ctx, daemonURL, "/api/1.0/reload-fleet", "reload-fleet",
		map[string][]string{"sessions": splitSessions(sessionsCSV)}, stderr,
	)
	if !ok {
		return 2
	}
	var report pkg.ReloadReport
	if err := json.Unmarshal(raw, &report); err != nil {
		fmt.Fprintf(stderr, "reload-fleet: decode failed: %v\n", err)
		return 2
	}
	counts := map[pkg.ReloadOutcome]int{}
	for _, result := range report.Results {
		line, _ := json.Marshal(result)
		fmt.Fprintln(stdout, string(line))
		counts[result.Outcome]++
	}
	fmt.Fprintf(stderr, "reloaded=%d refused=%d busy=%d no-pane=%d unverified=%d\n",
		counts[pkg.OutcomeReloaded], counts[pkg.OutcomeRefused], counts[pkg.OutcomeBusy],
		counts[pkg.OutcomeNoPane], counts[pkg.OutcomeUnverified])
	writeFleetPopulation(stdout, report.Missing, report.Extra)
	if len(report.Results) > 0 && counts[pkg.OutcomeReloaded] == len(report.Results) {
		return 0
	}
	return 1
}

// runFleetSlashCommandCLI delivers one allowlisted slash command to every live
// session and prints the report. It returns the exit code: 0 when every session
// was delivered to, 1 otherwise, 2 on a transport error.
func runFleetSlashCommandCLI(
	ctx context.Context,
	daemonURL, command, sessionsCSV string,
) int {
	return fleetSlashCommandCLI(ctx, daemonURL, command, sessionsCSV, os.Stdout, os.Stderr)
}

// fleetSlashCommandCLI is runFleetSlashCommandCLI with injectable writers, so the
// JSON-lines rendering and the exit-code mapping are testable.
func fleetSlashCommandCLI(
	ctx context.Context,
	daemonURL, command, sessionsCSV string,
	stdout, stderr io.Writer,
) int {
	raw, ok := postFleetRoute(
		ctx, daemonURL, "/api/1.0/fleet-slash-command", "fleet-slash-command",
		map[string]any{"command": command, "sessions": splitSessions(sessionsCSV)}, stderr,
	)
	if !ok {
		return 2
	}
	var report pkg.FleetCommandReport
	if err := json.Unmarshal(raw, &report); err != nil {
		fmt.Fprintf(stderr, "fleet-slash-command: decode failed: %v\n", err)
		return 2
	}
	counts := map[pkg.FleetOutcome]int{}
	for _, result := range report.Results {
		line, _ := json.Marshal(result)
		fmt.Fprintln(stdout, string(line))
		counts[result.Outcome]++
	}
	fmt.Fprintf(stderr, "delivered=%d refused=%d busy=%d no-pane=%d failed=%d\n",
		counts[pkg.FleetDelivered], counts[pkg.FleetRefused], counts[pkg.FleetBusy],
		counts[pkg.FleetNoPane], counts[pkg.FleetFailed])
	writeFleetPopulation(stdout, report.Missing, report.Extra)
	if len(report.Results) > 0 && counts[pkg.FleetDelivered] == len(report.Results) {
		return 0
	}
	return 1
}

// runRestartCLI POSTs one restart to the running daemon and prints its reply.
func runRestartCLI(
	ctx context.Context,
	daemonURL, sessionID, mode, prompt, reason string,
	allowBusy, absent bool,
	stdout, stderr io.Writer,
) int {
	body := map[string]any{"session_id": sessionID}
	if mode != "" {
		body["mode"] = mode
	}
	if prompt != "" {
		body["prompt"] = prompt
	}
	if reason != "" {
		body["reason"] = reason
	}
	if allowBusy {
		body["allow_busy_lapse"] = true
	}
	if absent {
		body["absent"] = true
	}
	raw, ok := postFleetRoute(ctx, daemonURL, "/api/1.0/restart", "restart", body, stderr)
	if !ok {
		return 2
	}
	fmt.Fprintln(stdout, string(raw))
	return 0
}

// postFleetRoute POSTs body to one fleet route on the running daemon and returns
// the response body. Transport and status failures are written to stderr under
// the given label and reported as ok=false, so both one-shot clients share the
// plumbing without sharing a report shape.
func postFleetRoute(
	ctx context.Context,
	daemonURL, path, label string,
	body any,
	stderr io.Writer,
) ([]byte, bool) {
	raw, err := json.Marshal(body)
	if err != nil {
		fmt.Fprintf(stderr, "%s: marshal failed: %v\n", label, err)
		return nil, false
	}
	url := strings.TrimRight(daemonURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		fmt.Fprintf(stderr, "%s: request failed: %v\n", label, err)
		return nil, false
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(stderr, "%s: daemon unreachable: %v\n", label, err)
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// The body carries the refusal token; printing only the status hides the
		// cause behind "daemon returned 500" (observed 2026-11-30 on a restart).
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		fmt.Fprintf(stderr, "%s: daemon returned %d: %s\n",
			label, resp.StatusCode, strings.TrimSpace(string(detail)))
		return nil, false
	}
	const maxFleetResponseBytes = 1 << 20
	response, err := io.ReadAll(io.LimitReader(resp.Body, maxFleetResponseBytes))
	if err != nil {
		fmt.Fprintf(stderr, "%s: read response failed: %v\n", label, err)
		return nil, false
	}
	return response, true
}

// writeFleetPopulation prints the registry-vs-roster diff both fleet verbs report.
func writeFleetPopulation(stdout io.Writer, missing, extra []string) {
	for _, id := range missing {
		fmt.Fprintf(stdout, "missing: %s\n", id)
	}
	for _, id := range extra {
		fmt.Fprintf(stdout, "extra: %s\n", id)
	}
}

// splitSessions parses the `--sessions` comma list, dropping empties.
func splitSessions(value string) []string {
	ids := make([]string, 0, 2)
	for _, id := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			ids = append(ids, trimmed)
		}
	}
	return ids
}

// sweepGateConfigFromFlags builds the gate's config from its flag group.
//
// Every directory is resolved by WithDefaults; the interval is restored from the
// flag afterwards, because WithDefaults turns a zero interval into the package
// default and 0 is this flag's documented "disabled" value.
//
// The vault's session_project_dir is resolved here, not only in the daemon's
// per-family expansion, so the one-shot modes (`-sweep-gate-mode=check|render|
// tick|invariant`) admit exactly the managers the daemon admits. A manual check
// that answered differently from the running gate would be worse than no check.
func sweepGateConfigFromFlags(flags sweepGateFlags) sweepgate.Config {
	interval := *flags.interval
	cfg := sweepgate.Config{
		Vault:    *flags.vault,
		Subject:  *flags.topic,
		Subjects: splitSessions(*flags.topics),
		Armed:    *flags.armed,
		Interval: interval,
		WakeCmd:  strings.Fields(*flags.wakeCmd),
	}
	resolved, err := cfg.WithDefaults(context.Background())
	if err != nil {
		log.Printf("sweep gate defaults failed: %v", err)
		return cfg
	}
	resolved.Interval = interval
	vaults := readConfiguredVaults(context.Background())
	resolved.SessionProjectDir = projectDirForVaultPath(vaults, resolved.Vault)
	// Populated here as well as per family: the one-shot modes and the mux handler
	// are built from this constructor, and without it the sibling-ambiguity guard
	// is inert exactly where an operator runs a manual check.
	resolved.SiblingVaults = siblingVaultsFor(
		vaults, vaultNameForPath(vaults, resolved.Vault), resolved.SessionProjectDir,
	)
	resolved.SnapshotQuarantined = snapshotQuarantinedCard(managerfleet.NewScriptCardPoster(
		pkg.ExecScriptRunner{}, pkg.ScriptPython, expandHome(*attentionAskScriptFlag),
	))
	return resolved
}

// snapshotQuarantineProducer is the producer id the quarantine card is posted
// under. The tick is a one-shot process with no session of its own, and the card
// asks nothing (`ack`), so no session has to stay alive to poll an answer back.
const snapshotQuarantineProducer = "claude-wrapper-sweep-gate"

// snapshotQuarantinedCard returns the sweep gate's quarantine report: one card on
// the operator's attention board naming the file that was moved aside.
//
// The dedup key is the quarantined file's own name, which carries the timestamp
// of the quarantine — so a retry of the same quarantine is one card, and a second
// corruption later is a new one.
func snapshotQuarantinedCard(
	cards managerfleet.CardPoster,
) func(ctx context.Context, quarantinedPath string) error {
	return func(ctx context.Context, quarantinedPath string) error {
		return cards.Post(ctx, managerfleet.ParkCard{
			DedupKey: "fleet-snapshot-corrupt:" + filepath.Base(quarantinedPath),
			Payload: "The fleet snapshot did not parse. claude-wrapper moved it to " +
				quarantinedPath + " and wrote a fresh one, so every stall counter " +
				"restarted from zero for one round. The quarantined file is the " +
				"evidence of what wrote it.",
			SessionID: snapshotQuarantineProducer,
		})
	}
}

// readConfiguredVaults returns vault-cli's configured vaults, or nil when the
// list cannot be read.
//
// A nil list widens nothing: every gate then keeps the vault-path-only cwd check,
// which is the pre-existing behaviour rather than a guess at a directory.
func readConfiguredVaults(ctx context.Context) []pkg.Vault {
	vaults, err := pkg.NewVaultCLILister().List(ctx)
	if err != nil {
		log.Printf("sweep gate: vault-cli config unreadable, no session_project_dir: %v", err)
		return nil
	}
	return vaults
}

// newManagerCensus builds the per-manager lifecycle census that
// GET /api/1.0/managers and the manager_census tool both serve.
//
// It reads the sweep gate's state directories through the gate's own defaults and
// holds nothing between calls, so each face takes its own value and the two still
// answer identically. Contract: docs/manager-census.md.
func newManagerCensus(registry pkg.SessionRegistry) *managerfleet.Census {
	return managerfleet.NewCensus(
		registry, pkg.NewVaultCLILister(), sweepgate.Config{}, libtime.NewCurrentDateTime(),
	)
}

// mountManagerDrive wires the unblock drive onto both its surfaces:
// POST /api/1.0/managers/drive and the manager_drive tool share one driver.
//
// ownVault is the same value every open and spawn is refused on, so the drive
// applies the daemon's one rule for "which vault family is mine". Contract:
// docs/manager-census.md § The unblock drive.
func mountManagerDrive(
	mux *http.ServeMux,
	rosterServer *pkg.RosterToolServer,
	registry pkg.SessionRegistry,
	tabs pkg.TabClient,
	ownVault pkg.DaemonVault,
	now libtime.CurrentDateTimeGetter,
	children managerfleet.OwnChildren,
	liveWorkers func(ctx context.Context, managerID string) ([]string, error),
) {
	driver := &managerfleet.Driver{
		Census:   newManagerCensus(registry),
		Registry: registry,
		Pane:     managerfleet.NewPane(pkg.NewWeztermPaneJoiner(""), tabs, now),
		OwnVault: ownVault,
		Line:     *managerDriveLineFlag,
		Now:      now,
	}
	rosterServer.Drive = driver
	mux.Handle("/api/1.0/managers/drive", handler.ManagersDrive(driver))

	// The park shares the drive's census, registry, pane, family rule and SLOT: it
	// parks only what the drive has already asked, and never while a drive runs. POST /api/1.0/managers/park and the
	// manager_park tool share one parker. Contract: docs/manager-census.md § The park.
	parker := &managerfleet.Parker{
		Driver: driver,
		Defer:  managerfleet.NewVaultCLIDeferrer(pkg.ExecCommandRunner{}),
		Closer: managerfleet.NewScriptCloser(
			pkg.ExecScriptRunner{Timeout: managerfleet.CloseWorkerTimeout},
			pkg.ScriptPython, expandHome(*closeWorkerScriptFlag),
		),
		Cards: managerfleet.NewScriptCardPoster(
			pkg.ExecScriptRunner{}, pkg.ScriptPython, expandHome(*attentionAskScriptFlag),
		),
	}
	rosterServer.Park = parker
	mux.Handle("/api/1.0/managers/park", handler.ManagersPark(parker))

	// The operator's Stop click from vault-ui: the by-name stand-down markers, the
	// page's flag cleared, and its recorded session closed through the same
	// close-worker.py the park runs. The marker scripts sit beside close-worker.py,
	// so the scripts dir follows that flag. The stop takes the drive's SLOT, as the
	// park does: one drive, park or stop runs at a time. A session this daemon
	// spawned is closed through its own child table (close-worker.py does not know
	// it). Contract: docs/stop-endpoint.md.
	closeWorkerScript := expandHome(*closeWorkerScriptFlag)
	mux.Handle("/api/1.0/stop", handler.Stop(&managerfleet.Stopper{
		Driver:     driver,
		Scripts:    pkg.ExecScriptRunner{},
		Python:     pkg.ScriptPython,
		ScriptsDir: filepath.Dir(closeWorkerScript),
		VaultCLI:   pkg.ExecCommandRunner{},
		Closer: managerfleet.NewScriptCloser(
			pkg.ExecScriptRunner{Timeout: managerfleet.CloseWorkerTimeout},
			pkg.ScriptPython, closeWorkerScript,
		),
		Children:    children,
		Registry:    registry,
		LiveWorkers: liveWorkers,
	}))

	// The one-shot restart route: the same verb the restart_session MCP tool serves,
	// so `scripts/fleet-keeper.py` can reach the guards and the ledger write without
	// a session header.
	mux.Handle("/api/1.0/restart", handler.Restart(rosterServer))
	// Once at start: a park the previous daemon died in the middle of left a subject
	// deferred with its manager still open. Bounded, and it only logs; off the
	// start path so a slow vault-cli cannot delay the listener.
	go parker.ReconcilePending(context.Background(), log.Printf)
}

// runSweepGateMode runs one named mode against the process's stdio.
func runSweepGateMode(ctx context.Context, cfg sweepgate.Config, mode string) int {
	switch mode {
	case "check":
		return sweepgate.Check(ctx, cfg, os.Stdout, os.Stderr)
	case "render":
		return sweepgate.Render(ctx, cfg, os.Stdout, os.Stderr)
	case "tick":
		exit := sweepgate.Tick(ctx, cfg, os.Stdout, os.Stderr, sweepgate.CardBuilder(cfg))
		if exit == sweepgate.ExitChange {
			sweepgate.Wake(ctx, cfg, log.Printf)
		}
		return exit
	case "invariant":
		return sweepgate.Invariant(ctx, cfg, os.Stdout, os.Stderr)
	default:
		fmt.Fprintf(os.Stderr,
			"unknown --sweep-gate-mode %q: want check, render, tick or invariant\n", mode)
		return sweepgate.ExitUsage
	}
}

// startSweepGate runs the daemon's periodic tick over every configured subject
// and, unless --sweep-gate-armed-subjects=false, every subject a live manager
// has armed.
//
// An empty vault or a zero interval disables it, and so does an empty subject
// list when armed subjects are off — there is then nothing a pass could tick.
// The disable is announced rather than silent. A stopped runner is named unless
// the context ended, which is a clean stop.
func startSweepGate(ctx context.Context, cfg sweepgate.Config) {
	if cfg.Interval <= 0 || cfg.Vault == "" || (len(cfg.Subjects) == 0 && !cfg.Armed) {
		vaultState := "empty"
		if cfg.Vault != "" {
			vaultState = "set"
		}
		log.Printf("sweep gate disabled (interval=%s subjects=%d armed=%t vault=%s)",
			cfg.Interval, len(cfg.Subjects), cfg.Armed, vaultState)
		return
	}
	runner, err := sweepgate.NewTickRunner(cfg)
	if err != nil {
		log.Printf("sweep gate stopped: %v", err)
		return
	}
	if err := runner.Run(ctx); err != nil && ctx.Err() == nil {
		log.Printf("sweep gate stopped: %v", err)
	}
}

// startBoardDelivery runs the board arms: one process reads the store for every
// child it holds, which is what removes the per-session poller from the headless
// path.
func startBoardDelivery(
	supervisor pkg.Supervisor,
	decider *pkg.PermissionDecider,
	attentionURL string,
) {
	deliveryCtx, stopDelivery := signal.NotifyContext(
		context.Background(), os.Interrupt, syscall.SIGTERM,
	)
	delivery := &pkg.BoardDelivery{
		Supervisor: supervisor,
		Store:      pkg.NewBoardStore(attentionURL, nil),
		Decider:    decider,
		// Same resolver the roster server builds per call, so both arms decide
		// ownership through one type.
		AnswerTier: pkg.ExecAnswerTierResolver{
			Scripts: pkg.ExecScriptRunner{},
			Script:  expandHome(pkg.DefaultAnswerTierScript),
		},
	}
	go func() {
		defer stopDelivery()
		if err := delivery.Run(deliveryCtx); err != nil {
			log.Printf("board delivery stopped: %v", err)
		}
	}()
}

// startFlaggedTick reopens flagged rows that have gone dark.
//
// The close side is deterministic — launchd's idle-reaper closes idle headless
// workers on a 900 s tick — so the reopen side has to be too. It was a model
// step in the fleet round, measured at 0 opens across 100 digests (2026-11-11),
// which is why 19 of 28 eligible flagged tasks sat with no live session.
//
// An interval of 0 disables the tick: a tick wired to a suspect predicate
// reopens rows that are already running.
func startFlaggedTick(
	ctx context.Context,
	interval time.Duration,
	tick *pkg.FlaggedTick,
	ledger pkg.LedgerReader,
	registry pkg.SessionRegistry,
	now libtime.CurrentDateTimeGetter,
) {
	if interval <= 0 {
		log.Printf("flagged tick disabled (--flagged-tick-interval=%s)", interval)
		return
	}
	// The adopt job runs on the same cadence and reads the same stores: both are
	// fleet liveness, and row 4 ran every fleet round.
	go startAdoptTick(ctx, interval, ledger, registry, now)
	if err := tick.Run(ctx); err != nil && ctx.Err() == nil {
		log.Printf("flagged tick stopped: %v", err)
	}
}

// newFlaggedTick builds the reopen tick's wiring once, so the run loop and the
// read endpoint GET /api/1.0/openable share one instance and one decision.
func newFlaggedTick(
	supervisor pkg.ChildLister,
	heartbeats pkg.HeartbeatReader,
	open pkg.OpenExecutor,
	reopener pkg.FlaggedReopener,
	caps pkg.SpawnCaps,
	registry pkg.SessionRegistry,
	ledger pkg.LedgerReader,
	now libtime.CurrentDateTimeGetter,
	parked pkg.ParkedHold,
	ownVault pkg.DaemonVault,
	stateDir string,
	interval time.Duration,
	attentionURL string,
	stall pkg.ProgressStallClock,
) *pkg.FlaggedTick {
	tick := &pkg.FlaggedTick{
		// The index owns the predicate now: the tick asks vault-api which rows are
		// eligible instead of walking three vault directories, so the tick and every
		// other consumer of "which rows are eligible" cannot disagree. The liveness,
		// owner and branch enrichment stays here — vault-api answers "which rows are
		// eligible", not "may this row open now".
		Source: pkg.VaultAPIFlaggedRowsSource{
			Client:     pkg.HTTPVaultAPIClient{BaseURL: *flaggedTickVaultAPIURL},
			Supervisor: supervisor,
			Heartbeats: heartbeats,
			Registry:   registry,
			Now:        now,
		},
		RowsSource: "vault-api",
		Open:       open,
		Reopener:   reopener,
		Caps:       caps,
		Chain:      pkg.NewRegistryChainProbe(registry),
		// The same registry, read once per tick, answers whether a no-session
		// task row's spawn is still live — so the recently-spawned guard ends
		// when the spawn it protects is gone instead of holding the row for the
		// full 90-minute window, and a row is never reopened beside a live
		// session.
		TaskSessions: pkg.NewRegistryTaskSessionProbe(registry),
		Ledger:       ledger,
		// The same `.stopped` and `.sleeping` markers the by-name open reads, so the
		// tick's hold rules and the open endpoint's park rule are one decision
		// rather than two that can disagree.
		StopMarkers: pkg.NewSweepGateStopMarkerReader("", now),
		// The same vault family the open executor refuses on, applied at row
		// SELECTION: a foreign row is skipped here and never enters the open batch,
		// so this daemon spends no attempt on a row only another daemon can serve.
		OwnVault: ownVault,
		Parked:   parked,
		CacheDir: stateDir,
		// The family's shared progress clock: the open executor clears the same
		// instance on a resume, so a reset cannot be undone by this tick's next
		// in-memory persist.
		Stall:    stall,
		Now:      now,
		Interval: interval,
		// A probe can switch the transient retry off for one row, so the
		// broken-count path fires on its first failure instead of passing on
		// absence. Empty in normal operation.
		OpenRetryDisabled: pkg.ParseOpenRetryDisabled(os.Getenv(pkg.OpenRetryDisabledEnv)),
	}
	if nudger, ok := reopener.(pkg.FlaggedIdleNudger); ok {
		tick.Idle = nudger
	}
	// The stall escalation needs BOTH halves: the poster to write the card and the
	// lookup that keeps one episode to one card. With no attention URL there is no
	// board to write to, so the escalation stays disabled rather than posting into
	// a relative path — the hold itself is unchanged either way.
	if strings.TrimSpace(attentionURL) != "" {
		poster := pkg.NewAttentionPoster(attentionURL, nil)
		tick.Poster = poster
		// The broken-rows card closes itself at count 0, and after a restart it finds
		// the card the previous build left open through the OPEN-only lookup.
		if closer, ok := poster.(pkg.AttentionCloser); ok {
			tick.CardCloser = closer
		}
		tick.OpenCards = pkg.NewBoardCardLookup(pkg.NewBoardStore(attentionURL, nil))
		// ⚠️ The escalation asks "have I EVER carded this episode", not "is my card still
		// open". The open-only lookup cannot answer that once the operator replies — the
		// card closes, the lookup finds nothing, and a restart re-posts a duplicate.
		tick.Cards = pkg.NewBoardCardHistory(attentionURL, nil)
	}
	return tick
}

// adoptSelf is the adopter the daemon records on a claim.
//
// It is deliberately not a session id: the daemon has no session of its own, and
// the claim's `manager` field must not name one it is not. A non-session holder
// reads as a dead holder to `gate-owner-filter.py`, which fails OPEN — the
// worker's gates route normally until a live manager takes the claim over, the
// safe direction for an adopter that cannot answer a prompt itself.
const adoptSelf = "claude-wrapper"

// startAdoptTick adopts the live workers an exited manager left behind, so their
// gates have one owner. Ported from `adopt-orphans.py` (fleet-round row 4).
//
// ⚠️ The stores are the SCRIPT's own: `ownership-claim.py`'s file and lock, and
// `manager-liveness.py`'s stand-down markers. A second format or a second marker
// derivation would drift from those writers silently, which is the defect the
// whole port exists to avoid.
func startAdoptTick(
	ctx context.Context,
	interval time.Duration,
	ledger pkg.LedgerReader,
	registry pkg.SessionRegistry,
	now libtime.CurrentDateTimeGetter,
) {
	if interval <= 0 {
		log.Printf("adopt tick disabled (--adopt-tick-interval=%s)", interval)
		return
	}
	tick := &pkg.AdoptTick{
		Ledger:   ledger,
		Registry: registry,
		Claims:   pkg.NewFileClaimStore("", now),
		Subjects: pkg.NewFileSubjectReader(
			expandHome("~/.claude/state/worker-manager"),
			expandHome("~/.claude/state/sweep-gate"),
		),
		Self: adoptSelf,
	}
	for {
		result, err := tick.Run(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			log.Printf("job=adopt action=tick failed: %v", err)
		case ctx.Err() != nil:
			return
		default:
			// Printed on EVERY round, including a quiet one: a suppressed line
			// and a round that adopted nothing must not read the same.
			log.Printf("job=adopt action=tick adopted=%d skipped=%d adopted_sessions=%s",
				len(result.Adopted), len(result.Skipped), strings.Join(result.Adopted, ","))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// expandHome resolves a leading `~/`, which neither exec nor the shell expands
// for a flag value that arrives pre-quoted.
func expandHome(path string) string {
	if !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~/"))
}

// startHeartbeatPoster runs the central heartbeat poster.
//
// It runs beside the HTTP server rather than inside a handler because it is a
// timer, not a request: a session with no supervisor of its own has nothing
// posting for it, and this is what makes liveness independent of which server
// spawned what. The ledger goes in so the poster can tell a finished session
// from a live one, and the registry answers "does this pid exist?" — true for a
// headless worker's child long after its turn ended (see pkg/heartbeat.go's
// terminalLedgerStatuses).
func startHeartbeatPoster(
	ctx context.Context,
	registry pkg.SessionRegistry,
	heartbeats pkg.HeartbeatClient,
	ledger pkg.LedgerReader,
	heartbeatInterval time.Duration,
) {
	poster := pkg.NewHeartbeatPoster(registry, heartbeats, ledger, heartbeatInterval)
	go func() {
		if err := poster.Run(ctx); err != nil {
			log.Printf("heartbeat poster stopped: %v", err)
		}
	}()
}

// startDaemonJobs launches the background goroutines that have no HTTP surface.
//
// Both are periodic and long-lived, so they are started together rather than
// inline in main: main is at its funlen ceiling, and grouping them keeps the
// startup order of the serving path readable.
func startDaemonJobs(
	ctx context.Context,
	supervisor pkg.Supervisor,
	sweepGate sweepGateFlags,
	families []pkg.FamilyConfig,
) {
	// One gate per family: the tick is a subject's only wake source, and a gate
	// bound to one vault withholds every other vault's arms. Measured 2026-12-07:
	// the consolidation onto -family left a single gate on private-personal, so
	// every seibert-brogrammers arm logged `armed in vault seibert-brogrammers`
	// and its manager never ran.
	for _, cfg := range sweepGateConfigs(ctx, sweepGate, families) {
		go startSweepGate(ctx, cfg)
	}

	// The startup deadline is the only verb that can clear a child stuck in
	// `starting`: it never emits an init event, so nothing else reaches it.
	go startStartupSweeper(ctx, supervisor, pkg.StartupSweepInterval)
}

// sweepGateConfigs returns one gate config per vault family the daemon serves.
//
// A single family yields exactly the config the global flags describe, which is
// the single-vault daemon's behaviour unchanged. A consolidated daemon yields one
// per family, each carrying that family's vault, topics and cadence — the values
// its own pre-consolidation daemon ran with.
//
// The arm-marker StateDir stays the global one in every config: the markers are
// machine-global, so each gate must read the whole store and withhold the arms
// belonging to another vault.
func sweepGateConfigs(
	ctx context.Context,
	flags sweepGateFlags,
	families []pkg.FamilyConfig,
) []sweepgate.Config {
	// One vault-cli read for the whole expansion: the constructor already resolved
	// the primary's project dir, and resolving it again per family would shell out
	// once more for an answer this pass already holds.
	return gateConfigsFromVaults(
		sweepGateConfigFromFlags(flags), families, readConfiguredVaults(ctx),
	)
}

// gateConfigsFromVaults expands the base config over the families a daemon
// serves, using the configured vaults to resolve each family's path and
// session_project_dir.
//
// Split from sweepGateConfigs so the expansion is testable without shelling out
// to vault-cli: the exec is the part a unit test must not depend on.
func gateConfigsFromVaults(
	base sweepgate.Config,
	families []pkg.FamilyConfig,
	vaults []pkg.Vault,
) []sweepgate.Config {
	base.SessionProjectDir = projectDirForVaultPath(vaults, base.Vault)
	base.SiblingVaults = siblingVaultsFor(
		vaults, vaultNameForPath(vaults, base.Vault), base.SessionProjectDir,
	)
	if len(families) <= 1 {
		return []sweepgate.Config{base}
	}
	configs := make([]sweepgate.Config, 0, len(families))
	for _, family := range families {
		name := strings.TrimSpace(family.Vault.Name)
		if name == "" {
			continue
		}
		cfg := base
		// An unconfigured vault still gets a path: the family's own, then the
		// primary's. A gate with no vault is silently disabled, so an unreadable
		// vault-cli list must not take the whole family offline.
		cfg.Vault = vaultPathForName(vaults, name, family.Vault.Path)
		if strings.TrimSpace(cfg.Vault) == "" {
			cfg.Vault = base.Vault
		}
		cfg.SessionProjectDir = projectDirFor(vaults, name)
		cfg.SiblingVaults = siblingVaultsFor(vaults, name, cfg.SessionProjectDir)
		// Per-subject files are keyed by slug alone, so two families ticking the
		// same slug would overwrite each other's digest — and a digest that flips
		// is a verdict change, which fires the manager wake every pass. Each gate
		// gets its own output root; the arm markers stay in the shared StateDir.
		cfg.OutputDir = filepath.Join(base.StateDir, "vaults", gateOutputDirName(name))
		// The settled-ask memory is slug-keyed too: shared, one family's settled
		// ask would suppress the other's identical slug.
		cfg.SettledDir = filepath.Join(cfg.OutputDir, "settled")
		if len(family.Topics) > 0 {
			cfg.Subjects = append([]string(nil), family.Topics...)
		}
		if family.Interval > 0 {
			cfg.Interval = family.Interval
		}
		configs = append(configs, cfg)
	}
	if len(configs) == 0 {
		return []sweepgate.Config{base}
	}
	return configs
}

// gateOutputDirName turns a vault name into a directory name for that gate's own
// files. Anything outside the safe alphabet becomes a dash, and a name that had to
// be changed gets a short suffix of its original, so two vault names can never
// sanitize onto one directory and share a digest.
func gateOutputDirName(vaultName string) string {
	trimmed := strings.TrimSpace(vaultName)
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		case r == '-', r == '_', r == '.':
			return r
		default:
			return '-'
		}
	}, trimmed)
	if safe == "" || safe == "." || safe == ".." {
		return "unknown-vault"
	}
	if safe == trimmed {
		return safe
	}
	digest := sha256.Sum256([]byte(trimmed))
	return safe + "-" + hex.EncodeToString(digest[:3])
}

// vaultPathForName resolves a family's vault path from vault-cli config, falling
// back to the path the family itself carries.
func vaultPathForName(vaults []pkg.Vault, name, fallback string) string {
	for _, vault := range vaults {
		if vault.Name == name && vault.Path != "" {
			return vault.Path
		}
	}
	return fallback
}

// projectDirFor returns the named vault's configured session_project_dir, or ""
// when the vault configures none.
func projectDirFor(vaults []pkg.Vault, name string) string {
	for _, vault := range vaults {
		if vault.Name == name {
			return strings.TrimSpace(vault.SessionProjectDir)
		}
	}
	return ""
}

// siblingVaultsFor returns the roots of the other vaults whose sessions run from
// the same session_project_dir as the named vault.
//
// These are the vaults an unregistered arm cannot be told apart from: the cwd is
// identical for every one of them, so a sibling holding the same page slug makes
// the arm ambiguous. An empty project dir has no siblings — it binds to one vault.
//
// Compared by resolved path, not by the configured string: `~/x`, `/Users/…/x` and
// a symlinked spelling of the same directory all name one project dir, and a
// string compare would miss the sibling — silently reinstating the cross-tick this
// refusal exists to prevent.
func siblingVaultsFor(vaults []pkg.Vault, name, projectDir string) []string {
	projectDir = strings.TrimSpace(projectDir)
	if projectDir == "" {
		return nil
	}
	want := canonicalPath(projectDir)
	siblings := make([]string, 0, len(vaults))
	for _, vault := range vaults {
		if vault.Name == name || strings.TrimSpace(vault.Path) == "" {
			continue
		}
		other := strings.TrimSpace(vault.SessionProjectDir)
		if other == "" {
			continue
		}
		if canonicalPath(other) == want {
			siblings = append(siblings, vault.Path)
		}
	}
	return siblings
}

// projectDirForVaultPath returns the session_project_dir of the vault configured
// at dir, or "" when no entry matches or it configures none.
//
// Matched by resolved path rather than by name: -sweep-gate-vault carries a path,
// and a name can be spelled several ways across a config that has been renamed.
func projectDirForVaultPath(vaults []pkg.Vault, dir string) string {
	name := vaultNameForPath(vaults, dir)
	if name == "" {
		return ""
	}
	return projectDirFor(vaults, name)
}

// vaultNameForPath returns the name of the vault configured at dir, or "".
func vaultNameForPath(vaults []pkg.Vault, dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return ""
	}
	want := canonicalPath(trimmed)
	for _, vault := range vaults {
		if vault.Path == "" {
			continue
		}
		if canonicalPath(vault.Path) == want {
			return vault.Name
		}
	}
	return ""
}

// canonicalPath resolves a path's symlinks, falling back to its absolute form.
func canonicalPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		if absolute, absErr := filepath.Abs(resolved); absErr == nil {
			return absolute
		}
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return absolute
}

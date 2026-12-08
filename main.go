// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/claude-wrapper/pkg"
	"github.com/bborbe/claude-wrapper/pkg/a2a"
	"github.com/bborbe/claude-wrapper/pkg/handler"
	"github.com/bborbe/claude-wrapper/pkg/managerfleet"
	"github.com/bborbe/claude-wrapper/pkg/sweepgate"
)

// shutdownGrace is how long a response already being written may finish after the
// drain. Together with the drain bound it must stay under launchd's 5 s
// ExitTimeOut: the drain defaults to 4 s, so 500 ms leaves the process room to
// log its own exit instead of being SIGKILLed mid-line.
const shutdownGrace = 500 * time.Millisecond

// launchdExitTimeout is the job's `exit timeout`, after which launchd SIGKILLs the
// process. The drain bound and the shutdown grace together must fit inside it.
const launchdExitTimeout = 5 * time.Second

// version is the released tag, stamped at build time by GoReleaser's
// `-X main.version={{ .Tag }}` ldflag. It stays "dev" for a local
// `go build` / `go run`, so `claude-wrapper --version` reports the release the
// binary came from rather than a hand-built copy's guess.
var version = "dev"

// flaggedTickFlags are the reopen tick's flags, registered together so main
// stays inside its length budget.
type flaggedTickFlags struct {
	interval *time.Duration
}

// flaggedTickVaultAPIURL points at the local vault-api, which now owns the
// flagged predicate. It is a package-level flag because the tick's wiring is
// several call frames below where the flags are parsed; a tick with no reachable
// index skips rather than falling back to reading pages.
var flaggedTickVaultAPIURL = flag.String("vault-api-url", "http://localhost:9091/api/v1",
	"base URL of the local vault-api the flagged tick reads its rows from")

// daemonVaultFlag names the vault(s) this daemon serves, so a spawn or open into
// another vault family is refused. A comma-separated list makes one daemon serve
// several families — the consolidated deployment, where a row has exactly one
// owner. Package-level because main is at its funlen ceiling; it defaults to the
// vault of -sweep-gate-vault when empty.
var daemonVaultFlag = flag.String("vault", "",
	"vault name(s) this daemon serves, comma-separated; a spawn or open into another "+
		"vault family is refused. Defaults to the vault of -sweep-gate-vault")

// familyFlag collects the repeated -family values that give a consolidated
// daemon one config per vault family. Empty means the global flags describe the
// single family — every deployment that predates consolidation.
type familyFlag []string

// String renders the collected values for the flag package's usage output.
func (f *familyFlag) String() string { return strings.Join(*f, " | ") }

// Set appends one -family value.
func (f *familyFlag) Set(value string) error {
	*f = append(*f, value)
	return nil
}

var familyFlags familyFlag

func init() {
	flag.Var(&familyFlags, "family",
		"one vault family this daemon serves: vault=<name>,state-dir=<path>,interval=<dur>,"+
			"topics=<a;b>,fleet-pusher=<bool>; repeatable. Omitted fields inherit the global flags")
}

// managerDriveLineFlag is the line the unblock drive types into a waiting
// manager's pane. It is daemon configuration and never a request field, so a
// caller of the drive cannot choose what gets typed. Package-level for the same
// reason daemonVaultFlag is.
var managerDriveLineFlag = flag.String("manager-drive-line", managerfleet.DefaultDriveLine,
	"line POST /api/1.0/managers/drive types into a waiting manager's pane")

// closeWorkerScriptFlag and attentionAskScriptFlag are the two claude-supervisor
// scripts the manager park runs, resolved like the open endpoint's: a flag whose
// default is the deployed marketplace clone, tilde-expanded at wiring.
var (
	closeWorkerScriptFlag = flag.String("close-worker-script", pkg.DefaultCloseWorkerScript,
		"path to claude-supervisor's close-worker.py, which the manager park runs to close a parked manager's session")
	attentionAskScriptFlag = flag.String("attention-ask-script", pkg.DefaultAttentionAskScript,
		"path to claude-supervisor's attention-ask.py, which posts the manager park's repeated-park card")
)

// vaultCoverageCheckFlag runs the vault-coverage check and exits, so the check
// runs beside the live daemons without binding a listener.
var vaultCoverageCheckFlag = flag.Bool("vault-coverage-check", false,
	"report configured vaults whose flagged rows sit in a family no daemon serves, then exit")

// servedVaultFamiliesFlag is the recorded set of vault families a daemon serves.
//
// It is the "one readable place" the coverage check reads: the families a live
// daemon answers for, comma-separated (e.g. "private,seibert"). It is a flag
// rather than a derived read because a single daemon knows only its own family —
// the union is a deployment fact, not something any one process can observe.
var servedVaultFamiliesFlag = flag.String("served-vault-families", "",
	"comma-separated vault families a running daemon serves, e.g. 'private,seibert'; "+
		"required by -vault-coverage-check")

// vaultProbeIntervalFlag is the cadence of the Full Disk Access probe.
//
// The probe exists because `brew upgrade --cask claude-wrapper` replaces the
// binary under a running daemon and macOS re-evaluates the Full Disk Access
// grant against the new one: every vault read then returns EPERM and the daemon
// says so only on stderr. 0 disables the probe.
var vaultProbeIntervalFlag = flag.Duration("vault-probe-interval", pkg.DefaultVaultProbeInterval,
	"how often to check that the daemon can still read each configured vault; 0 disables the probe")

func registerFlaggedTickFlags() flaggedTickFlags {
	return flaggedTickFlags{
		interval: flag.Duration("flagged-tick-interval", pkg.DefaultFlaggedTickInterval,
			"how often to reopen flagged rows that have gone dark; 0 disables the tick"),
	}
}

// openFlags are the open endpoint's three script paths, registered together
// so main stays inside its length budget.
type openFlags struct {
	answerPathCheckScript *string
	managerLauncherScript *string
	topicSpawnScript      *string
}

func registerOpenFlags() openFlags {
	return openFlags{
		answerPathCheckScript: flag.String("answer-path-check-script",
			pkg.DefaultAnswerPathCheckScript,
			"path to claude-supervisor's answer-path-check.py, run before every headless spawn the open endpoint makes for a caller"),
		managerLauncherScript: flag.String("manager-launcher-script",
			pkg.DefaultManagerLauncherScript,
			"path to claude-supervisor's manager-launcher.py, which resolves a goal or topic manager's launcher"),
		topicSpawnScript: flag.String("topic-spawn-script",
			pkg.DefaultTopicSpawnScript,
			"path to claude-supervisor's topic-spawn.py, the topic manager ceiling the open endpoint checks before a topic create"),
	}
}

// openScriptPaths are the open endpoint's three script paths, expanded.
type openScriptPaths struct {
	answerPath      string
	managerLauncher string
	topicSpawn      string
}

// openPathsFromFlags expands the flag values, since neither exec nor the shell
// expands a leading `~/` in a pre-quoted flag value.
func openPathsFromFlags(flags openFlags) openScriptPaths {
	return openScriptPaths{
		answerPath:      expandHome(*flags.answerPathCheckScript),
		managerLauncher: expandHome(*flags.managerLauncherScript),
		topicSpawn:      expandHome(*flags.topicSpawnScript),
	}
}

// fleetPusherFlags are the wake tick's and watchdog's flags, registered together
// so main stays inside its length budget.
type fleetPusherFlags struct {
	interval      *time.Duration
	heartbeat     *string
	watchInterval *time.Duration
	watchMaxAge   *time.Duration
	once          *bool
	send          *bool
	sessions      *string
}

func registerFleetPusherFlags() fleetPusherFlags {
	return fleetPusherFlags{
		interval: flag.Duration("fleet-pusher-interval", pkg.DefaultFleetPusherInterval,
			"how often to wake idle tab sessions; 0 disables the tick"),
		heartbeat: flag.String("fleet-pusher-heartbeat",
			"~/.claude/state/fleet-pusher/heartbeat",
			"heartbeat file the wake tick stamps and the watchdog reads"),
		watchInterval: flag.Duration("fleet-pusher-watch-interval",
			pkg.DefaultFleetPusherWatchInterval,
			"how often the wake tick's heartbeat is checked; 0 disables the watchdog"),
		watchMaxAge: flag.Duration("fleet-pusher-watch-max-age",
			pkg.DefaultFleetPusherMaxAge,
			"heartbeat age past which the wake cadence is declared dead"),
		once: flag.Bool("fleet-pusher-once", false,
			"run one wake tick and exit, for a scoped probe; never binds the listener"),
		send: flag.Bool("send", false,
			"type into idle sessions in a --fleet-pusher-once probe; the daemon's own tick always sends"),
		sessions: flag.String("sessions", "",
			"comma-separated session ids to scope a --fleet-pusher-once probe to; the daemon's tick covers every live session"),
	}
}

// sweepGateFlags are the sweep gate's flags, registered together so main stays
// inside its length budget.
type sweepGateFlags struct {
	mode     *string
	topic    *string
	vault    *string
	topics   *string
	interval *time.Duration
	wakeCmd  *string
	armed    *bool
}

func registerSweepGateFlags() sweepGateFlags {
	return sweepGateFlags{
		mode: flag.String("sweep-gate-mode", "",
			"one of check, render, tick or invariant; empty runs no one-shot mode"),
		topic: flag.String("sweep-gate-topic", "",
			"the single subject a one-shot mode runs against"),
		vault: flag.String("sweep-gate-vault", "",
			"vault root; empty disables every sweep gate path"),
		topics: flag.String("sweep-gate-topics", "",
			"comma-separated subjects the daemon tick covers"),
		interval: flag.Duration("sweep-gate-interval", sweepgate.DefaultInterval,
			"how often the daemon tick runs; 0 disables it"),
		wakeCmd: flag.String("sweep-gate-wake-cmd", "",
			"command run on a verdict change (ExitChange), e.g. 'python3 /path/manager-wake.py'; empty disables the wake"),
		armed: flag.Bool("sweep-gate-armed-subjects", true,
			"also tick every subject a live manager has armed a loop for, beyond --sweep-gate-topics; false restores the configured list alone"),
	}
}

// reloadFleetFlags are the one-shot reload-fleet client's flags, registered
// together so main stays inside its funlen budget.
type reloadFleetFlags struct {
	enabled  *bool
	daemon   *string
	sessions *string
}

func registerReloadFleetFlags() reloadFleetFlags {
	return reloadFleetFlags{
		enabled: flag.Bool("reload-fleet", false,
			"POST a fleet reload to the running daemon and exit (one-shot client)"),
		daemon: flag.String("daemon-url", "http://localhost:18090",
			"base URL of the running claude-wrapper daemon, for --reload-fleet"),
		sessions: flag.String("reload-sessions", "",
			"comma-separated session ids to scope --reload-fleet to; empty means every live session"),
	}
}

// reloadFleetConfig registers the reload-fleet flags at package init, before
// flag.Parse, so main needs no local for them.
var reloadFleetConfig = registerReloadFleetFlags()

// maybeRunReloadFleetCLI runs the reload-fleet client and exits when its flag is
// set. It is a thin HTTP client: it POSTs to the running daemon and exits, so it
// needs no supervisor and binds no listener.
func maybeRunReloadFleetCLI(ctx context.Context, flags reloadFleetFlags) {
	if *flags.enabled {
		os.Exit(runReloadFleetCLI(ctx, *flags.daemon, *flags.sessions))
	}
}

// fleetSlashCommandFlags are the one-shot fleet-slash-command client's flags. The
// daemon URL is shared with --reload-fleet: one daemon, one address.
type fleetSlashCommandFlags struct {
	command  *string
	sessions *string
}

func registerFleetSlashCommandFlags() fleetSlashCommandFlags {
	return fleetSlashCommandFlags{
		command: flag.String("fleet-slash-command", "",
			"POST one allowlisted slash command to every live session and exit (one-shot client)"),
		sessions: flag.String("fleet-sessions", "",
			"comma-separated session ids to scope --fleet-slash-command to; empty means every live session"),
	}
}

// fleetSlashCommandConfig registers the flags at package init, before flag.Parse.
var fleetSlashCommandConfig = registerFleetSlashCommandFlags()

// restartFlags are the one-shot restart client's flags. The daemon URL is shared
// with --reload-fleet: one daemon, one address.
type restartFlags struct {
	session   *string
	mode      *string
	prompt    *string
	reason    *string
	allowBusy *bool
	absent    *bool
}

func registerRestartFlags() restartFlags {
	return restartFlags{
		session: flag.String("restart-session", "",
			"restart ONE session id and exit (one-shot client)"),
		mode: flag.String("restart-mode", "",
			"carried (default), headless or interactive — headless/interactive override Rule 2"),
		prompt: flag.String("restart-prompt", "",
			"the opening turn the resumed session works; required for a headless restart"),
		reason: flag.String("restart-reason", "",
			"why the restart was requested, recorded in the reply"),
		allowBusy: flag.Bool("restart-allow-busy", false,
			"lift busy-target for the one caller that resumes mid-turn by design"),
		absent: flag.Bool("restart-absent", false,
			"resume a session with NO live process (the fleet-keeper's --absent path): no pid is killed"),
	}
}

// restartConfig registers the flags at package init, before flag.Parse.
var restartConfig = registerRestartFlags()

// maybeRunRestartCLI runs the restart client and exits when its flag is set.
func maybeRunRestartCLI(ctx context.Context, flags restartFlags) {
	if *flags.session != "" {
		os.Exit(runRestartCLI(
			ctx, *reloadFleetConfig.daemon, *flags.session, *flags.mode,
			*flags.prompt, *flags.reason, *flags.allowBusy,
			*flags.absent, os.Stdout, os.Stderr,
		))
	}
}

// maybeRunFleetSlashCommandCLI runs the fleet-slash-command client and exits when
// its flag is set. Like --reload-fleet it is a thin HTTP client: it POSTs to the
// running daemon and exits, so it needs no supervisor and binds no listener.
func maybeRunFleetSlashCommandCLI(ctx context.Context, flags fleetSlashCommandFlags) {
	if *flags.command != "" {
		os.Exit(runFleetSlashCommandCLI(
			ctx, *reloadFleetConfig.daemon, *flags.command, *flags.sessions,
		))
	}
}

func main() {
	f := registerMainFlags()
	flag.Parse()

	if *f.showVersion {
		fmt.Println(version)
		return
	}

	if *f.mcpStdio {
		runMCPStdio(*f.mcpLog, *f.wrapperURL, *f.sessionID, *f.mcpHold)
		return
	}

	// One signal context for the whole process. It replaces the poster-only
	// NotifyContext this used to build: that one registered a handler (suppressing
	// Go's default SIGTERM) then unregistered it, so the FIRST SIGTERM did nothing
	// and the daemon only died on the second or a SIGKILL.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Both one-shot modes run before the supervisor is built, so they never bind
	// the listener and can be invoked beside the live daemon.
	if runOneShotMode(ctx, f.sweepGate, f.fleetPusher, *f.attentionURL) {
		return
	}

	now := libtime.NewCurrentDateTime()
	// One decider, shared: the policy path and the board path must write their
	// records through the same writer or `permissions.jsonl` interleaves two
	// half-open files.
	decider := &pkg.PermissionDecider{Log: pkg.NewPermissionLog(*f.permissionLog, now), Now: now}
	// The family list is built before the session store, because the store routes
	// each session to its own family's state root: a seibert spawn must land under
	// the seibert root, and the mapping is only knowable once the families are.
	families, familiesErr := pkg.BuildFamilyConfigs(
		ctx, familyFlags,
		*daemonVaultFlag, *f.sweepGate.vault,
		*f.stateDir, *f.flagged.interval, pkg.SplitTopics(*f.sweepGate.topics),
		*f.fleetPusher.interval > 0,
	)
	if familiesErr != nil {
		log.Fatalf("family config: %v", familiesErr)
	}
	store := pkg.NewSessionStoreWithFamilies(*f.stateDir, pkg.FamilySessionRoots(families))
	parkedGate := newParkedGate(*f.stateDir, *f.attentionURL, now)
	supervisor, ledger := newSupervisor(
		ctx, *f.claudeBin, *f.listen, *f.attentionURL, store, decider, *f.permissionTimeout, now,
		taskResolverFromFlag(*f.closeOnTerminalTaskDirs), *f.stateDir,
	)
	// Re-adoption runs before the listener opens, so a supervisor that connects the
	// instant the port is up already sees the sessions that survived the restart.
	if report, adoptErr := supervisor.Adopt(ctx); adoptErr != nil {
		log.Printf("WARNING: re-adopt failed: %v", adoptErr)
	} else {
		// Both lines on every pass, including a quiet one: a suppressed summary
		// and a pass that adopted nothing must not read the same, and the
		// skipped ids are what make a dropped record visible instead of absent.
		log.Printf("re-adopted %d live session(s) from the previous daemon", len(report.Adopted))
		log.Printf("job=adopt action=restart adopted=%d skipped=%d skipped_sessions=%s",
			len(report.Adopted), len(report.Skipped), strings.Join(report.SkippedSessions(), ","))
	}

	// One lock set for every route that can write a turn: a sequence and a
	// plain message on the same child must not interleave.
	locks := pkg.NewSessionLocks()
	sequencer := pkg.NewSequencer(
		supervisor, libtime.NewCurrentDateTime(), locks, 30*time.Minute)

	mux := newMux(
		supervisor, sequencer, locks,
		pkg.NewSessionRegistry(""), pkg.NewHeartbeatClient(*f.attentionURL, nil),
		sweepGateConfigFromFlags(f.sweepGate),
		*f.listen, *f.mcpTurnTimeout,
	)

	startFleetFaces(
		ctx, mux, supervisor, decider, ledger, store, locks, *f.attentionURL, *f.heartbeatInterval,
		families,
		*f.fleetPusher.interval, *f.fleetPusher.watchInterval, *f.fleetPusher.watchMaxAge,
		*f.fleetPusher.heartbeat, parkedGate, *f.stateDir, *f.keepalive,
		openPathsFromFlags(f.open), *daemonVaultFlag, *f.sweepGate.vault,
	)

	startDaemonJobs(ctx, supervisor, f.sweepGate, families)

	serveUntilStopped(ctx, mux, *f.listen, supervisor, *f.drainBound, stop)
}

// serveUntilStopped runs the HTTP server and drains it once the signal arrives.
//
// Extracted so main reads as a flag block plus wiring; the ordering inside is the
// shutdown contract and lives in drainAndStop.
func serveUntilStopped(
	ctx context.Context,
	mux *http.ServeMux,
	listen string,
	supervisor pkg.Supervisor,
	drainBound time.Duration,
	stop func(),
) {
	warnIfDrainOverrunsExitTimeout(drainBound)
	server := &http.Server{
		Addr:              listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		log.Printf("claude-wrapper listening on %s", listen)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listen failed: %v", err)
		}
	}()
	<-ctx.Done()
	drainAndStop(supervisor, server, drainBound, stop)
}

// permissionTierGuard is the ONE construction of the permission-tier probe.
//
// The answer surfaces and the park site's standing-grant release both classify
// through it, so a change to the runner or the script path cannot reach only
// one of them — the two-counters defect this repo refuses everywhere else.
func permissionTierGuard() pkg.PermissionTierGuard {
	return pkg.PermissionTierGuard{
		Scripts:              pkg.ExecScriptRunner{},
		PermissionTierScript: expandHome(pkg.DefaultPermissionTierScript),
		Recorder:             &pkg.FileRefusalRecorder{Path: pkg.TierRefusalRecordPath("")},
	}
}

// newSupervisor builds the supervisor together with the one ledger client its
// turn-end verdicts are written through.
//
// ⚠️ The client is built HERE rather than in startFleetFaces because the
// supervisor needs it FIRST. The process that holds the child is the only one
// that can see its turn end, so it is the one that files the verdict; the same
// client is handed to the fleet faces afterwards, which is what keeps the spawn
// POST and the terminal PATCH one writer rather than two.
func newSupervisor(
	ctx context.Context,
	claudeBin string,
	listen string,
	attentionURL string,
	store pkg.SessionStore,
	decider *pkg.PermissionDecider,
	permissionTimeout time.Duration,
	now libtime.CurrentDateTimeGetter,
	taskResolver pkg.AnchoredTaskResolver,
	stateDir string,
) (pkg.Supervisor, pkg.LedgerReader) {
	ledger := pkg.NewLedgerClient(attentionURL, nil, now)
	supervisor := pkg.NewSupervisorWithPolicy(
		ctx,
		claudeBin,
		now,
		pkg.SelfURL(listen),
		store,
		pkg.SupervisorPolicy{
			Decider:           decider,
			PermissionTimeout: permissionTimeout,
			Ledger:            ledger,
			TaskResolver:      taskResolver,
			OpenCards:         openCardsFromURL(attentionURL),
			// The park site's half of the standing-grant pair: a stored grant
			// releases a call the rules escalate, with no new card. The same
			// tier guard the answer surfaces use re-classifies the live call, so a
			// hand-written store file can never release an operator-tier action.
			StandingGrants: pkg.NewStandingGrantStore(os.Getenv(pkg.StandingPermissionDirEnv)),
			TierGuard:      permissionTierGuard(),
		},
		// The resume guard needs to know whether a target it does not hold is
		// nevertheless live. Same registry + heartbeat union the roster renders
		// from, built here because the supervisor is constructed before the fleet
		// faces; both are stateless readers over the same two stores.
		pkg.WithLiveness(pkg.NewRegistryLiveness(
			pkg.NewSessionRegistry(""),
			pkg.NewHeartbeatClient(attentionURL, nil),
		)),
		// The timeout denial names its cause from the record: the wake ledger's result
		// token and any operator-tier refusal recorded against the park.
		pkg.WithParkCauseReader(&pkg.FileParkCauseReader{
			WakePath:    pkg.ParkWakeRecordPath(stateDir),
			RefusalPath: pkg.TierRefusalRecordPath(stateDir),
		}),
	)
	// Installed HERE, before any child can be spawned or adopted: the recorder is
	// copied into each child at construction, so installing it later would leave
	// every already-constructed child writing no exit record for its whole life.
	installSessionExitRecorder(supervisor, now)
	return supervisor, ledger
}

// installParkWaker wires the manager wake onto a supervisor that supports it.
//
// It is a top-level helper rather than inline in startFleetFaces, which is
// already at the linter's length ceiling. The wake is optional: a supervisor
// that does not implement the setter keeps its pre-existing behaviour, where a
// park waits for its own timeout.
func installParkWaker(
	supervisor pkg.Supervisor,
	roster pkg.Roster,
	registry pkg.SessionRegistry,
	heartbeats pkg.HeartbeatReader,
	stateDir string,
	now libtime.CurrentDateTimeGetter,
) {
	waker, ok := supervisor.(interface{ SetParkWaker(pkg.ParkWaker) })
	if !ok {
		return
	}
	waker.SetParkWaker(&pkg.ParkWake{
		// The supervisor holds only the children this daemon spawned. A tab
		// manager is live in the registry with a pane but is not one of them, so
		// the wake falls through to the pane rather than recording send-failed.
		Sender: &pkg.FallbackTurnSender{
			Primary: supervisor,
			Fallback: pkg.NewPaneTurnSender(
				registry,
				pkg.NewWeztermPaneJoiner(""),
				pkg.NewTabClient(""),
				now,
			),
		},
		Roster:   roster,
		Liveness: pkg.NewRegistryLiveness(registry, heartbeats),
		Clock:    now,
		Recorder: &pkg.FileWakeRecorder{
			Path: pkg.ParkWakeRecordPath(stateDir),
		},
		// Wake the manager that MUST answer, not the spawner: the answer path
		// refuses a non-tier caller, so the spawner's wake would leave the expected
		// tier unwoken and strand the worker on the 15-minute deny.
		ExpectedTier: &pkg.ExecAnswerTierResolver{
			Scripts: pkg.ExecScriptRunner{},
			Script:  expandHome(pkg.DefaultAnswerTierScript),
		},
	})
}

const closeOnTerminalTaskDirsUsage = "comma-separated absolute task dirs; at turn end a child whose task " +
	"(claude_session_id) is completed or aborted is closed. Empty disables"

// openCardsFromURL builds the attention-store reader the headless stop path
// consults before killing a worker. An open card means the worker is waiting on
// the operator and must be kept, so stopping it would orphan that card.
//
// An empty URL returns nil, which the stop path treats as "no cards" — not as
// an unreadable store. A store that is configured but failing still fails
// closed, which is the distinction that keeps a real card safe.
func openCardsFromURL(attentionURL string) pkg.OpenCardReader {
	if strings.TrimSpace(attentionURL) == "" {
		return nil
	}
	return pkg.NewBoardOpenCards(pkg.NewBoardStore(attentionURL, nil))
}

// boardStoreFromURL builds the attention-store writer a manager's answer uses to
// close the card it settled. An empty URL returns nil, which the answer path
// treats as "no store" rather than an unreadable one — the same distinction
// openCardsFromURL makes, so an empty -attention-url emits no per-answer warning.
func boardStoreFromURL(attentionURL string) pkg.BoardStore {
	if strings.TrimSpace(attentionURL) == "" {
		return nil
	}
	return pkg.NewBoardStore(attentionURL, nil)
}

// newParkedGate builds the flagged tick's park gate, or nil when the state
// directories cannot be resolved — a nil gate is an inactive gate.
func newParkedGate(
	stateDir string,
	attentionURL string,
	now libtime.CurrentDateTimeGetter,
) pkg.ParkedHold {
	sessionsDir, parkedDir, err := pkg.StateDirs(stateDir)
	if err != nil {
		log.Printf("WARNING: parked gate disabled: %v", err)
		return nil
	}
	return pkg.NewParkedGate(
		sessionsDir, parkedDir, openCardsFromURL(attentionURL), pkg.ExecCommandRunner{}, now,
	)
}

// taskResolverFromFlag builds the close-on-terminal-task resolver; an empty
// flag returns nil, which leaves the feature off.
func taskResolverFromFlag(value string) pkg.AnchoredTaskResolver {
	var dirs []string
	for _, dir := range strings.Split(value, ",") {
		if dir = strings.TrimSpace(dir); dir != "" {
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) == 0 {
		return nil
	}
	log.Printf("close-on-terminal-task: watching %d task dir(s)", len(dirs))
	return pkg.NewDirAnchoredTaskResolver(dirs)
}

// startStartupSweeper terminates children that rest in `starting` past the
// configured deadline.
//
// It runs on the process lifetime: the daemon's own goroutines read ctx so a
// draining process stops them rather than leaving them to fire against a dead
// process. The interval is a sweep granularity, not the bound — the bound is
// read from the config file on every tick, so an operator's change lands on the
// next sweep with no restart.
func startStartupSweeper(
	ctx context.Context,
	supervisor pkg.Supervisor,
	interval time.Duration,
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if stopped := supervisor.EnforceStartupDeadline(ctx); stopped > 0 {
				log.Printf("startup deadline: terminated %d session(s) stuck in starting", stopped)
			}
		}
	}
}

// installSessionExitRecorder gives the supervisor its exit store.
//
// It is a setter rather than a constructor parameter because the supervisor's
// constructor has call sites that do not care about the store, and a nil
// recorder is a no-op. The type assertion is how this reaches a concrete
// supervisor without widening the Supervisor interface every fake must satisfy.
//
// ⚠️ Call it BEFORE Adopt: the field is copied into each child at construction,
// so a recorder installed after adoption leaves every re-adopted child writing
// no exit record for the rest of its life.
func installSessionExitRecorder(
	supervisor pkg.Supervisor,
	now libtime.CurrentDateTimeGetter,
) {
	setter, ok := supervisor.(interface {
		SetSessionExitRecorder(pkg.SessionExitRecorder)
	})
	if !ok {
		log.Printf("WARNING: supervisor has no exit recorder setter — session exits will not be recorded")
		return
	}
	setter.SetSessionExitRecorder(&pkg.SessionExitFileRecorder{Now: now})
}

// startLifecycleJobs runs the ticks that used to be launchd jobs, now that the
// service holds the state they poll.
//
// Each is started in its own goroutine and each names its own failure: a job
// that dies must not take the others with it, and a silent one is exactly the
// failure the measured 8-25 minute lag came from.
func startLifecycleJobs(
	ctx context.Context,
	supervisor pkg.Supervisor,
	now libtime.CurrentDateTimeGetter,
	registry pkg.SessionRegistry,
	heartbeats pkg.HeartbeatReader,
	vaults pkg.VaultLister,
	attentionURL string,
	vaultProbeInterval time.Duration,
) {
	jobs := lifecycleJobs(
		ctx, supervisor, now, registry, heartbeats, vaults, attentionURL, vaultProbeInterval,
	)
	for _, job := range jobs {
		go func(j interface {
			Run(context.Context) error
		}) {
			if err := j.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("WARNING: lifecycle job stopped: %v", err)
			}
		}(job)
	}
}

// lifecycleJobs is the list itself, kept out of the start loop so adding a port
// does not push the caller past its funlen ceiling.
func lifecycleJobs(
	ctx context.Context,
	supervisor pkg.Supervisor,
	now libtime.CurrentDateTimeGetter,
	registry pkg.SessionRegistry,
	heartbeats pkg.HeartbeatReader,
	vaults pkg.VaultLister,
	attentionURL string,
	vaultProbeInterval time.Duration,
) []interface{ Run(context.Context) error } {
	jobs := []interface{ Run(context.Context) error }{
		&pkg.StateLedgerJob{Supervisor: supervisor, Now: now},
		&pkg.ManagerLivenessJob{
			Check:         pkg.NewLapseCheck(pkg.ManagerLivenessCheckScript),
			Publish:       pkg.NewLapsePublisher(pkg.NotificationPublishScript, pkg.NotificationPublishEndpoint),
			MarkDelivered: pkg.NewLapseDelivered(pkg.ManagerLivenessCheckScript),
			Now:           now,
		},
		&pkg.FleetKeeperJob{
			Check: pkg.NewFleetCheck(pkg.FleetKeeperCheckScript),
		},
		// The daily metric over the store the exit recorder writes. It is the
		// last launchd tick of this row: its reading ran from outside the fleet,
		// over a store this process owns.
		&pkg.SessionExitDailyJob{Now: now},
	}
	// The Full Disk Access probe. A cask upgrade replaces the binary under the
	// running daemon, macOS re-evaluates the grant against the new one, and every
	// vault read then returns EPERM — logged to stderr and read by nobody. The
	// probe turns that into an attention card, once per outage-day.
	//
	// The lister is handed over rather than a snapshot: the job re-reads it each
	// tick, so a vault added later is probed and a transient list failure is
	// retried instead of disabling the probe for the process's life.
	if vaultProbeInterval > 0 {
		probeJob := &pkg.VaultProbeJob{
			Lister:   vaults,
			Interval: vaultProbeInterval,
			Now:      func() time.Time { return now.Now().Time() },
		}
		// With no attention URL there is no board to write to, so carding stays
		// disabled and the probe logs only — the same rule the stall escalation
		// applies. Building a poster over "" would make every tick read
		// `lookup-failed` and never card, which looks like a working probe.
		if strings.TrimSpace(attentionURL) != "" {
			probeJob.Poster = pkg.NewAttentionPoster(attentionURL, nil)
			probeJob.Cards = pkg.NewBoardCardHistory(attentionURL, nil)
		}
		jobs = append(jobs, probeJob)
	}
	// The one ReaperJob replaces IdleReaperJob and the round's four reap rows.
	reaperJob, err := newReaperJob(ctx, supervisor, registry, heartbeats, vaults, now)
	if err != nil {
		log.Printf("WARNING: reaper job assembly failed: %v", err)
	} else {
		jobs = append(jobs, reaperJob)
	}
	return jobs
}

// warnIfDrainOverrunsExitTimeout names the invariant when an operator has raised
// --drain-bound past the point where launchd would SIGKILL the process mid-drain.
//
// The bound is a flag, so nothing else keeps the drain and the shutdown grace
// inside launchd's exit timeout — and a silent overrun turns a drain into a kill
// that still looks like a restart.
func warnIfDrainOverrunsExitTimeout(drainBound time.Duration) {
	total := drainBound + shutdownGrace
	if total < launchdExitTimeout {
		return
	}
	log.Printf(
		"WARNING: --drain-bound %s + %s shutdown grace = %s, at or over launchd's %s ExitTimeOut; a SIGTERM will be SIGKILLed mid-drain",
		drainBound, shutdownGrace, total, launchdExitTimeout,
	)
}

// runMCPStdio serves the child-facing permission tool on stdio and returns.
//
// It is the whole of --mcp-stdio: a separate process mode, not a route. The
// wrapper gives its own child a permission tool by spawning this binary again
// with this flag, so nothing here may start the HTTP daemon.
func runMCPStdio(logPath, wrapperURL, sessionID string, hold time.Duration) {
	server := &pkg.MCPServer{
		In:         os.Stdin,
		Out:        os.Stdout,
		LogPath:    logPath,
		Now:        libtime.NewCurrentDateTime(),
		WrapperURL: wrapperURL,
		SessionID:  sessionID,
		Hold:       hold,
	}
	if err := server.Run(context.Background()); err != nil {
		log.Fatalf("mcp server failed: %v", err)
	}
}

// newMux mounts every route the daemon serves.
func newMux(
	supervisor pkg.Supervisor,
	sequencer pkg.Sequencer,
	locks *pkg.SessionLocks,
	registry pkg.SessionRegistry,
	heartbeats pkg.HeartbeatReader,
	sweepCfg sweepgate.Config,
	listen string,
	mcpTurnTimeout time.Duration,
) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/healthz", handler.Healthz())
	mux.Handle("/api/1.0/sessions", handler.Sessions(supervisor))
	// The permission-tier guard every answer surface applies. Wired once and handed
	// to both faces, so `answer_pending` and the REST `answer` route classify a park
	// exactly as `answer_permission` does and neither can settle an operator-tier
	// gate. A daemon that failed to wire it would refuse permission answers rather
	// than let an unclassified gate through.
	tierGuard := permissionTierGuard()
	mux.Handle("/api/1.0/sessions/", handler.Session(supervisor, sequencer, locks, tierGuard))
	// The ONE authoritative liveness verdict per session. Python scripts and the
	// LLM fleet round each derived liveness separately and disagreed; this route
	// is the single source, and it is binary — live or not-live, never unknown.
	mux.Handle("/api/1.0/liveness", handler.Liveness(registry, supervisor, heartbeats))
	// The gate's classified rows as data, so a consumer reads buckets instead of
	// parsing the rendered frame. Subject is a query parameter; see handler.Sweep.
	mux.Handle("/api/1.0/sweep", handler.Sweep(sweepCfg))
	// Which subjects exist, so a fleet-wide consumer can enumerate them instead of
	// guessing names or deriving the classification itself. Registered on the
	// longer path, so the per-subject route above keeps answering `/api/1.0/sweep`.
	mux.Handle("/api/1.0/sweep/subjects", handler.SweepSubjects(sweepCfg))
	// Every live goal and topic manager with exactly one lifecycle bucket each;
	// contract: docs/manager-census.md. Read-only.
	mux.Handle("/api/1.0/managers", handler.Managers(newManagerCensus(registry)))
	// The client-facing MCP face: Codex → wrapper, over streamable HTTP on this
	// same listener. Not to be confused with --mcp-stdio, which is child-facing
	// (the wrapper giving its own child a permission tool) and runs in a
	// separate process.
	mux.Handle("/mcp", &pkg.MCPToolServer{
		Supervisor:  supervisor,
		Sequencer:   sequencer,
		Locks:       locks,
		TurnTimeout: mcpTurnTimeout,
		TierGuard:   tierGuard,
	})
	// Loopback-gated: a heap profile carries session content and
	// /debug/pprof/cmdline publishes this process's argv, so the debug surface
	// is mounted only when the listener cannot be reached from another
	// interface.
	handler.RegisterPprofIfLoopback(mux, listen)
	return mux
}

// drainAndStop takes the process down once a signal has arrived.
//
// It is split out of main so the shutdown sequence reads on its own: the order
// below is the whole point — drain the children first, then close the listener
// inside what is left of launchd's ExitTimeOut.
func drainAndStop(
	supervisor pkg.Supervisor,
	server *http.Server,
	drainBound time.Duration,
	stop func(),
) {
	// A second signal during the drain is not a second chance to die: the children
	// outlive this process either way, so the drain is allowed to finish its bound.
	stop()
	log.Printf("claude-wrapper draining: waiting up to %s overall for turn boundaries", drainBound)
	report := supervisor.Drain(context.Background(), drainBound)
	for _, result := range report.Sessions {
		if result.Interrupted {
			log.Printf("drain: session %s interrupted — %s", result.ID, result.Reason)
			continue
		}
		log.Printf("drain: session %s at turn boundary (state %s)", result.ID, result.State)
	}

	// A graceful Shutdown cannot fit in what the drain leaves of launchd's 5 s
	// ExitTimeOut. Shutdown waits for active requests to finish, and an SSE handler
	// blocks until its own request context ends — so with any supervisor subscribed
	// (the normal state) it runs to its full timeout, launchd SIGKILLs the process
	// at 5 s, and the final line below is never written. A short grace covers a
	// response already being written; Close then drops the streams, which is safe
	// because the child outlives us and its stream resumes from Last-Event-ID.
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancelShutdown()
	if err := server.Shutdown(shutdownCtx); err != nil {
		_ = server.Close()
	}
	log.Printf("claude-wrapper stopped; %d session(s) continue under the next daemon", len(report.Sessions))
}

// startFleetFaces mounts the fleet-facing MCP face and starts the central
// heartbeat poster.
//
// Split out of main so the wiring is readable on its own and main stays a flag
// block plus a server.
func startFleetFaces(
	ctx context.Context,
	mux *http.ServeMux,
	supervisor pkg.Supervisor,
	decider *pkg.PermissionDecider,
	// ledger is the process's one ledger client. It arrives as a parameter rather
	// than being built here because the supervisor writes the turn-end verdict
	// through the same client — one writer, one timeout, one attribution line.
	ledger pkg.LedgerReader,
	// sessions is the one session store: the fleet pusher reads a session's vault
	// from it to gate wakes per family, the same store the supervisor writes.
	sessions pkg.SessionStore,
	// locks is the one per-session lock set; set_agent_permission_mode fails fast on it.
	locks *pkg.SessionLocks,
	attentionURL string,
	heartbeatInterval time.Duration,
	families []pkg.FamilyConfig,
	fleetPusherInterval time.Duration,
	fleetPusherWatchInterval time.Duration,
	fleetPusherWatchMaxAge time.Duration,
	fleetPusherHeartbeat string,
	parked pkg.ParkedHold,
	stateDir string,
	keepalive bool,
	openPaths openScriptPaths,
	daemonVault string,
	sweepVaultPath string,
) {
	now, registry := libtime.NewCurrentDateTime(), pkg.NewSessionRegistry("")
	heartbeats := pkg.NewHeartbeatClient(attentionURL, nil)
	startBoardDelivery(supervisor, decider, attentionURL)
	a2aManager := newA2AManager(ctx)
	// Answer parked A2A worker gates through the same guard the answer surfaces use.
	go startA2AGatePoll(ctx, a2aManager)
	// The fleet-facing MCP face: a Claude session reading and steering the roster,
	// a third face beside /mcp and --mcp-stdio. The local-tab spawn path opens a
	// tab under the vault's cc-* launcher; without it every `local` spawn is
	// refused by name.
	tabs := pkg.NewTabClient("")
	vaults := pkg.NewVaultCLILister()
	ownVault := daemonVaultForLog(ctx, vaults, daemonVault, sweepVaultPath, families)
	tabSpawner := pkg.NewTabSpawner(
		tabs, registry, pkg.NewRoleMapReader(""), vaults, ledger, now,
		// No exit recorder: the daemon ships no copy of the script, and an empty
		// path omits the hook rather than naming one that does not exist.
		"",
	)
	// The fleet-wide caps; shared with the flagged tick so both read one limit.
	caps := pkg.NewSpawnCaps(ledger, heartbeats, registry, now, "", nil)
	roster := pkg.NewRoster(
		supervisor, ledger, pkg.NewRegistryLiveness(registry, heartbeats),
		pkg.NewTranscriptReader(now), registry,
	)
	// The manager wake is installed after the roster because it resolves a parked
	// session's spawner from it.
	installParkWaker(supervisor, roster, registry, heartbeats, stateDir, now)
	rosterServer := newRosterServer(
		roster, supervisor, ledger, decider, attentionURL, a2aManager, tabSpawner,
		vaults, ownVault, tabs, now, caps, registry, locks, openPaths,
	)
	openExecutor, stalls := mountOpenSurface(mux, rosterServer, tabs, registry, vaults,
		caps, ledger, now, openPaths, families)
	mux.Handle("/supervisor/mcp", rosterServer)
	mux.Handle("/api/1.0/reload-fleet", handler.ReloadFleet(rosterServer))
	mux.Handle("/api/1.0/fleet-slash-command", handler.FleetSlashCommand(rosterServer))
	// A wrapper-child manager is closed only with no live workers: the spawn
	// ledger's edge against the same liveness verdicts the manager reapers read.
	liveWorkers := pkg.NewLiveSpawnedWorkers(
		ledger, pkg.NewKeepaliveVerdicts(registry, supervisor.List, heartbeats.Rows))
	mountManagerDrive(mux, rosterServer, registry, tabs, ownVault, now, supervisor, liveWorkers)

	// One flagged tick per vault family. Each carries its own vault, its own row
	// cache and its own cadence, so a consolidated daemon keeps every family's
	// value instead of inheriting the primary's; with no -family the list holds
	// the single family the global flags describe, which is today's behaviour.
	//
	// The loops partition the row set by vault family, so no two ticks can select
	// the same row — the one-owner guarantee the family gate used to police.
	startFamilyTicks(ctx, mux, families, func(family pkg.FamilyConfig) *pkg.FlaggedTick {
		return newFlaggedTick(
			supervisor, heartbeats,
			openExecutor,
			pkg.NewFlaggedReopener(supervisor, tabSpawner, vaults, ledger, now),
			caps,
			registry,
			ledger,
			now,
			parked,
			family.Vault,
			family.StateDir,
			family.Interval,
			attentionURL, stalls.For(family.Vault.Name),
		)
	}, ledger, registry, now)

	startHeartbeatPoster(ctx, registry, heartbeats, ledger, heartbeatInterval)
	startTickJobs(
		ctx, supervisor, keepalive, registry, heartbeats, vaults, tabs, rosterServer.Open,
		stateDir, now, attentionURL, *vaultProbeIntervalFlag,
	)

	startFleetPusherJobs(
		ctx, registry, attentionURL, fleetPusherHeartbeat,
		fleetPusherInterval, fleetPusherWatchInterval, fleetPusherWatchMaxAge, now,
		families, sessions,
	)
}

// startFamilyTicks starts one flagged tick per vault family and mounts the
// merged openable read when any tick is live.
//
// The read half reports what every family's tick would open or hold, from the
// ticks' own gates: one merged payload, so the board keeps its single URL.
func startFamilyTicks(
	ctx context.Context,
	mux *http.ServeMux,
	families []pkg.FamilyConfig,
	makeTick func(pkg.FamilyConfig) *pkg.FlaggedTick,
	ledger pkg.LedgerReader,
	registry pkg.SessionRegistry,
	now libtime.CurrentDateTimeGetter,
) {
	openableSources := make([]handler.OpenableSource, 0, len(families))
	stateSources := make([]handler.FlaggedStatesSource, 0, len(families))
	for _, family := range families {
		if family.Interval <= 0 {
			continue
		}
		tick := makeTick(family)
		openableSources = append(openableSources, tick)
		stateSources = append(stateSources, tick)
		go startFlaggedTick(ctx, family.Interval, tick, ledger, registry, now)
	}
	if len(openableSources) > 0 {
		mux.Handle("/api/1.0/openable", handler.NewMultiOpenableHandler(openableSources...))
		mux.Handle("/api/1.0/flagged-states", handler.NewFlaggedStatesHandler(stateSources...))
	}
}

// pusherFamilies is the set of vault families the fleet pusher may wake.
//
// Nil means every family, which is the single-family deployment: with one
// `-family`-less daemon there is nothing to gate and the tick behaves exactly as
// it did before. A family that disables the pusher is left out, so the seibert
// family keeps its zero wakes when the consolidated daemon runs.
func pusherFamilies(families []pkg.FamilyConfig) map[string]bool {
	if len(families) <= 1 {
		return nil
	}
	woken := make(map[string]bool, len(families))
	for _, family := range families {
		if !family.FleetPusher {
			continue
		}
		if name := family.Vault.Family(); name != "" {
			woken[name] = true
		}
	}
	return woken
}

// sessionVault reads a session's vault from the store, so the pusher can gate a
// wake by family. An unreadable record resolves to "", which the pusher treats as
// "not gated" rather than as a foreign family.
func sessionVault(sessions pkg.SessionStore) func(context.Context, string) string {
	if sessions == nil {
		return nil
	}
	return func(ctx context.Context, sessionID string) string {
		record, err := sessions.Load(ctx, sessionID)
		if err != nil {
			return ""
		}
		return record.Vault
	}
}

// daemonVaultForLog resolves the vault family this daemon serves and logs whether
// the guard is on, so an off guard is visible rather than assumed on.
//
// Both production daemons name their own vault in -sweep-gate-vault; -vault
// overrides it explicitly. A daemon that names neither runs the guard disabled.
func daemonVaultForLog(
	ctx context.Context,
	vaults pkg.VaultLister,
	daemonVault string,
	sweepVaultPath string,
	families []pkg.FamilyConfig,
) pkg.DaemonVault {
	ownVault := pkg.DaemonVaultForFamilies(
		pkg.ResolveDaemonVault(ctx, vaults, daemonVault, sweepVaultPath),
		families,
	)
	if ownVault.Enabled() {
		log.Printf(
			"vault guard: this daemon serves vault %q (families %s); spawns and opens into another family are refused",
			ownVault.Name, strings.Join(ownVault.Families(), ", "),
		)
		return ownVault
	}
	log.Printf(
		"WARNING: vault guard disabled — neither -vault nor -sweep-gate-vault names a vault, so a cross-vault open would not be refused",
	)
	return ownVault
}

// newRosterServer builds the fleet-facing MCP face. Extracted from
// startFleetFaces so that function stays inside its funlen budget.
func newRosterServer(
	roster pkg.Roster,
	supervisor pkg.Supervisor,
	ledger pkg.LedgerReader,
	decider *pkg.PermissionDecider,
	attentionURL string,
	a2aManager *a2a.Manager,
	tabSpawner pkg.TabSpawner,
	vaults pkg.VaultLister,
	ownVault pkg.DaemonVault,
	tabs pkg.TabClient,
	now libtime.CurrentDateTimeGetter,
	caps pkg.SpawnCaps,
	registry pkg.SessionRegistry,
	locks *pkg.SessionLocks,
	openPaths openScriptPaths,
) *pkg.RosterToolServer {
	return &pkg.RosterToolServer{
		Roster:     roster,
		Supervisor: supervisor,
		Ledger:     ledger,
		Decider:    decider,
		Board:      boardStoreFromURL(attentionURL), // closes a settled answer's card
		A2A:        a2aManager,
		Spawner:    tabSpawner,
		// The operator's spawn mode: SUPERVISOR_SPAWN_MODE, then `spawn.mode` in
		// ~/.config/claude-supervisor/config.json. Without it every spawn that
		// omits `interactive` opens a tab regardless of the configured mode.
		SpawnMode:  pkg.NewSpawnModeSourcesReader("", nil),
		Vaults:     vaults,
		OwnVault:   ownVault,
		Tabs:       tabs,
		PaneJoiner: pkg.NewWeztermPaneJoiner(""),
		Now:        now,
		Caps:       caps,
		// The id → name join send_agent_message needs: it holds the session id,
		// the caller's `SendMessage` takes the registry name, and this maps one to the other.
		Registry: registry,
		// The same lock set the REST and /mcp faces take, so a mode change refuses
		// with `running a sequence` instead of queuing on this face only.
		Locks: locks,
		// The same census GET /api/1.0/managers serves, as the manager_census tool.
		Census: newManagerCensus(registry),
		// The append-only switch history; without it every reply says `recorded: false`.
		PermissionModeLog: pkg.NewPermissionModeLog("", now),
		// Answer-path guard on the live spawn path: spawn_agent refuses a headless
		// spawn from a session whose probe reads non-OK (its parks would die).
		Scripts: pkg.ExecScriptRunner{}, AnswerPathScript: openPaths.answerPath,
		PermissionTierScript: expandHome(pkg.DefaultPermissionTierScript),
		// Persist an operator-tier refusal against the park it refused, so the timeout
		// denial can name its cause rather than returning one sentence for a refused
		// park and one that reached nobody.
		TierRefusalRecorder: &pkg.FileRefusalRecorder{Path: pkg.TierRefusalRecordPath("")},
		// The expected manager tier for a worker's park: answer_permission records
		// which tier must answer and whether the caller is it (observation, not a
		// gate — see RosterToolServer.AnswerTierScript).
		AnswerTierScript: expandHome(pkg.DefaultAnswerTierScript),
		// The vault-cli bind of a spawned session to its task: spawn_agent writes the
		// spawned id onto the task it was given, honouring vault-cli's ownership rule.
		Runner: pkg.ExecCommandRunner{},
		// The hold store restart_session refuses on. Without it the held-session
		// refusal could never fire and a held session would be killed.
		Hold: pkg.NewKeepaliveHold(keepaliveScript("session-holds.py")),
	}
}

// mountOpenSurface wires the one open operation onto both its surfaces.
//
// POST /api/1.0/open and the open_rows MCP tool share the same pkg.OpenSurface,
// so they decode, validate, open and marshal through the same code and cannot
// drift (AC4). The contract is docs/open-endpoint.md.
func mountOpenSurface(
	mux *http.ServeMux,
	rosterServer *pkg.RosterToolServer,
	tabs pkg.TabClient,
	registry pkg.SessionRegistry,
	vaults pkg.VaultLister,
	caps pkg.SpawnCaps,
	ledger pkg.LedgerReader,
	now libtime.CurrentDateTimeGetter,
	paths openScriptPaths,
	families []pkg.FamilyConfig,
) (pkg.OpenExecutor, pkg.StallClocksReader) {
	// One progress clock per family, shared by that family's flagged tick and by
	// the open executor: a resume through either must clear the same instance, or
	// the other's in-memory copy writes the cleared entry straight back.
	stalls := pkg.NewStallClocks(families)
	opener := pkg.NewOpenTabOpener(
		tabs, registry, vaults, caps, ledger, pkg.ExecScriptRunner{}, now,
		paths.managerLauncher, paths.topicSpawn,
		// No exit recorder: the daemon ships no copy of the script, and an empty
		// path omits the hook rather than naming one that does not exist.
		"",
		// Stamps a goal manager's page at open time, before its start commands
		// run, so a start command that never lands cannot cost the stamp.
		pkg.NewVaultCLIPageBinder(pkg.ExecCommandRunner{}),
	)
	executor := pkg.NewOpenExecutor(pkg.OpenExecutorDeps{
		Vaults:           vaults,
		OwnVault:         rosterServer.OwnVault,
		Registry:         registry,
		Panes:            pkg.NewWeztermPaneJoiner(""),
		RoleMap:          pkg.NewRoleMapReader(""),
		Tabs:             tabs,
		TabOpener:        opener,
		Headless:         rosterServer,
		Runner:           pkg.ExecCommandRunner{},
		Park:             pkg.NewSweepGateParkReader("", now),
		Scripts:          pkg.ExecScriptRunner{},
		AnswerPathScript: paths.answerPath,
		Stall:            stalls,
	})
	surface := &pkg.OpenSurface{Executor: executor, Vaults: vaults}
	rosterServer.Open = surface
	// The REST half of the one open operation; contract: docs/open-endpoint.md.
	mux.Handle("/api/1.0/open", handler.Open(surface))
	return executor, stalls
}

// newA2AManager builds the A2A spawn targets: docker and k8s workers, created on
// an a2a-worker-controller.
//
// A configuration that cannot be read disables the tools rather than failing the
// daemon — a daemon with no controller is a daemon whose local work still runs.
func newA2AManager(ctx context.Context) *a2a.Manager {
	a2aConfig, err := a2a.LoadConfig(context.Background(), "")
	if err != nil {
		log.Printf("WARNING: A2A spawn targets disabled: %v", err)
		a2aConfig = a2a.Config{}
	}
	pushRegistry := a2a.NewPushRegistry("host.docker.internal")
	manager := a2a.NewManager(a2a.NewClient(a2a.NewID), pushRegistry, a2aConfig)
	// ⚠️ THE MAC CANNOT ACCEPT AN INBOUND CONNECTION FROM THE CLUSTER, so a
	// cluster worker's push is pulled from an in-cluster relay instead. No relay
	// configured means no cluster status channel, and the spawn still works.
	if tunnel, tunnelErr := a2a.NewTunnel(
		a2aConfig.RelayURL, a2aConfig.RelaySecret, pushRegistry,
	); tunnelErr == nil {
		go tunnel.Run(ctx)
	}
	return manager
}

// startFleetPusherJobs runs the wake tick and its watchdog in-process.
//
// Both are interval jobs over the same heartbeat file: the tick stamps it before
// any work, the watchdog reports when it ages. Neither runs a model turn — this is
// the cheap layer, and `/supervisor:fleet-triage` (a model round) is deliberately
// not on it.
func startFleetPusherJobs(
	ctx context.Context,
	registry pkg.SessionRegistry,
	attentionURL string,
	heartbeatPath string,
	tickInterval time.Duration,
	watchInterval time.Duration,
	watchMaxAge time.Duration,
	now libtime.CurrentDateTimeGetter,
	families []pkg.FamilyConfig,
	sessions pkg.SessionStore,
) {
	tabs := pkg.NewTabClient("")
	store := pkg.NewBoardStore(attentionURL, nil)

	if tickInterval > 0 {
		pusher := newFleetPusher(registry, tabs, store, now)
		pusher.Families = pusherFamilies(families)
		pusher.VaultOf = sessionVault(sessions)
		pusher.HeartbeatPath = heartbeatPath
		pusher.Interval = tickInterval
		// ⚠️ The long-running job's whole purpose is to TYPE. `Send` defaults to
		// false so the one-shot probe is a dry run unless `--send`, but without
		// this line the daemon's tick would inherit that default and never deliver
		// anything — a permanent dry run with a healthy-looking log line.
		pusher.Send = true
		go func() {
			if err := pusher.Run(ctx); err != nil && ctx.Err() == nil {
				log.Printf("fleet pusher stopped: %v", err)
			}
		}()
	} else {
		log.Printf("fleet pusher disabled (--fleet-pusher-interval=%s)", tickInterval)
	}

	if watchInterval > 0 {
		watch := &pkg.FleetPusherWatch{
			HeartbeatPath: heartbeatPath,
			Now:           now,
			MaxAge:        watchMaxAge,
			Poster:        pkg.NewAttentionPoster(attentionURL, nil),
			Cards:         pkg.NewBoardCardLookup(store),
			Interval:      watchInterval,
		}
		go func() {
			if err := watch.Run(ctx); err != nil && ctx.Err() == nil {
				log.Printf("fleet pusher watch stopped: %v", err)
			}
		}()
	} else {
		log.Printf("fleet pusher watch disabled (--fleet-pusher-watch-interval=%s)", watchInterval)
	}
}

// newFleetPusher builds the wake tick with the live fleet's collaborators.
func newFleetPusher(
	registry pkg.SessionRegistry,
	tabs pkg.TabClient,
	store pkg.BoardStore,
	now libtime.CurrentDateTimeGetter,
) *pkg.FleetPusher {
	return &pkg.FleetPusher{
		Registry: registry,
		Joiner:   pkg.NewWeztermPaneJoiner(""),
		Tabs:     tabs,
		Cards:    pkg.NewBoardOpenCards(store),
		Subject:  pkg.NewSubjectStateReader("", "", now),
		Anchors: pkg.VaultAPIAnchorReader{
			Client: pkg.HTTPVaultAPIClient{BaseURL: *flaggedTickVaultAPIURL},
		},
		Now:         now,
		SelfSession: os.Getenv("CLAUDE_CODE_SESSION_ID"),
		SelfPane:    os.Getenv("WEZTERM_PANE"),
	}
}

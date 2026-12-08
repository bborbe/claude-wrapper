// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sweepgate

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

const (
	// DefaultInterval is how often a sweep tick runs.
	//
	// 15 minutes is the bound the fleet's liveness expectation is written in, the
	// same reasoning DefaultFlaggedTickInterval records: a row that goes dark must
	// be back inside one tick, not inside one model round.
	DefaultInterval = 15 * time.Minute

	// DefaultReadTimeout bounds one read of the tracked set.
	//
	// 25 minutes is deliberately larger than the tick interval. The loop is
	// sequential, so an overrun delays the next tick rather than overlapping it,
	// and a slow read is a liveness delay while a killed read is a tick that did
	// nothing at all. The bound exists to abandon a hung read, never a slow one.
	DefaultReadTimeout = 25 * time.Minute
)

// Config is one sweep gate's configuration.
//
// The vault is a required constructor argument and is never defaulted; no vault
// path is hardcoded anywhere in this package.
type Config struct {
	Vault string
	// SessionProjectDir is the directory this vault's sessions run in when it is
	// not the vault itself — vault-cli config's `session_project_dir`. Every
	// `seibert-*` vaults name one shared directory, because the cc-seibert*
	// launchers cd there rather than into the vault they serve, so an
	// unregistered manager of this vault legitimately runs outside it.
	//
	// Empty means "no widening": a cwd outside the vault is then still withheld,
	// which is the single-vault default and the behaviour every non-seibert vault
	// keeps.
	SessionProjectDir string
	// SiblingVaults are the other vault roots this daemon serves whose sessions
	// run from the same SessionProjectDir.
	//
	// A shared project dir is not a vault binding: the cwd says "some vault in
	// this family" and nothing more. A sibling holding a page with the arm's slug
	// makes the arm ambiguous, and unregisteredSubject refuses rather than ticking
	// another vault's page.
	SiblingVaults []string
	// OutputDir is where this gate writes its own per-subject files — the digest,
	// the tick frame, the rows and the card payload. Empty means StateDir.
	//
	// A consolidated daemon sets one per family. Those files are keyed by subject
	// slug alone, so two gates ticking the same slug from different vaults would
	// overwrite each other's digest on every pass — and a digest that flips is a
	// verdict change, which fires the manager wake every tick. The arm markers
	// stay in StateDir: they are machine-global by design, and each gate must read
	// the whole store to withhold another vault's arms.
	OutputDir string
	// Subject is the single subject a one-shot mode runs against.
	Subject string
	// Subjects are the subjects the daemon tick always covers. With Armed unset,
	// an empty list disables the daemon tick.
	Subjects []string
	// Armed adds, on every pass, each subject a live manager has armed a loop
	// for (ArmedSubjects). Without it a manager armed outside Subjects is never
	// ticked, and the tick is its loop's only wake source.
	Armed bool
	// newlyArmed marks a per-subject config the pass derived from an arm that the
	// previous pass did not see. Its tick may be a baseline that wakes nobody —
	// see TickRunner.baselineTick.
	newlyArmed bool
	// transcripts is the pass's one listing of TranscriptDir, set by PrepareShared.
	// Nil means "glob per session", which is what every unshared caller gets.
	transcripts transcriptIndex
	// Source overrides the vault snapshotter. Nil means "build the real vault
	// snapshotter from this config"; a test sets it to drive every mode without
	// a vault.
	Source           Snapshotter
	StateDir         string
	SettledDir       string
	FeedDir          string
	HoldsPath        string
	PredispatchDir   string
	WorkerManagerDir string
	RegistryDir      string
	HeartbeatDir     string
	ToolMarkerDir    string
	TranscriptDir    string
	StoreURL         string
	Now              libtime.CurrentDateTimeGetter
	Interval         time.Duration
	ReadTimeout      time.Duration
	Logf             func(format string, args ...any)
	// WakeCmd is the command the daemon runs on a verdict change (ExitChange) —
	// manager-wake.py, which types a wake prompt into the subject's manager pane.
	// Empty disables the wake: the tick then only logs the change, as before.
	WakeCmd []string
	// SnapshotQuarantined reports that the tick moved an unparseable fleet
	// snapshot aside and rebuilt it — the daemon wires it to an attention card.
	// It is called once per quarantine, by the one process whose rename
	// succeeded. Nil means the quarantine is named on stderr only.
	SnapshotQuarantined func(ctx context.Context, quarantinedPath string) error
}

// outputDir is where this gate writes its own per-subject files.
//
// StateDir is the fallback so a single-vault daemon keeps writing exactly where it
// always did; a consolidated daemon sets OutputDir per family.
func (c Config) outputDir() string {
	if strings.TrimSpace(c.OutputDir) != "" {
		return c.OutputDir
	}
	return c.StateDir
}

// Validate reports whether the required fields are set.
//
// A missing vault is an error naming the field; it is never defaulted. A
// one-shot mode requires its single Subject; the daemon path carries Subjects
// instead and each of those must be non-empty.
func (c Config) Validate(ctx context.Context) error {
	if c.Vault == "" {
		return errors.Errorf(ctx, "config: Vault is required")
	}
	if len(c.Subjects) > 0 {
		for _, subject := range c.Subjects {
			if strings.TrimSpace(subject) == "" {
				return errors.Errorf(ctx, "config: Subjects contains an empty subject")
			}
		}
		return nil
	}
	if c.Subject == "" {
		return errors.Errorf(ctx, "config: Subject is required")
	}
	return nil
}

// WithDefaults fills every empty field.
//
// Precedence for each directory or URL is: the explicit Config field, then its
// SWEEP_GATE_* environment variable, then the built-in default. The vault and
// subject are never defaulted.
func (c Config) WithDefaults(ctx context.Context) (Config, error) {
	var err error
	if c.StateDir, err = resolveDir(ctx, c.StateDir, "SWEEP_GATE_STATE_DIR",
		".claude", "state", "sweep-gate"); err != nil {
		return Config{}, err
	}
	if c.SettledDir, err = resolveDir(ctx, c.SettledDir, "SWEEP_GATE_SETTLED_DIR",
		".claude", "state", "sweep-gate-settled"); err != nil {
		return Config{}, err
	}
	if c.FeedDir, err = resolveDir(ctx, c.FeedDir, "SWEEP_GATE_FEED_DIR",
		".claude", "state", "attention"); err != nil {
		return Config{}, err
	}
	if c.HoldsPath, err = resolveDir(ctx, c.HoldsPath, "SWEEP_GATE_HOLDS",
		".claude", "state", "session-holds.json"); err != nil {
		return Config{}, err
	}
	if c.PredispatchDir, err = resolveDir(ctx, c.PredispatchDir, "SWEEP_GATE_PREDISPATCH_DIR",
		".claude", "state", "manager-predispatch"); err != nil {
		return Config{}, err
	}
	if c.WorkerManagerDir, err = resolveDir(ctx, c.WorkerManagerDir,
		"SWEEP_GATE_WORKER_MANAGER_DIR", ".claude", "state", "worker-manager"); err != nil {
		return Config{}, err
	}
	if c.RegistryDir, err = resolveDir(ctx, c.RegistryDir, "",
		".claude", "sessions"); err != nil {
		return Config{}, err
	}
	if c.ToolMarkerDir, err = resolveDir(ctx, c.ToolMarkerDir,
		"SWEEP_GATE_TOOL_MARKER_DIR", ".claude", "state", "attention"); err != nil {
		return Config{}, err
	}
	if c.TranscriptDir, err = resolveDir(ctx, c.TranscriptDir,
		"SWEEP_GATE_TRANSCRIPT_DIR", ".claude", "projects"); err != nil {
		return Config{}, err
	}
	if c.HeartbeatDir, err = resolveHeartbeatDir(ctx, c.HeartbeatDir); err != nil {
		return Config{}, err
	}
	if c.StoreURL = resolveStoreURL(c.StoreURL); c.StoreURL == "" {
		c.StoreURL = "http://localhost:18080"
	}
	if c.Now == nil {
		c.Now = libtime.NewCurrentDateTime()
	}
	if c.Interval <= 0 {
		c.Interval = DefaultInterval
	}
	if c.ReadTimeout <= 0 {
		c.ReadTimeout = DefaultReadTimeout
	}
	if c.Logf == nil {
		c.Logf = log.Printf
	}
	return c, nil
}

// resolveDir applies the explicit -> env -> home-relative-default precedence.
func resolveDir(ctx context.Context, explicit, envKey string, defaultParts ...string) (
	string, error,
) {
	if explicit != "" {
		return expandHome(ctx, explicit)
	}
	if envKey != "" {
		if value := os.Getenv(envKey); value != "" {
			return expandHome(ctx, value)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.Wrapf(ctx, err, "resolve home dir failed")
	}
	parts := append([]string{home}, defaultParts...)
	return filepath.Join(parts...), nil
}

// expandHome resolves a leading `~` with os.UserHomeDir, the way
// pkg/subject_state.go does. It never uses os.ExpandEnv on a path.
func expandHome(ctx context.Context, path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.Wrapf(ctx, err, "resolve home dir failed")
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}

// resolveHeartbeatDir applies the explicit -> SWEEP_GATE_HEARTBEAT_DIR ->
// SUPERVISOR_HEARTBEAT_DIR -> XDG/default precedence the reference uses.
func resolveHeartbeatDir(ctx context.Context, explicit string) (string, error) {
	if explicit != "" {
		return expandHome(ctx, explicit)
	}
	if value := os.Getenv("SWEEP_GATE_HEARTBEAT_DIR"); value != "" {
		return expandHome(ctx, value)
	}
	if value := os.Getenv("SUPERVISOR_HEARTBEAT_DIR"); value != "" {
		return expandHome(ctx, value)
	}
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", errors.Wrapf(ctx, err, "resolve home dir failed")
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "claude-supervisor", "live"), nil
}

// resolveStoreURL applies the explicit -> SWEEP_GATE_STORE_URL ->
// ATTENTION_STORE_URL precedence, returning "" when none is set.
func resolveStoreURL(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if value := os.Getenv("SWEEP_GATE_STORE_URL"); value != "" {
		return value
	}
	return os.Getenv("ATTENTION_STORE_URL")
}

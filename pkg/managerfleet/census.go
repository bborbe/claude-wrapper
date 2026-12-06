// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package managerfleet

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"

	"github.com/bborbe/claude-wrapper/pkg"
	"github.com/bborbe/claude-wrapper/pkg/sweepgate"
)

// Row is one manager's census row.
type Row struct {
	SessionID string `json:"session_id"`
	// Name is the name the session registered under — its tab title.
	Name string `json:"name"`
	// Kind is `goal` or `topic`; empty only when the registration is unreadable.
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	// Vault is the registration's vault, folded to the live vault's name.
	Vault  string `json:"vault"`
	Bucket Bucket `json:"bucket"`
	// Reason is one short sentence saying why the row is in its bucket.
	Reason string `json:"reason"`
	Counts Counts `json:"counts"`
	// StateKey names the state the manager is in (see StateKey). Empty for an
	// UNRESOLVED row: a state that could not be read has no name.
	StateKey string `json:"state_key"`
	// Driven reports that the drive ledger holds this row's StateKey — the manager
	// was already driven in exactly this state. False for an UNRESOLVED row, and
	// false when the ledger cannot be read.
	Driven bool `json:"driven"`
	// Stopped reports a stand-down marker on the subject. It is not on the wire:
	// the bucket and its reason already say it. A consumer in this process that
	// must tell the deliberate stop from another wait reads it here.
	Stopped bool `json:"-"`
	// Wake is the instant a park of this manager would defer its subject to when
	// the request names none (see DefaultWake), RFC3339. Empty unless the row is in
	// a wait bucket.
	Wake string `json:"wake"`
	// ParkCount is how many times in a row this manager was parked in its current
	// state. Zero when it never was, when its state has moved since, and when the
	// park ledger cannot be read.
	ParkCount int `json:"park_count"`
	// SubjectDeferDateWire is the subject page's own `defer_date` — what the page
	// says NOW, where Wake is only what a park WOULD write. RFC3339 when the value
	// parses (a bare date is local midnight), the value as written when it does
	// not, and empty when the page carries none and for an UNRESOLVED row.
	SubjectDeferDateWire string `json:"subject_defer_date"`
	// Open is the subject's non-terminal tracked tasks — the waits. Not on the
	// wire; the park reads them to date the wake and to word its card.
	Open []TaskFacts `json:"-"`
	// SubjectDeferDate is the subject page's own `defer_date`, as written. Not on
	// the wire; it is what a refused park restores.
	SubjectDeferDate string `json:"-"`
	// SubjectFlagged reports the operator's flag on the subject page. Not on the
	// wire; it decides whether anything reopens a parked manager.
	SubjectFlagged bool `json:"-"`
}

// BucketCounts is how many managers each bucket holds.
type BucketCounts struct {
	Working      int `json:"working"`
	WaitOperator int `json:"wait_operator"`
	WaitExternal int `json:"wait_external"`
	ReadyClose   int `json:"ready_close"`
	Unresolved   int `json:"unresolved"`
}

// Report is one census: every live manager, exactly one bucket each.
type Report struct {
	// GeneratedAt is the instant the census read the clock, RFC3339.
	GeneratedAt string `json:"generated_at"`
	// Managers is sorted by subject, then session id. Never null.
	Managers []Row        `json:"managers"`
	Counts   BucketCounts `json:"counts"`
}

// Census builds the per-manager lifecycle census. It is read-only: it writes no
// state, wakes no session and closes nothing.
type Census struct {
	registry pkg.SessionRegistry
	vaults   pkg.VaultLister
	base     sweepgate.Config
	now      libtime.CurrentDateTimeGetter
}

// NewCensus creates a Census.
//
// registry lists the live sessions and vaults resolves a registration's vault
// name to its directory. base supplies the state directories the sweep gate
// reads; an empty one takes the gate's own defaults. Its Vault, Subject and clock
// are ignored: the vault and subject come from each registration, and the clock
// is now, read once per census so every row is classified at one instant.
func NewCensus(
	registry pkg.SessionRegistry,
	vaults pkg.VaultLister,
	base sweepgate.Config,
	now libtime.CurrentDateTimeGetter,
) *Census {
	return &Census{registry: registry, vaults: vaults, base: base, now: now}
}

// Serve returns the census as the JSON document both faces answer with, so
// `GET /api/1.0/managers` and the `manager_census` tool cannot drift.
func (c *Census) Serve(ctx context.Context) ([]byte, error) {
	report, err := c.Run(ctx)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "run manager census")
	}
	body, err := json.Marshal(report)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "marshal manager census")
	}
	return body, nil
}

// Run enumerates the live managers and buckets each one.
//
// A manager that cannot be read is an UNRESOLVED row, not an error: one bad
// registration must not hide the rest of the fleet. The error return is for the
// sources the whole census stands on — the session registry and the state
// directories — where an empty answer would read as "no managers".
//
// One census lists and reads each vault's `25 Tasks/` once, however many
// managers that vault holds.
func (c *Census) Run(ctx context.Context) (Report, error) {
	stamp := c.now.Now()
	cfg, err := c.config(ctx, stamp)
	if err != nil {
		return Report{}, errors.Wrapf(ctx, err, "configure the census")
	}
	managers, err := Enumerate(ctx, c.registry, cfg.WorkerManagerDir)
	if err != nil {
		return Report{}, errors.Wrapf(ctx, err, "enumerate live managers")
	}
	reader := &subjectReader{
		cfg:    cfg,
		now:    stamp.Time(),
		shared: sweepgate.NewSharedReads(),
		states: pkg.NewSubjectStateReader(cfg.WorkerManagerDir, cfg.StateDir, cfg.Now),
	}
	reader.vaultPaths, reader.vaultsErr = c.vaultPaths(ctx)
	// Probe every vault root once, before the per-manager reads. A daemon that
	// cannot read its vaults would otherwise report one unreadable manager per
	// row, which is the same daemon-wide fault reported N times.
	if reader.vaultsErr == nil {
		if err := pkg.ProbeVaults(ctx, probeVaults(reader.vaultPaths)); err != nil {
			return Report{}, errors.Wrapf(ctx, err, "daemon-unreadable")
		}
	}

	report := Report{
		GeneratedAt: stamp.Time().Format(time.RFC3339),
		Managers:    make([]Row, 0, len(managers)),
	}
	for _, manager := range managers {
		if err := ctx.Err(); err != nil {
			// A partial census would read as complete; refuse it whole.
			return Report{}, errors.Wrapf(ctx, err, "manager census abandoned")
		}
		input := reader.input(ctx, manager)
		if err := ctx.Err(); err != nil {
			// A cancel during this manager's reads fails them, and the failure
			// would read as an UNRESOLVED row. It is the census that was cut short.
			return Report{}, errors.Wrapf(ctx, err, "manager census abandoned")
		}
		verdict := BucketFor(input)
		row := Row{
			SessionID: manager.SessionID,
			Name:      manager.Name,
			Kind:      manager.Kind,
			Subject:   manager.Subject,
			Vault:     manager.Vault,
			Bucket:    verdict.Bucket,
			Reason:    verdict.Reason,
			Counts:    verdict.Counts,
		}
		if verdict.Bucket != BucketUnresolved {
			row.Stopped = input.Stopped
			row.StateKey = StateKey(verdict.Bucket, input.Tasks)
			row.Driven = driven(ctx, cfg.StateDir, row)
			row.Open = openTasks(input.Tasks)
			row.SubjectDeferDate = input.SubjectDeferDate
			row.SubjectDeferDateWire = input.SubjectDeferDate
			if instant, ok := deferInstant(input.SubjectDeferDate); ok {
				row.SubjectDeferDateWire = instant.Format(time.RFC3339)
			}
			row.SubjectFlagged = input.SubjectFlagged
			row.ParkCount = parkCount(ctx, cfg.StateDir, row)
			if isWaitBucket(verdict.Bucket) {
				wake, _, _ := parkWake(stamp.Time(), row, nil)
				row.Wake = wake.Format(time.RFC3339)
			}
		}
		report.Managers = append(report.Managers, row)
		report.Counts.add(verdict.Bucket)
	}
	return report, nil
}

// config resolves the state directories the census reads, with the clock frozen
// at stamp so every read of one pass sees one instant.
func (c *Census) config(ctx context.Context, stamp libtime.DateTime) (sweepgate.Config, error) {
	base := c.base
	base.Now = libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return stamp })
	cfg, err := base.WithDefaults(ctx)
	if err != nil {
		return sweepgate.Config{}, errors.Wrapf(ctx, err, "resolve the census state directories")
	}
	return cfg, nil
}

// driven reports whether the drive ledger holds the row's current state key.
//
// The census only reports, so an unreadable ledger reads as not driven here. The
// drive itself reads the ledger again and refuses on an unreadable one.
func driven(ctx context.Context, stateDir string, row Row) bool {
	path, err := DriveLedgerPath(ctx, stateDir, row.Kind, row.Subject)
	if err != nil {
		return false
	}
	record, found, err := ReadDriveRecord(ctx, path)
	return err == nil && found && record.StateKey == row.StateKey
}

// add counts one row into its bucket.
func (b *BucketCounts) add(bucket Bucket) {
	switch bucket {
	case BucketWorking:
		b.Working++
	case BucketWaitOperator:
		b.WaitOperator++
	case BucketWaitExternal:
		b.WaitExternal++
	case BucketReadyClose:
		b.ReadyClose++
	case BucketUnresolved:
		b.Unresolved++
	}
}

// vaultPaths maps every configured vault's lowercased name to its directory —
// the spelling sweepgate.VaultName folds a registration's vault to.
func (c *Census) vaultPaths(ctx context.Context) (map[string]string, error) {
	if c.vaults == nil {
		return nil, errors.Errorf(ctx, "no vault lister is wired")
	}
	vaults, err := c.vaults.List(ctx)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "list configured vaults")
	}
	paths := make(map[string]string, len(vaults))
	for _, vault := range vaults {
		if vault.Name == "" || vault.Path == "" {
			continue
		}
		paths[strings.ToLower(vault.Name)] = vault.Path
	}
	return paths, nil
}

// probeVaults turns the census's folded name → path map into the list the vault
// probe reads. Only the path is load-bearing; the name is what a failure quotes.
func probeVaults(paths map[string]string) []pkg.Vault {
	vaults := make([]pkg.Vault, 0, len(paths))
	for name, path := range paths {
		vaults = append(vaults, pkg.Vault{Name: name, Path: path})
	}
	return vaults
}

// subjectReader gathers the facts BucketFor reduces, for the managers of one
// census. It holds the pass's shared reads, so it lives exactly as long as one
// Run.
type subjectReader struct {
	cfg        sweepgate.Config
	now        time.Time
	shared     *sweepgate.SharedReads
	states     pkg.SubjectStateReader
	vaultPaths map[string]string
	vaultsErr  error
}

// input reads one manager's subject into the reduction's input.
//
// Every read that fails ends here with Unreadable set and nothing else decided:
// the subject page's status is not consulted over unreadable tasks, and a missing
// marker is never inferred from a failed stat.
func (r *subjectReader) input(ctx context.Context, manager Manager) Input {
	in := Input{Kind: manager.Kind}
	unreadable := func(reason string) Input {
		in.Unreadable = reason
		return in
	}
	if manager.Unreadable != "" {
		return unreadable(manager.Unreadable)
	}
	if manager.Subject == "" {
		return unreadable("manager registration names no subject")
	}
	vault, reason := r.vaultPath(manager.Vault)
	if reason != "" {
		return unreadable(reason)
	}
	if err := r.shared.CheckTasks(ctx, vault); err != nil {
		return unreadable("tasks of vault " + manager.Vault + " could not be read: " + err.Error())
	}
	branch, _, err := sweepgate.ResolveSubject(ctx, vault, manager.Subject)
	if err != nil {
		return unreadable("subject does not resolve in vault " + manager.Vault + ": " + err.Error())
	}
	if branch != manager.Kind {
		return unreadable("registered as a " + manager.Kind + " but the page is a " + branch)
	}
	page, err := subjectPage(ctx, vault, manager.Kind, manager.Subject)
	if err != nil {
		return unreadable(manager.Kind + " page could not be read: " + err.Error())
	}
	state, _, err := r.states.State(ctx, manager.SessionID)
	if err != nil {
		return unreadable("stand-down marker could not be read: " + err.Error())
	}
	cfg := r.cfg
	cfg.Vault, cfg.Subject = vault, manager.Subject
	prepared, err := sweepgate.PrepareShared(ctx, cfg, r.shared)
	if err != nil {
		return unreadable("tracked tasks could not be read: " + err.Error())
	}
	in.SubjectStatus = strings.Trim(page.Status, `'"`)
	in.SubjectDeferDate = page.DeferDate
	in.SubjectFlagged = page.OperatorFlagged
	in.Stopped = state == pkg.SubjectStateStopped
	in.Tasks = make([]TaskFacts, 0, len(prepared.Tasks))
	for _, task := range prepared.Tasks {
		in.Tasks = append(in.Tasks, FactsOf(r.now, prepared.Holds, task))
	}
	return in
}

// vaultPath resolves a folded vault name to its directory, or says why it cannot.
func (r *subjectReader) vaultPath(name string) (path string, reason string) {
	if r.vaultsErr != nil {
		return "", "configured vaults could not be listed"
	}
	path, ok := r.vaultPaths[name]
	if !ok {
		return "", fmt.Sprintf("vault %q is not a configured vault", name)
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return "", "vault " + name + " has no readable directory"
	}
	return path, ""
}

// subjectPage reads the subject page's own frontmatter through the sweep gate's
// page parser: its `status`, its `defer_date` and the operator's flag. A page with
// no frontmatter reads as the zero page — the empty status, which no rule matches.
//
// The subject has already passed sweepgate.ResolveSubject, which refuses a name
// that would traverse a path.
func subjectPage(ctx context.Context, vault, kind, subject string) (sweepgate.Task, error) {
	folder := "24 Goals"
	if kind == KindTopic {
		folder = "23 Topics"
	}
	path := filepath.Join(vault, folder, subject+".md")
	raw, err := os.ReadFile(path) //nolint:gosec // a configured vault plus a subject ResolveSubject validated
	if err != nil {
		return sweepgate.Task{}, errors.Wrapf(ctx, err, "read subject page %s", path)
	}
	page, _ := sweepgate.ParseTask(subject, string(raw), time.Time{})
	return page, nil
}

// openTasks returns the non-terminal tasks, in the order given.
func openTasks(tasks []TaskFacts) []TaskFacts {
	open := make([]TaskFacts, 0, len(tasks))
	for _, task := range tasks {
		if task.Class != ClassTerminal {
			open = append(open, task)
		}
	}
	return open
}

// isWaitBucket reports the two buckets a manager waits in.
func isWaitBucket(bucket Bucket) bool {
	return bucket == BucketWaitOperator || bucket == BucketWaitExternal
}

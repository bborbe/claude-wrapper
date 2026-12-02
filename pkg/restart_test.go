// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// restartArgs marshals one restart_session argument set.
func restartArgs(args map[string]any) json.RawMessage {
	body, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	return body
}

var _ = ginkgo.Describe("restartSession refusals", func() {
	var ctx context.Context

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
	})

	ginkgo.It("refuses an id the registry does not list as unknown-session-id", func() {
		server := &RosterToolServer{Registry: &fakeRegistry{}}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "missing",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.HavePrefix(RestartRefusalUnknownSessionID))
	})

	ginkgo.It("refuses two registry entries for one id as ambiguous-pid", func() {
		server := &RosterToolServer{Registry: &fakeRegistry{live: []RegistryEntry{
			{PID: 11, SessionID: "s1", Status: "idle"},
			{PID: 12, SessionID: "s1", Status: "idle"},
		}}}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.HavePrefix(RestartRefusalAmbiguousPID))
	})

	ginkgo.It("refuses a mid-turn target as busy-target", func() {
		server := &RosterToolServer{Registry: &fakeRegistry{live: []RegistryEntry{
			{PID: 11, SessionID: "s1", Status: "busy"},
		}}}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.HavePrefix(RestartRefusalBusyTarget))
	})

	ginkgo.It("lifts busy-target for a caller that allows the lapse, and nothing else", func() {
		ledger := &fakeLedger{rows: []LedgerRow{
			{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent},
		}}
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 11, SessionID: "s1", Status: "busy"},
			}},
			Ledger:      ledger,
			KillProcess: func(int) error { return nil },
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id":       "s1",
			"allow_busy_lapse": true,
			"prompt":           "continue",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).NotTo(gomega.HavePrefix(RestartRefusalBusyTarget))
	})

	ginkgo.It("refuses a held session as held-session", func() {
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 11, SessionID: "s1", Status: "idle"},
			}},
			Hold: func(context.Context, string) (HoldState, error) { return HoldHeld, nil },
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.HavePrefix(RestartRefusalHeldSession))
	})

	ginkgo.It("refuses a session with no ledger row as role-undetermined", func() {
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 11, SessionID: "s1", Status: "idle"},
			}},
			Ledger: &fakeLedger{},
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.HavePrefix(RestartRefusalRoleUndetermined))
	})

	ginkgo.It("refuses a headless restart with no opening turn", func() {
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 11, SessionID: "s1", Status: "idle"},
			}},
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent},
			}},
			KillProcess: func(int) error { return nil },
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.ContainSubstring("requires `prompt`"))
	})

	ginkgo.It("refuses a restart that would load nothing newer than the session", func() {
		dir := ginkgo.GinkgoT().TempDir()
		old := filepath.Join(dir, "old")
		gomega.Expect(os.WriteFile(old, []byte("x"), 0o600)).To(gomega.Succeed())
		gomega.Expect(os.Chtimes(old, time.Unix(1000, 0), time.Unix(1000, 0))).To(gomega.Succeed())
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 11, SessionID: "s1", Status: "idle", Cwd: "/tmp"},
			}},
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent,
					SpawnedAt: "2026-01-01T00:00:00Z"},
			}},
			Supervisor:         &toolSupervisor{live: make(chan Event, 8)},
			LoadPathCandidates: func(context.Context, string) []string { return []string{old} },
			KillProcess:        func(int) error { return nil },
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"prompt":     "continue",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.HavePrefix(RestartRefusalStaleLoadPath))
	})

	ginkgo.It("refuses a mode override from an agent caller", func() {
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 11, SessionID: "s1", Status: "idle", Cwd: "/tmp"},
			}},
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent},
				{SessionID: "caller", Mode: SpawnModeHeadless, Role: RoleAgent},
			}},
			KillProcess: func(int) error { return nil },
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"mode":       RestartModeInteractive,
			"prompt":     "continue",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.HavePrefix(RestartRefusalOverrideNotPermitted))
	})

	ginkgo.It("allows a mode override from a manager caller", func() {
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 11, SessionID: "s1", Status: "idle", Cwd: "/tmp"},
			}},
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent},
				{SessionID: "caller", Mode: SpawnModeInteractive, Role: RoleManager},
			}},
			KillProcess: func(int) error { return nil },
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"mode":       RestartModeInteractive,
			"prompt":     "continue",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).NotTo(gomega.HavePrefix(RestartRefusalOverrideNotPermitted))
	})

	ginkgo.It("skips stale-load-path for a mode override", func() {
		dir := ginkgo.GinkgoT().TempDir()
		old := filepath.Join(dir, "old")
		gomega.Expect(os.WriteFile(old, []byte("x"), 0o600)).To(gomega.Succeed())
		gomega.Expect(os.Chtimes(old, time.Unix(1000, 0), time.Unix(1000, 0))).To(gomega.Succeed())
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 11, SessionID: "s1", Status: "idle", Cwd: "/tmp"},
			}},
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent,
					SpawnedAt: "2026-01-01T00:00:00Z"},
				{SessionID: "caller", Mode: SpawnModeInteractive, Role: RoleManager},
			}},
			Supervisor:         &toolSupervisor{live: make(chan Event, 8)},
			LoadPathCandidates: func(context.Context, string) []string { return []string{old} },
			KillProcess:        func(int) error { return nil },
		}
		// A mode override changes what the session is, so "nothing would load
		// differently" is false: the restart must get past stale-load-path. It may
		// still fail later in the resume (this fake wires no spawner), but never as
		// stale-load-path.
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"mode":       RestartModeInteractive,
			"prompt":     "continue",
		}), "caller")
		if err != nil {
			gomega.Expect(err.Error()).NotTo(gomega.HavePrefix(RestartRefusalStaleLoadPath))
		}
	})

	ginkgo.It("reports a failed kill instead of resuming", func() {
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 11, SessionID: "s1", Status: "idle", Cwd: "/tmp"},
			}},
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent},
			}},
			Supervisor:  &toolSupervisor{live: make(chan Event, 8)},
			KillProcess: func(int) error { return errors.New(ctx, "EPERM") },
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"prompt":     "continue",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.ContainSubstring("kill pid 11 failed"))
	})

	ginkgo.It("kills the registry pid before resuming", func() {
		var killed []int
		supervisor := &toolSupervisor{live: make(chan Event, 8)}
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 4242, SessionID: "s1", Status: "idle", Cwd: "/tmp"},
			}},
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent},
			}},
			Supervisor: supervisor,
			KillProcess: func(pid int) error {
				killed = append(killed, pid)
				return nil
			},
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"prompt":     "continue",
		}), "caller")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(killed).To(gomega.Equal([]int{4242}))
		gomega.Expect(supervisor.spawned).To(gomega.HaveLen(1))
	})
})

// fakeRestartSpawner records the tab request a restart made.
type fakeRestartSpawner struct {
	request TabSpawnRequest
	called  bool
}

func (f *fakeRestartSpawner) Spawn(
	_ context.Context,
	request TabSpawnRequest,
) (*TabSpawnResult, error) {
	f.called = true
	f.request = request
	return &TabSpawnResult{SessionID: request.Resume, PaneID: "p1", TabName: "t"}, nil
}

var _ = ginkgo.Describe("restartSession resume paths", func() {
	var ctx context.Context

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
	})

	ginkgo.It("refuses an absent resume of a session the registry still names", func() {
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 11, SessionID: "s1", Status: "idle", Cwd: "/tmp"},
			}},
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent, Cwd: "/tmp"},
			}},
			Supervisor:  &toolSupervisor{live: make(chan Event, 8)},
			KillProcess: func(int) error { return nil },
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"absent":     true,
			"prompt":     "continue",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.HavePrefix(RestartRefusalNotAbsent))
	})

	ginkgo.It("refuses an absent resume with no ledger row", func() {
		server := &RosterToolServer{
			Ledger:     &fakeLedger{},
			Supervisor: &toolSupervisor{live: make(chan Event, 8)},
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"absent":     true,
			"prompt":     "continue",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.HavePrefix(RestartRefusalUnknownSessionID))
	})

	ginkgo.It("resumes an absent session from its ledger row without killing anything", func() {
		var killed []int
		supervisor := &toolSupervisor{live: make(chan Event, 8)}
		server := &RosterToolServer{
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent,
					Label: "task", Cwd: "/tmp"},
			}},
			Supervisor:  supervisor,
			KillProcess: func(pid int) error { killed = append(killed, pid); return nil },
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"absent":     true,
			"prompt":     "continue",
		}), "caller")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(killed).To(gomega.BeEmpty())
		gomega.Expect(supervisor.spawned).To(gomega.HaveLen(1))
	})

	ginkgo.It("refuses an absent resume of a held session as held-session", func() {
		// A held session that has exited leaves no registry entry, so absence alone
		// must not release the hold: the operator's hold outlives the process.
		server := &RosterToolServer{
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent, Cwd: "/tmp"},
			}},
			Hold:       func(context.Context, string) (HoldState, error) { return HoldHeld, nil },
			Supervisor: &toolSupervisor{live: make(chan Event, 8)},
		}
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"absent":     true,
			"prompt":     "continue",
		}), "caller")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.HavePrefix(RestartRefusalHeldSession))
	})

	ginkgo.It("builds an agent's opening turn from the task that claims its session", func() {
		dir, err := os.MkdirTemp("", "restart-prompt-*")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		ginkgo.DeferCleanup(func() { _ = os.RemoveAll(dir) })
		gomega.Expect(os.MkdirAll(filepath.Join(dir, "25 Tasks"), 0o700)).To(gomega.Succeed())
		gomega.Expect(os.WriteFile(
			filepath.Join(dir, "25 Tasks", "Fix the Thing.md"),
			[]byte("---\nclaude_session_id: s1\nstatus: in_progress\n---\n"),
			0o600,
		)).To(gomega.Succeed())
		supervisor := &toolSupervisor{live: make(chan Event, 8)}
		server := &RosterToolServer{
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent,
					Label: "task", Cwd: "/tmp"},
			}},
			Vaults:      &fakeVaults{vaults: []Vault{{Name: "v", Path: dir}}},
			Supervisor:  supervisor,
			KillProcess: func(int) error { return nil },
		}
		// No caller prompt: the wrapper resolves the task by session id itself.
		_, err = server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"absent":     true,
		}), "caller")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(supervisor.sent).
			To(gomega.ContainElement(`/vault-cli:work-on-task "Fix the Thing"`))
	})

	ginkgo.It("leaves a manager's opening turn to the caller", func() {
		dir, err := os.MkdirTemp("", "restart-prompt-*")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		ginkgo.DeferCleanup(func() { _ = os.RemoveAll(dir) })
		gomega.Expect(os.MkdirAll(filepath.Join(dir, "25 Tasks"), 0o700)).To(gomega.Succeed())
		gomega.Expect(os.WriteFile(
			filepath.Join(dir, "25 Tasks", "Manage the Thing.md"),
			[]byte("---\nclaude_session_id: s1\nstatus: in_progress\n---\n"),
			0o600,
		)).To(gomega.Succeed())
		server := &RosterToolServer{
			Vaults: &fakeVaults{vaults: []Vault{{Name: "v", Path: dir}}},
		}
		// A manager's subject is only the caller's to resolve, so the auto-built
		// prompt must not be invented for it.
		prompt := server.restartPrompt(ctx, restartSessionArgs{SessionID: "s1"},
			restartPlan{role: RoleManager})
		gomega.Expect(prompt).To(gomega.BeEmpty())
	})

	ginkgo.It("resumes the session headless through the supervisor", func() {
		supervisor := &toolSupervisor{live: make(chan Event, 8)}
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 11, SessionID: "s1", Status: "idle", Cwd: "/tmp"},
			}},
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent, Label: "task"},
			}},
			Supervisor:  supervisor,
			KillProcess: func(int) error { return nil },
		}
		out, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"prompt":     "continue",
		}), "caller")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(out).To(gomega.ContainSubstring("resumed_from"))
		gomega.Expect(supervisor.spawned).To(gomega.HaveLen(1))
		gomega.Expect(supervisor.spawned[0].Resume).To(gomega.Equal("s1"))
	})

	ginkgo.It("resumes a tab with the operator override and the resumed id", func() {
		spawner := &fakeRestartSpawner{}
		server := &RosterToolServer{
			Registry: &fakeRegistry{live: []RegistryEntry{
				{PID: 11, SessionID: "s1", Status: "idle", Cwd: "/tmp"},
			}},
			Ledger: &fakeLedger{rows: []LedgerRow{
				{SessionID: "s1", Mode: SpawnModeHeadless, Role: RoleAgent, Label: "task"},
			}},
			Spawner:     spawner,
			KillProcess: func(int) error { return nil },
		}
		// The empty caller is the operator's own route, the only MCP-external caller
		// allowed to override Rule 2 without a manager/human role.
		_, err := server.restartSession(ctx, restartArgs(map[string]any{
			"session_id": "s1",
			"mode":       RestartModeInteractive,
			"prompt":     "continue",
		}), "")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(spawner.called).To(gomega.BeTrue())
		gomega.Expect(spawner.request.Resume).To(gomega.Equal("s1"))
		gomega.Expect(spawner.request.AllowAgentTab).To(gomega.BeTrue())
		gomega.Expect(spawner.request.ModeSource).To(gomega.Equal(RestartModeSourceOverride))
	})
})

var _ = ginkgo.Describe("resolveRestartMode", func() {
	var ctx context.Context

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
	})

	ginkgo.It("carries the recorded mode when the caller asks for carried", func() {
		mode, source, err := resolveRestartMode(ctx, RestartModeCarried, SpawnModeHeadless, RoleAgent)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(mode).To(gomega.Equal(SpawnModeHeadless))
		gomega.Expect(source).To(gomega.Equal(RestartModeSourceCarried))
	})

	ginkgo.It("treats an explicit headless as an override", func() {
		mode, source, err := resolveRestartMode(ctx, RestartModeHeadless, SpawnModeInteractive, RoleManager)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(mode).To(gomega.Equal(SpawnModeHeadless))
		gomega.Expect(source).To(gomega.Equal(RestartModeSourceOverride))
	})

	ginkgo.It("treats an explicit interactive as an override", func() {
		mode, source, err := resolveRestartMode(ctx, RestartModeInteractive, SpawnModeHeadless, RoleAgent)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(mode).To(gomega.Equal(SpawnModeInteractive))
		gomega.Expect(source).To(gomega.Equal(RestartModeSourceOverride))
	})

	ginkgo.It("falls back to the role's mode when the row records none", func() {
		mode, source, err := resolveRestartMode(ctx, "", "", RoleManager)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(mode).To(gomega.Equal(SpawnModeInteractive))
		gomega.Expect(source).To(gomega.Equal(RestartModeSourceCarried))
	})

	ginkgo.It("refuses an unknown mode", func() {
		_, _, err := resolveRestartMode(ctx, "sideways", SpawnModeHeadless, RoleAgent)
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(strings.Contains(err.Error(), "not a restart mode")).To(gomega.BeTrue())
	})
})

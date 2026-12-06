// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("row state", func() {
	// The three precedence cases, in order. Each is one entry here and one test in
	// the table below, because the order IS the contract: a live session decides
	// before any hold.
	ginkgo.DescribeTable("precedence",
		func(in RowStateInput, wantState RowState, wantReason string) {
			state, reason := ClassifyRowState(in)
			gomega.Expect(state).To(gomega.Equal(wantState))
			gomega.Expect(reason).To(gomega.Equal(wantReason))
		},
		ginkgo.Entry("case 0: an opened row is running with no probe",
			RowStateInput{Opened: true, Reason: "blocked"},
			RowStateRunning, rowReasonOpened),
		ginkgo.Entry("case 0: a nudged row is running with no probe",
			RowStateInput{Nudged: true},
			RowStateRunning, rowReasonNudged),
		ginkgo.Entry("case 1: a live row that changed is running even while held",
			RowStateInput{Reason: reasonProgressStalled, Live: true, ChangedInWindow: true},
			RowStateRunning, rowReasonLiveProgress),
		ginkgo.Entry("case 2: a live row that did not change is broken",
			RowStateInput{Reason: reasonNotAbsent, Live: true, ChangedInWindow: false},
			RowStateBroken, rowReasonLiveNoChange),
		ginkgo.Entry("case 3: no live session — the hold reason decides",
			RowStateInput{Reason: reasonProgressStalled},
			RowStateBroken, reasonProgressStalled),
		ginkgo.Entry("a foreign-vault row is excluded from this loop's count",
			RowStateInput{ForeignVault: true},
			RowStateExcluded, reasonForeignVault),
	)

	// One entry per mapping row recorded in the task's `# Progress`. A new reason
	// string in the tick needs an entry here, or it lands in the default `broken`
	// arm unexamined.
	ginkgo.DescribeTable("the reason → state mapping",
		func(in RowStateInput, wantState RowState, wantReason string) {
			state, reason := ClassifyRowState(in)
			gomega.Expect(state).To(gomega.Equal(wantState))
			gomega.Expect(reason).To(gomega.Equal(wantReason))
		},
		ginkgo.Entry("a future defer_date is waiting",
			RowStateInput{Deferred: true}, RowStateWaiting, "deferred"),
		ginkgo.Entry("a non-terminal blocker is waiting",
			RowStateInput{Reason: reasonBlocked, BlockedNonTerminal: true},
			RowStateWaiting, reasonBlocked),
		ginkgo.Entry("an aborted or missing blocker is broken",
			RowStateInput{Reason: reasonBlocked, BlockedNonTerminal: false},
			RowStateBroken, "blocked-never-clears"),
		ginkgo.Entry("a broken blocker names the blocker and why it cannot clear",
			RowStateInput{
				Reason:             reasonBlocked,
				BlockedNonTerminal: false,
				BlockedNeverClears: `"Backstop Epoch Scan" is aborted`,
			},
			RowStateBroken,
			`blocked-never-clears: "Backstop Epoch Scan" is aborted`),
		ginkgo.Entry("parked-on-card is waiting on the operator",
			RowStateInput{Reason: string(ParkedOnCard)},
			RowStateWaitingOnOperator, string(ParkedOnCard)),
		ginkgo.Entry("parked-on-pr is waiting",
			RowStateInput{Reason: string(ParkedOnPR)}, RowStateWaiting, string(ParkedOnPR)),
		ginkgo.Entry("parked-on-host is waiting",
			RowStateInput{Reason: string(ParkedOnHost)}, RowStateWaiting, string(ParkedOnHost)),
		ginkgo.Entry("parked-until is waiting",
			RowStateInput{Reason: string(ParkedUntil)}, RowStateWaiting, string(ParkedUntil)),
		// The open endpoint's refusals reach the tick as `<reason>: <message>`
		// (recordOpenVerdict), never bare — so these entries use that real shape. A
		// bare-string entry would pass while the live path misclassified the row.
		ginkgo.Entry("an open in flight is waiting",
			RowStateInput{Reason: "in-flight: another open of this row is running"},
			RowStateWaiting, "in-flight: another open of this row is running"),
		ginkgo.Entry("a park on a .sleeping window is waiting",
			RowStateInput{Reason: `parked: "Row" is parked: row.sleeping 2026-12-29 — open it with force: true to override`},
			RowStateWaiting, `parked: "Row" is parked: row.sleeping 2026-12-29 — open it with force: true to override`),
		ginkgo.Entry("a park on a future defer_date is waiting",
			RowStateInput{Reason: `parked: "Row" is parked: defer_date 2026-12-20 — open it with force: true to override`},
			RowStateWaiting, `parked: "Row" is parked: defer_date 2026-12-20 — open it with force: true to override`),
		ginkgo.Entry("a park on a .stopped marker is broken",
			RowStateInput{Reason: `parked: "Row" is parked: goal--row.stopped 2026-10-28 — open it with force: true to override`},
			RowStateBroken, `parked: "Row" is parked: goal--row.stopped 2026-10-28 — open it with force: true to override`),
		ginkgo.Entry("a park whose marker could not be read is broken — fail closed",
			RowStateInput{Reason: `parked: read park state for "Row" failed: permission denied`},
			RowStateBroken, `parked: read park state for "Row" failed: permission denied`),
		ginkgo.Entry("another open-endpoint refusal is broken",
			RowStateInput{Reason: "target-unsupported: cluster target is not served locally"},
			RowStateBroken, "target-unsupported: cluster target is not served locally"),
		ginkgo.Entry("awaiting approval with a card is waiting on the operator",
			RowStateInput{Reason: reasonAwaitingApproval, CardOpen: true},
			RowStateWaitingOnOperator, reasonAwaitingApproval),
		ginkgo.Entry("awaiting approval with no card is broken",
			RowStateInput{Reason: reasonAwaitingApproval, CardOpen: false},
			RowStateBroken, reasonAwaitingApproval+"-uncarded"),
		ginkgo.Entry("progress-stalled is broken — the stall card is not an operator wait",
			RowStateInput{Reason: reasonProgressStalled},
			RowStateBroken, reasonProgressStalled),
		ginkgo.Entry("caps refused is broken — no row-level observable",
			RowStateInput{Reason: reasonCapsRefused + ": maxConcurrent reached"},
			RowStateBroken, reasonCapsRefused+": maxConcurrent reached"),
		ginkgo.Entry("unconsidered is broken",
			RowStateInput{Reason: reasonUnconsidered}, RowStateBroken, reasonUnconsidered),
		ginkgo.Entry("row budget is broken",
			RowStateInput{Reason: reasonRowBudget}, RowStateBroken, reasonRowBudget),
		ginkgo.Entry("recently-spawned with no live session is broken",
			RowStateInput{Reason: reasonRecentlySpawned},
			RowStateBroken, reasonRecentlySpawned),
		ginkgo.Entry("stopped is broken",
			RowStateInput{Reason: reasonStopped}, RowStateBroken, reasonStopped),
		ginkgo.Entry("an agent-set flag is broken",
			RowStateInput{Reason: "agent-set-flag"}, RowStateBroken, "agent-set-flag"),
		ginkgo.Entry("an unrecorded provenance is broken",
			RowStateInput{Reason: "flag-provenance-unrecorded"},
			RowStateBroken, "flag-provenance-unrecorded"),
		ginkgo.Entry("chain-unreadable is broken",
			RowStateInput{Reason: reasonChainUnreadable},
			RowStateBroken, reasonChainUnreadable),
		ginkgo.Entry("indeterminate is broken",
			RowStateInput{Reason: reasonIndeterminate}, RowStateBroken, reasonIndeterminate),
		ginkgo.Entry("a parked probe error is broken",
			RowStateInput{Reason: string(ParkedOnPR) + ": probe error"},
			RowStateBroken, string(ParkedOnPR)+": probe error"),
		ginkgo.Entry("an eligible row that was not opened is broken, not silently dropped",
			RowStateInput{}, RowStateBroken, "eligible-but-not-opened"),
	)

	ginkgo.Describe("counts", func() {
		ginkgo.It("sum to the number of counted rows, excluding foreign-vault rows", func() {
			entries := []RowStateEntry{
				{Key: "a", State: RowStateRunning},
				{Key: "b", State: RowStateRunning},
				{Key: "c", State: RowStateWaitingOnOperator},
				{Key: "d", State: RowStateWaiting},
				{Key: "e", State: RowStateBroken},
				{Key: "f", State: RowStateExcluded},
			}
			counts := AggregateRowStates(entries)
			gomega.Expect(counts.Total()).To(gomega.Equal(5))
			gomega.Expect(counts.Running).To(gomega.Equal(2))
			gomega.Expect(counts.Broken).To(gomega.Equal(1))
		})

		ginkgo.It("name only the broken rows on the card", func() {
			entries := []RowStateEntry{
				{Key: "a", State: RowStateRunning},
				{Key: "b", State: RowStateBroken, Reason: reasonProgressStalled},
				{Key: "c", State: RowStateWaiting},
			}
			broken := BrokenEntries(entries)
			gomega.Expect(broken).To(gomega.HaveLen(1))
			gomega.Expect(broken[0].Key).To(gomega.Equal("b"))
		})

		ginkgo.It("print every state on the line, including a zero", func() {
			gomega.Expect(formatRowStateCounts(RowStateCounts{Running: 3, Broken: 0})).
				To(gomega.Equal("running=3,waiting-on-operator=0,waiting=0,broken=0"))
		})
	})

	ginkgo.Describe("the live change check", func() {
		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

		ginkgo.It("treats a live goal as running however long its reading has stood still", func() {
			// A goal has no progress clock at all: ProgressHash and Met come from
			// taskFields, which reads a TASK's record endpoint. Judging a goal by
			// "unchanged for the window" would report every live manager as broken
			// once the daemon had known it for 30 minutes.
			tick := &FlaggedTick{Logf: func(string, ...any) {}}
			change := newRowStateChangeTracker("")
			goal := FlaggedRow{Kind: "goal", Vault: "private-personal", Name: "g"}
			gomega.Expect(tick.liveRowChanged(goal, now, change)).To(gomega.BeTrue())
			gomega.Expect(tick.liveRowChanged(goal, now.Add(time.Hour), change)).To(gomega.BeTrue())
		})

		ginkgo.It("treats a live topic the same way", func() {
			tick := &FlaggedTick{Logf: func(string, ...any) {}}
			change := newRowStateChangeTracker("")
			topic := FlaggedRow{Kind: "topic", Vault: "private-personal", Name: "t"}
			gomega.Expect(tick.liveRowChanged(topic, now.Add(2*time.Hour), change)).
				To(gomega.BeTrue())
		})

		ginkgo.It("still reports a TASK with no progress for the window as not changed", func() {
			tick := &FlaggedTick{Logf: func(string, ...any) {}}
			change := newRowStateChangeTracker("")
			task := FlaggedRow{
				Kind: "task", Vault: "private-personal", Name: "t",
				ProgressHash: "h1", Met: "2/5",
			}
			gomega.Expect(tick.liveRowChanged(task, now, change)).To(gomega.BeTrue())
			gomega.Expect(tick.liveRowChanged(task, now.Add(31*time.Minute), change)).
				To(gomega.BeFalse())
		})
	})

	ginkgo.Describe("the change clock", func() {
		var (
			dir   string
			now   time.Time
			clock *rowStateChangeTracker
		)

		ginkgo.BeforeEach(func() {
			dir = ginkgo.GinkgoT().TempDir()
			now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
			clock = newRowStateChangeTracker(dir)
		})

		ginkgo.It("reports a first sighting as changed, so a restart cannot invent broken rows", func() {
			gomega.Expect(clock.Changed("row", "h1", now, 30*time.Minute)).To(gomega.BeTrue())
		})

		ginkgo.It("reports a new reading as changed", func() {
			clock.Changed("row", "h1", now, 30*time.Minute)
			gomega.Expect(clock.Changed("row", "h2", now.Add(time.Minute), 30*time.Minute)).
				To(gomega.BeTrue())
		})

		ginkgo.It("reports an unchanged reading inside the window as changed", func() {
			clock.Changed("row", "h1", now, 30*time.Minute)
			gomega.Expect(clock.Changed("row", "h1", now.Add(29*time.Minute), 30*time.Minute)).
				To(gomega.BeTrue())
		})

		ginkgo.It("reports an unchanged reading past the window as not changed", func() {
			clock.Changed("row", "h1", now, 30*time.Minute)
			gomega.Expect(clock.Changed("row", "h1", now.Add(31*time.Minute), 30*time.Minute)).
				To(gomega.BeFalse())
		})

		ginkgo.It("survives a restart by reading its file back", func() {
			clock.Changed("row", "h1", now, 30*time.Minute)
			gomega.Expect(filepath.Join(dir, rowStateChangeFileName)).To(gomega.BeAnExistingFile())
			reloaded := newRowStateChangeTracker(dir)
			gomega.Expect(reloaded.Changed("row", "h1", now.Add(31*time.Minute), 30*time.Minute)).
				To(gomega.BeFalse())
		})

		ginkgo.It("keeps an unwritable directory working in memory", func() {
			readOnly := newRowStateChangeTracker(filepath.Join(dir, "missing"))
			gomega.Expect(readOnly.Changed("row", "h1", now, 30*time.Minute)).To(gomega.BeTrue())
		})
	})

	ginkgo.Describe("the progress reading", func() {
		ginkgo.It("moves when a box is ticked, even with an unchanged Progress body", func() {
			before := FlaggedRow{ProgressHash: "same", Met: "3/8"}
			after := FlaggedRow{ProgressHash: "same", Met: "4/8"}
			gomega.Expect(progressReading(before)).NotTo(gomega.Equal(progressReading(after)))
		})

		ginkgo.It("does not move on a metrics_sessions append, which leaves both fields alone", func() {
			before := FlaggedRow{ProgressHash: "same", Met: "3/8"}
			after := FlaggedRow{ProgressHash: "same", Met: "3/8"}
			gomega.Expect(progressReading(before)).To(gomega.Equal(progressReading(after)))
		})
	})

	ginkgo.DescribeTable("which tick reasons mean a live session",
		func(reason string, want bool) {
			gomega.Expect(isLiveReason(reason)).To(gomega.Equal(want))
		},
		ginkgo.Entry("not-absent", reasonNotAbsent, true),
		ginkgo.Entry("not-absent-dead", reasonNotAbsentDead, true),
		// The open endpoint found the recorded session live, or a manager chain is
		// live: a running manager must not be counted broken on its hold.
		ginkgo.Entry("already-live", reasonAlreadyLive, true),
		ginkgo.Entry("recently-spawned is NOT live — liveness ran first and found none",
			reasonRecentlySpawned, false),
		ginkgo.Entry("blocked", reasonBlocked, false),
	)

	ginkgo.Describe("the deferred read", func() {
		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

		ginkgo.It("counts a future defer_date as deferred", func() {
			gomega.Expect(deferInFuture(now, "2026-12-20")).To(gomega.BeTrue())
		})

		ginkgo.It("does not count a past defer_date — the tick's own query returns it", func() {
			gomega.Expect(deferInFuture(now, "2026-12-01")).To(gomega.BeFalse())
		})

		ginkgo.It("does not invent a deferred row from an unreadable date", func() {
			gomega.Expect(deferInFuture(now, "not-a-date")).To(gomega.BeFalse())
			gomega.Expect(deferInFuture(now, "")).To(gomega.BeFalse())
		})

		ginkgo.It("reads an RFC3339 stamp, not only a bare date", func() {
			gomega.Expect(deferInFuture(now, "2026-12-20T09:00:00Z")).To(gomega.BeTrue())
		})

		ginkgo.It("still runs the live check for a deferred row that has a session", func() {
			// The date says when the row was meant to start, not whether something is
			// already working on it — so case 1 outranks the deferred arm.
			state, _ := ClassifyRowState(RowStateInput{
				Deferred: true, Live: true, ChangedInWindow: true,
			})
			gomega.Expect(state).To(gomega.Equal(RowStateRunning))
		})

		ginkgo.It("reports a deferred row with a stuck live session as broken", func() {
			state, _ := ClassifyRowState(RowStateInput{
				Deferred: true, Live: true, ChangedInWindow: false,
			})
			gomega.Expect(state).To(gomega.Equal(RowStateBroken))
		})
	})

	ginkgo.Describe("the blocker probe", func() {
		var statuses map[string]string

		ginkgo.BeforeEach(func() {
			statuses = map[string]string{
				vaultSubjectKey("personal", "task", "live-blocker"):    "in_progress",
				vaultSubjectKey("personal", "task", "done-blocker"):    "completed",
				vaultSubjectKey("personal", "task", "aborted-blocker"): "aborted",
			}
		})

		ginkgo.It("does not call a row unresolvable when its blocker is in progress", func() {
			detail, dead := blockersUnresolvable(
				[]string{"live-blocker"}, "personal", "task", statuses)
			gomega.Expect(dead).To(gomega.BeFalse())
			gomega.Expect(detail).To(gomega.BeEmpty())
		})

		ginkgo.It("names the blocker and the reason it cannot clear when aborted", func() {
			detail, dead := blockersUnresolvable(
				[]string{"aborted-blocker"}, "personal", "task", statuses)
			gomega.Expect(dead).To(gomega.BeTrue())
			gomega.Expect(detail).To(gomega.Equal(`"aborted-blocker" is aborted`))
		})

		ginkgo.It("names the missing title when the blocker resolves to no task", func() {
			detail, dead := blockersUnresolvable(
				[]string{"[[No-Such-Task]]"}, "personal", "task", statuses)
			gomega.Expect(dead).To(gomega.BeTrue())
			gomega.Expect(detail).To(gomega.Equal(`"No-Such-Task" resolves to no task`))
		})

		ginkgo.It("never calls a goal or topic unresolvable", func() {
			detail, dead := blockersUnresolvable(
				[]string{"no-such-task"}, "personal", "goal", statuses)
			gomega.Expect(dead).To(gomega.BeFalse())
			gomega.Expect(detail).To(gomega.BeEmpty())
		})
	})

	ginkgo.Describe("reason entries", func() {
		ginkgo.It("keep the whole tail, so a caps error stays on the card", func() {
			key, reason, ok := strings.Cut("personal/task/x: caps refused: maxConcurrent", ": ")
			gomega.Expect(ok).To(gomega.BeTrue())
			gomega.Expect(key).To(gomega.Equal("personal/task/x"))
			gomega.Expect(reason).To(gomega.Equal("caps refused: maxConcurrent"))
		})

		ginkgo.It("index a skipped row's reason by its key", func() {
			gomega.Expect(reasonByKey([]string{"a: blocked", "b: deferred"})).
				To(gomega.Equal(map[string]string{"a": "blocked", "b": "deferred"}))
		})
	})

	// The wiring from a source-built FlaggedRow into the classified reason. The
	// producer (blockersUnresolvable) and the consumer (classifyHeldRow) are each
	// tested alone; this drives one row through the seam between them, so a field
	// dropped in classifyRowStates cannot leave the suite green.
	ginkgo.Describe("the row-to-reason wiring", func() {
		ginkgo.It("carries the blocker detail into the classified reason", func() {
			tick := &FlaggedTick{CacheDir: ginkgo.GinkgoT().TempDir()}
			rows := []FlaggedRow{{
				Vault:               "personal",
				Kind:                "task",
				Name:                "held-row",
				BlockedBy:           []string{"[[Backstop Epoch Scan]]"},
				BlockedUnresolvable: true,
				BlockedNeverClears:  `"Backstop Epoch Scan" is aborted`,
				// The classifier counts FLAGGED rows only (an unflagged row is
				// excluded, never classified), and every row the tick hands it from
				// the eligible query is flagged.
				Flag: true,
			}}
			result := &FlaggedTickResult{
				Skipped: []string{"personal/task/held-row: blocked"},
			}

			entries := tick.classifyRowStates(context.Background(), rows, result, time.Now())

			gomega.Expect(entries).To(gomega.HaveLen(1))
			gomega.Expect(entries[0].State).To(gomega.Equal(RowStateBroken))
			gomega.Expect(entries[0].Reason).To(gomega.Equal(
				`blocked-never-clears: "Backstop Epoch Scan" is aborted`))
		})
	})

	ginkgo.Describe("the snapshot", func() {
		ginkgo.It("reports no snapshot before the first tick, so a reader cannot see a false zero", func() {
			tick := &FlaggedTick{OwnVault: DaemonVault{Name: "private-personal"}}
			snapshot, ok := tick.FlaggedStates()
			gomega.Expect(ok).To(gomega.BeFalse())
			gomega.Expect(snapshot.Family).To(gomega.Equal("private-personal"))
		})

		ginkgo.It("serves the stored tick and is not changed by a later edit to the caller's slice", func() {
			tick := &FlaggedTick{OwnVault: DaemonVault{Name: "private-personal"}}
			entries := []RowStateEntry{{Key: "a", State: RowStateBroken, Reason: "stopped"}}
			at := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
			tick.storeStates(entries, AggregateRowStates(entries), at)
			entries[0].State = RowStateRunning

			snapshot, ok := tick.FlaggedStates()
			gomega.Expect(ok).To(gomega.BeTrue())
			gomega.Expect(snapshot.TickedAt).To(gomega.Equal(at))
			gomega.Expect(snapshot.Total).To(gomega.Equal(1))
			gomega.Expect(snapshot.Counts.Broken).To(gomega.Equal(1))
			gomega.Expect(snapshot.Rows[0].State).To(gomega.Equal(RowStateBroken))
		})
	})

	ginkgo.It("leaves no state file behind when the directory is empty", func() {
		clock := newRowStateChangeTracker("")
		clock.Changed("row", "h1", time.Now(), time.Minute)
		_, err := os.Stat(rowStateChangeFileName)
		gomega.Expect(os.IsNotExist(err)).To(gomega.BeTrue())
	})
})

// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// fakeTaskSessionProbe serves a fixed live-name set to the tick.
type fakeTaskSessionProbe struct {
	names []string
	err   error
	calls int
}

func (p *fakeTaskSessionProbe) LiveNames(ctx context.Context) ([]string, error) {
	p.calls++
	return p.names, p.err
}

var _ = ginkgo.Describe("task spawn liveness", func() {
	now := time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC)
	stale := map[string]time.Time{labelKey("a task"): now.Add(-11 * time.Minute)}
	freshSpawn := map[string]time.Time{labelKey("a task"): now.Add(-1 * time.Minute)}

	ended := func(
		probe TaskSessionProbe,
		recent map[string]time.Time,
		row FlaggedRow,
		fresh bool,
	) bool {
		tick := &FlaggedTick{Logf: func(string, ...any) {}}
		tick.TaskSessions = probe
		return tick.taskSpawnEnded(row, recent, now, fresh, tick.taskSessionLiveness(context.Background()))
	}

	// SC1: a spawn that is no longer live is not held to the end of the window.
	// SC2: every case the duplicate-open guard exists for still holds.
	ginkgo.DescribeTable("only a provably ended spawn is admitted",
		func(
			probe TaskSessionProbe,
			recent map[string]time.Time,
			row FlaggedRow,
			fresh bool,
			want bool,
		) {
			gomega.Expect(ended(probe, recent, row, fresh)).To(gomega.Equal(want))
		},
		ginkgo.Entry("no live session and a stale spawn",
			&fakeTaskSessionProbe{}, stale, FlaggedRow{Name: "a task"}, true, true),
		ginkgo.Entry("no live session and no ledger entry at all — the measured case",
			&fakeTaskSessionProbe{}, map[string]time.Time{}, FlaggedRow{Name: "a task"}, true, true),
		ginkgo.Entry("a live session under the raw task name",
			&fakeTaskSessionProbe{names: []string{"a task"}}, stale, FlaggedRow{Name: "a task"}, true, false),
		ginkgo.Entry("a live session under the glyph tab title",
			&fakeTaskSessionProbe{names: []string{TabNameFor("a task")}}, stale,
			FlaggedRow{Name: "a task"}, true, false),
		ginkgo.Entry("a live session under a collision-suffixed tab title",
			&fakeTaskSessionProbe{names: []string{TabNameFor("a task") + " (2)"}}, stale,
			FlaggedRow{Name: "a task"}, true, false),
		ginkgo.Entry("a live session for a different task",
			&fakeTaskSessionProbe{names: []string{"another task"}}, stale,
			FlaggedRow{Name: "a task"}, true, true),
		ginkgo.Entry("the spawn is still inside the registration grace",
			&fakeTaskSessionProbe{}, freshSpawn, FlaggedRow{Name: "a task"}, true, false),
		ginkgo.Entry("the registry read failed",
			&fakeTaskSessionProbe{err: stderrors.New("boom")}, stale, FlaggedRow{Name: "a task"}, true, false),
		ginkgo.Entry("no probe is wired",
			nil, stale, FlaggedRow{Name: "a task"}, true, false),
		ginkgo.Entry("the row carries a session id",
			&fakeTaskSessionProbe{}, stale, FlaggedRow{Name: "a task", SessionID: "sid"}, true, false),
		ginkgo.Entry("the row is not a never-opened task",
			&fakeTaskSessionProbe{}, stale, FlaggedRow{Name: "a task"}, false, false),
	)

	// The admission is the same for both shapes; only a row that carried a spawn
	// record may be logged as a spawn that ended.
	ginkgo.DescribeTable("only a recorded spawn is logged as ended",
		func(recent map[string]time.Time, want []string) {
			var lines []string
			tick := &FlaggedTick{Logf: func(format string, args ...any) {
				lines = append(lines, fmt.Sprintf(format, args...))
			}}
			tick.TaskSessions = &fakeTaskSessionProbe{}
			admitted := tick.taskSpawnEnded(
				FlaggedRow{Name: "a task"}, recent, now, true,
				tick.taskSessionLiveness(context.Background()),
			)
			gomega.Expect(admitted).To(gomega.BeTrue())
			gomega.Expect(lines).To(gomega.Equal(want))
		},
		ginkgo.Entry("a stale recorded spawn", stale, []string{
			"flagged-tick: spawn ended row=a task — admitting past recently-spawned",
		}),
		ginkgo.Entry("a row that was never spawned", map[string]time.Time{}, []string(nil)),
	)

	ginkgo.Describe("the decision", func() {
		row := FlaggedRow{Name: "a task", Kind: "task", Liveness: "none", Branch: "create"}

		ginkgo.It("admits a stale spawn the probe proved gone", func() {
			reason, refused, skipped := decision(
				row, stale, livenessAbsent, now, true, false, true, nil, nil,
			)
			gomega.Expect(refused).To(gomega.BeFalse())
			gomega.Expect(skipped).To(gomega.BeFalse(), reason)
		})

		ginkgo.It("still holds the same row when the spawn is not proved gone", func() {
			reason, refused, skipped := decision(
				row, stale, livenessAbsent, now, true, false, false, nil, nil,
			)
			gomega.Expect(refused).To(gomega.BeFalse())
			gomega.Expect(skipped).To(gomega.BeTrue())
			gomega.Expect(reason).To(gomega.Equal(reasonRecentlySpawned))
		})
	})

	ginkgo.It("reads the registry once per tick, not once per row", func() {
		probe := &fakeTaskSessionProbe{names: []string{"a task", "another task"}}
		tick := &FlaggedTick{Logf: func(string, ...any) {}}
		tick.TaskSessions = probe
		taskLive := tick.taskSessionLiveness(context.Background())
		gomega.Expect(taskLive.has("a task")).To(gomega.BeTrue())
		gomega.Expect(taskLive.has("another task")).To(gomega.BeTrue())
		gomega.Expect(taskLive.has("gone")).To(gomega.BeFalse())
		gomega.Expect(probe.calls).To(gomega.Equal(1))
	})
})

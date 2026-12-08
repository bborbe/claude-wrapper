// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"os"
	"path/filepath"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// openResumeStallClocks returns a clock set holding ONE tracker over dir, keyed
// for the fixture's vault, so a spec can seed a stale window and read it back.
func openResumeStallClocks(dir string) (*StallClocks, *progressStallTracker) {
	tracker := newProgressStallTracker(dir)
	return &StallClocks{
		byFamily: map[string]ProgressStallClock{vaultFamily("v1"): tracker},
	}, tracker
}

// openResumeStallStamps reads the persisted clock file as the daemon writes it.
func openResumeStallStamps(dir string) map[string]progressStamp {
	body, err := os.ReadFile(filepath.Join(dir, progressStallFileName))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	stamps := map[string]progressStamp{}
	gomega.Expect(json.Unmarshal(body, &stamps)).To(gomega.Succeed())
	return stamps
}

var _ = ginkgo.Describe("a resume through the open endpoint resets the stall clock", func() {
	var (
		ctx context.Context
		now time.Time
		id  string
		dir string
		clk *progressStallTracker
		f   *openExecutorFixture
	)

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
		now = time.Date(2026, 12, 8, 11, 17, 26, 0, time.UTC)
		id = openExecTestUUID(7)
		dir = ginkgo.GinkgoT().TempDir()

		f = newOpenExecutorFixture()
		var clocks *StallClocks
		clocks, clk = openResumeStallClocks(dir)
		deps := f.deps()
		deps.Stall = clocks
		f.executor = NewOpenExecutor(deps)

		writeOpenPage(f.dir, openTaskTestFolder, "A",
			"role: agent", "claude_session_id: "+id)
	})

	ginkgo.It("deletes the entry a row carried into the resume", func() {
		signal := "h|1/3"
		// The row's clock started two days ago, which is past the threshold.
		gomega.Expect(clk.Stalled(id, signal, now.Add(-48*time.Hour))).To(gomega.BeFalse())
		gomega.Expect(clk.Stalled(id, signal, now)).To(gomega.BeTrue())
		gomega.Expect(openResumeStallStamps(dir)).To(gomega.HaveKey(id))

		verdicts := f.executor.OpenRequest(ctx, []OpenRow{openTaskRow("A")}, "caller-1")

		gomega.Expect(verdicts).To(gomega.HaveLen(1))
		gomega.Expect(verdicts[0].Branch).To(gomega.Equal(OpenBranchResume))
		gomega.Expect(verdicts[0].Path).To(gomega.Equal(OpenPathHeadless))
		gomega.Expect(verdicts[0].SessionID).To(gomega.Equal(id))

		// The entry is gone from the persisted clock, not merely re-stamped.
		gomega.Expect(openResumeStallStamps(dir)).NotTo(gomega.HaveKey(id))
		// And the unchanged signal now reads as a fresh window, not a stall.
		gomega.Expect(clk.Stalled(id, signal, now)).To(gomega.BeFalse())
	})

	ginkgo.It("keeps the clock when the resume is refused", func() {
		signal := "h|1/3"
		gomega.Expect(clk.Stalled(id, signal, now.Add(-48*time.Hour))).To(gomega.BeFalse())
		gomega.Expect(clk.Stalled(id, signal, now)).To(gomega.BeTrue())

		f.headless.err = stderrors.New("spawn refused")

		verdicts := f.executor.OpenRequest(ctx, []OpenRow{openTaskRow("A")}, "caller-1")

		gomega.Expect(verdicts).To(gomega.HaveLen(1))
		gomega.Expect(verdicts[0].Branch).To(gomega.Equal(OpenBranchRefused))
		// Nothing spawned, so the clock it was judged by must still stand.
		gomega.Expect(openResumeStallStamps(dir)).To(gomega.HaveKey(id))
		gomega.Expect(clk.Stalled(id, signal, now)).To(gomega.BeTrue())
	})

	// The goal manager's scenario: the run loop and the open path must read ONE
	// tracker. Two instances over one file would let the tick re-persist its stale
	// in-memory map and undo the executor's Reset — the reset would look applied
	// and be gone by the next tick. This asserts the executor's clear is visible
	// to the tick's own clock, which is only true when they share the instance.
	ginkgo.It("clears the clock the flagged tick reads", func() {
		clocks := NewStallClocks([]FamilyConfig{{
			Vault:    DaemonVault{Name: "v1"},
			StateDir: dir,
		}})
		deps := f.deps()
		deps.Stall = clocks
		f.executor = NewOpenExecutor(deps)

		tick := &FlaggedTick{Stall: clocks.For("v1")}
		signal := "h|1/3"
		tick.progressStallFor(ctx).Stalled(id, signal, now.Add(-48*time.Hour))
		gomega.Expect(tick.progressStallFor(ctx).Stalled(id, signal, now)).To(gomega.BeTrue())

		f.executor.OpenRequest(ctx, []OpenRow{openTaskRow("A")}, "caller-1")

		// The tick's clock, not a second one: the reset has to be visible here.
		gomega.Expect(tick.progressStallFor(ctx).Stalled(id, signal, now)).To(gomega.BeFalse())
	})
})

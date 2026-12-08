// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("a resume resets the stall clock", func() {
	var (
		ctx context.Context
		now time.Time
		dir string
	)

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
		now = time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
		dir = ginkgo.GinkgoT().TempDir()
	})

	ginkgo.It("clears a clock that predates the resume", func() {
		tracker := newProgressStallTracker(dir)
		signal := "h|1/3"
		// Prime the clock forty minutes back, so it is past the threshold.
		gomega.Expect(tracker.Stalled("k", signal, now.Add(-40*time.Minute))).To(gomega.BeFalse())
		gomega.Expect(tracker.Stalled("k", signal, now)).To(gomega.BeTrue())

		tracker.Reset("k")

		// The same unchanged signal must now read as a fresh window, not a stall.
		gomega.Expect(tracker.Stalled("k", signal, now)).To(gomega.BeFalse())
	})

	ginkgo.It("survives the resume: the clock is still armed afterwards", func() {
		tracker := newProgressStallTracker(dir)
		signal := "h|1/3"
		gomega.Expect(tracker.Stalled("k", signal, now.Add(-40*time.Minute))).To(gomega.BeFalse())

		tracker.Reset("k")
		gomega.Expect(tracker.Stalled("k", signal, now)).To(gomega.BeFalse())

		// A resume buys one fresh window, not a permanent bypass.
		gomega.Expect(tracker.Stalled("k", signal, now.Add(31*time.Minute))).To(gomega.BeTrue())
	})

	ginkgo.It("does not hold a resumed row on a clock it inherited", func() {
		tick := &FlaggedTick{CacheDir: dir}
		row := FlaggedRow{
			Kind: "task", Vault: "v", Name: "A", Phase: "execution",
			SessionID: "s1", ProgressHash: "h", Met: "1/3",
		}
		tick.progressStallFor(ctx).Stalled(row.Key(), row.ProgressHash+"|"+row.Met, now.Add(-40*time.Minute))

		// The resume clears the clock.
		tick.progressStallFor(ctx).Reset(row.Key())

		// Its session has an exit record, so the one-shot allowance does not apply:
		// the row is judged on the clock alone.
		reason, held := tick.progressStalledHold(ctx, row, now, false, map[string]struct{}{"s1": {}})
		gomega.Expect(held).To(gomega.BeFalse())
		gomega.Expect(reason).To(gomega.BeEmpty())
	})
})

var _ = ginkgo.Describe("the spent stall-resume allowance is persisted", func() {
	var dir string

	ginkgo.BeforeEach(func() {
		dir = ginkgo.GinkgoT().TempDir()
	})

	ginkgo.It("reloads a spent allowance from disk", func() {
		first := newStallResumeStore(dir)
		gomega.Expect(first.Spent("s1")).To(gomega.BeFalse())
		first.Spend("s1")

		// A successor process reads the same directory.
		second := newStallResumeStore(dir)
		gomega.Expect(second.Spent("s1")).To(gomega.BeTrue())
	})

	ginkgo.It("still grants a genuinely new session id its own pass", func() {
		first := newStallResumeStore(dir)
		first.Spend("s1")

		second := newStallResumeStore(dir)
		gomega.Expect(second.Spent("s2")).To(gomega.BeFalse(),
			"persisting removes the restart re-grant, not the grant")
	})

	ginkgo.It("keeps an empty dir in memory only", func() {
		store := newStallResumeStore("")
		store.Spend("s1")
		gomega.Expect(store.Spent("s1")).To(gomega.BeTrue())
	})
})

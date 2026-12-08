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

var _ = ginkgo.Describe("stall-free resume for a session with no exit record", func() {
	var (
		ctx  context.Context
		now  time.Time
		tick *FlaggedTick
		row  FlaggedRow
	)

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
		now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		// CacheDir must be set: the spent-allowance store persists beside the row
		// cache, so a zero value would read and write the host's real state dir and
		// leak an allowance from one run into the next.
		tick = &FlaggedTick{CacheDir: ginkgo.GinkgoT().TempDir()}
		row = FlaggedRow{
			Kind:         "task",
			Vault:        "v",
			Name:         "A",
			Phase:        "execution",
			SessionID:    "s1",
			ProgressHash: "h",
			Met:          "1/3",
		}
	})

	ginkgo.DescribeTable("stallResumeDue",
		func(sessionID string, dead []string, want bool) {
			ended := map[string]struct{}{}
			for _, id := range dead {
				ended[id] = struct{}{}
			}
			gomega.Expect(tick.stallResumeDue(ctx, sessionID, ended)).To(gomega.Equal(want))
		},
		ginkgo.Entry("a session with no exit record", "s1", []string{}, true),
		ginkgo.Entry("a session the ledger reports ended", "s1", []string{"s1"}, false),
		ginkgo.Entry("a row with no session", "", []string{}, false),
	)

	ginkgo.It("spends the allowance exactly once", func() {
		gomega.Expect(tick.stallResumeDue(ctx, "s1", map[string]struct{}{})).To(gomega.BeTrue())
		tick.rememberStallResume(ctx, "s1")
		gomega.Expect(tick.stallResumeDue(ctx, "s1", map[string]struct{}{})).To(gomega.BeFalse())
	})

	ginkgo.It("releases a stalled row once, then holds it on the next tick", func() {
		// Prime the clock so the row is already past the threshold.
		tick.progressStallFor(ctx).Stalled(row.Key(), row.ProgressHash+"|"+row.Met, now.Add(-40*time.Minute))

		reason, held := tick.progressStalledHold(ctx, row, now, false, map[string]struct{}{})
		gomega.Expect(held).To(gomega.BeFalse(), "the first tick must resume the row, not hold it")
		gomega.Expect(reason).To(gomega.BeEmpty())

		reason, held = tick.progressStalledHold(ctx, row, now, false, map[string]struct{}{})
		gomega.Expect(held).To(gomega.BeTrue(), "the allowance is one resume, not a permanent bypass")
		gomega.Expect(reason).To(gomega.Equal(reasonProgressStalled))
	})

	ginkgo.It("does not spend the allowance on a read-only caller", func() {
		tick.progressStallFor(ctx).Stalled(row.Key(), row.ProgressHash+"|"+row.Met, now.Add(-40*time.Minute))

		_, held := tick.progressStalledHold(ctx, row, now, true, map[string]struct{}{})
		gomega.Expect(held).To(gomega.BeFalse())

		// The tick still gets its resume: the GET must not have consumed it.
		_, held = tick.progressStalledHold(ctx, row, now, false, map[string]struct{}{})
		gomega.Expect(held).To(gomega.BeFalse())
	})

	ginkgo.It("holds a row whose session ended with an exit record", func() {
		tick.progressStallFor(ctx).Stalled(row.Key(), row.ProgressHash+"|"+row.Met, now.Add(-40*time.Minute))

		reason, held := tick.progressStalledHold(ctx, row, now, false, map[string]struct{}{"s1": {}})
		gomega.Expect(held).To(gomega.BeTrue())
		gomega.Expect(reason).To(gomega.Equal(reasonProgressStalled))
	})
})

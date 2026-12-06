// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("transient open retry", func() {
	ginkgo.DescribeTable("classifying a failure message",
		func(message string, want bool) {
			gomega.Expect(transientOpenFailure(message)).To(gomega.Equal(want))
		},
		ginkgo.Entry("a terminal that is not up yet", "could not open a tab", true),
		ginkgo.Entry("an unreachable attention store", "attention store unreachable", true),
		ginkgo.Entry("a refused connection", "dial tcp 127.0.0.1:18080: connection refused", true),
		ginkgo.Entry("an unavailable vault-api", "vault-api-unavailable", true),
		ginkgo.Entry("a permanent refusal", "spawn-refused: no slot", false),
		ginkgo.Entry("an unknown reason", "", false),
	)

	ginkgo.DescribeTable("parsing the disabled-row env value",
		func(raw string, want []string) {
			disabled := ParseOpenRetryDisabled(raw)
			gomega.Expect(disabled).To(gomega.HaveLen(len(want)))
			for _, key := range want {
				gomega.Expect(disabled).To(gomega.HaveKey(key))
			}
		},
		ginkgo.Entry("blank disables nothing", "", []string{}),
		ginkgo.Entry("one key", "v/task/A", []string{"v/task/A"}),
		ginkgo.Entry("keys are trimmed", " v/task/A , v/task/B ", []string{"v/task/A", "v/task/B"}),
		ginkgo.Entry("empty entries are dropped", "v/task/A,,", []string{"v/task/A"}),
	)

	ginkgo.Context("a transient failure", func() {
		var (
			tick   *FlaggedTick
			row    FlaggedRow
			result *FlaggedTickResult
		)

		ginkgo.BeforeEach(func() {
			tick = &FlaggedTick{}
			row = FlaggedRow{Vault: "v", Kind: "task", Name: "A"}
			result = &FlaggedTickResult{}
		})

		ginkgo.It("is retried on the first two ticks and named on the third", func() {
			for attempt := 1; attempt <= 2; attempt++ {
				result = &FlaggedTickResult{}
				tick.recordOpenFailure(row, "spawn failed", "could not open a tab", result)

				gomega.Expect(result.Refused).To(gomega.BeEmpty())
				gomega.Expect(result.Skipped).To(gomega.HaveLen(1))
				gomega.Expect(result.Skipped[0]).To(gomega.ContainSubstring(reasonTransientRetry))
				gomega.Expect(result.Skipped[0]).To(gomega.ContainSubstring("could not open a tab"))
			}

			result = &FlaggedTickResult{}
			tick.recordOpenFailure(row, "spawn failed", "could not open a tab", result)

			gomega.Expect(result.Skipped).To(gomega.BeEmpty())
			gomega.Expect(result.Refused).To(gomega.HaveLen(1))
			gomega.Expect(result.Refused[0]).To(gomega.ContainSubstring("could not open a tab"))
			gomega.Expect(result.Refused[0]).To(gomega.ContainSubstring("after 3 attempts"))
		})

		ginkgo.It("starts a fresh episode after a successful open", func() {
			tick.recordOpenFailure(row, "spawn failed", "could not open a tab", &FlaggedTickResult{})
			tick.recordOpenFailure(row, "spawn failed", "could not open a tab", &FlaggedTickResult{})
			tick.clearOpenRetry(row.Key())

			result = &FlaggedTickResult{}
			tick.recordOpenFailure(row, "spawn failed", "could not open a tab", result)

			gomega.Expect(result.Skipped).To(gomega.HaveLen(1))
			gomega.Expect(result.Skipped[0]).To(gomega.ContainSubstring("attempt 1 of"))
		})
	})

	ginkgo.Context("a permanent failure", func() {
		ginkgo.It("goes to the broken count on its first occurrence", func() {
			tick := &FlaggedTick{}
			row := FlaggedRow{Vault: "v", Kind: "task", Name: "A"}
			result := &FlaggedTickResult{}

			tick.recordOpenFailure(row, "spawn-refused", "no slot", result)

			gomega.Expect(result.Skipped).To(gomega.BeEmpty())
			gomega.Expect(result.Refused).To(gomega.HaveLen(1))
			gomega.Expect(result.Refused[0]).To(gomega.Equal("v/task/A: spawn-refused: no slot"))
		})
	})

	ginkgo.Context("a row whose retry is disabled", func() {
		ginkgo.It("goes to the broken count on its first transient failure", func() {
			tick := &FlaggedTick{
				OpenRetryDisabled: map[string]bool{"v/task/A": true},
			}
			row := FlaggedRow{Vault: "v", Kind: "task", Name: "A"}
			result := &FlaggedTickResult{}

			tick.recordOpenFailure(row, "spawn failed", "could not open a tab", result)

			gomega.Expect(result.Skipped).To(gomega.BeEmpty())
			gomega.Expect(result.Refused).To(gomega.HaveLen(1))
			gomega.Expect(result.Refused[0]).To(gomega.ContainSubstring("could not open a tab"))
		})

		ginkgo.It("leaves another row's retry alone", func() {
			tick := &FlaggedTick{
				OpenRetryDisabled: map[string]bool{"v/task/Other": true},
			}
			row := FlaggedRow{Vault: "v", Kind: "task", Name: "A"}
			result := &FlaggedTickResult{}

			tick.recordOpenFailure(row, "spawn failed", "could not open a tab", result)

			gomega.Expect(result.Refused).To(gomega.BeEmpty())
			gomega.Expect(result.Skipped).To(gomega.HaveLen(1))
		})
	})
})

// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sweepgate

import (
	"regexp"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("memoises the per-key frontmatter regexes", func() {
	ginkgo.It("returns the same regexp for a repeated pattern", func() {
		first := compiledCached(`(?m)^status:\s*(.*)$`)
		second := compiledCached(`(?m)^status:\s*(.*)$`)

		gomega.Expect(second).To(gomega.BeIdenticalTo(first))
	})

	ginkgo.It("keeps distinct patterns distinct", func() {
		status := compiledCached(`(?m)^status:\s*(.*)$`)
		phase := compiledCached(`(?m)^phase:\s*(.*)$`)

		gomega.Expect(phase).NotTo(gomega.BeIdenticalTo(status))
	})

	ginkgo.It("matches exactly what a fresh compile matches", func() {
		pattern := `(?m)^` + regexp.QuoteMeta("blocked_by") + `:\s*(.*)$`
		fm := "---\nblocked_by: '[[Other Task]]'\n---\n"

		gomega.Expect(compiledCached(pattern).FindStringSubmatch(fm)).
			To(gomega.Equal(regexp.MustCompile(pattern).FindStringSubmatch(fm)))
	})
})

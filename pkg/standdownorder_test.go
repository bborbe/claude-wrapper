// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"encoding/json"
	"os"
	"time"
	_ "time/tzdata"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// Asserted against fixtures captured from `scripts/standdown-order.py` at
// claude-supervisor 77a383fe. Regenerate only via testdata/leafport/README.md.

type standdownOrderFixture struct {
	ParseInstant []struct {
		In  *string `json:"in"`
		Out *struct {
			ISO string `json:"iso"`
		} `json:"out"`
	} `json:"parse_instant"`
	IsStopped []struct {
		Case      string `json:"case"`
		Block     string `json:"block"`
		IsStopped bool   `json:"is_stopped"`
	} `json:"is_stopped"`
}

func loadStanddownOrderFixture() standdownOrderFixture {
	raw, err := os.ReadFile("../testdata/leafport/standdown_order.json")
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	var fixture standdownOrderFixture
	gomega.Expect(json.Unmarshal(raw, &fixture)).To(gomega.Succeed())
	return fixture
}

var _ = ginkgo.Describe("standdown order", func() {
	var (
		fixture  standdownOrderFixture
		previous *time.Location
		berlin   *time.Location
	)

	ginkgo.BeforeEach(func() {
		loaded, err := time.LoadLocation("Europe/Berlin")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		berlin = loaded
		previous = time.Local
		time.Local = berlin
		fixture = loadStanddownOrderFixture()
	})

	ginkgo.AfterEach(func() {
		time.Local = previous
	})

	ginkgo.It("parses every captured instant like the Python", func() {
		gomega.Expect(fixture.ParseInstant).NotTo(gomega.BeEmpty())
		for _, row := range fixture.ParseInstant {
			value := ""
			if row.In != nil {
				value = *row.In
			}
			parsed, ok := ParseInstant(value)
			if row.Out == nil {
				gomega.Expect(ok).To(gomega.BeFalse(), "input %q", value)
				continue
			}
			gomega.Expect(ok).To(gomega.BeTrue(), "input %q", value)
			gomega.Expect(parsed.Format(deferDisplayLayout)).To(gomega.Equal(row.Out.ISO), "input %q", value)
		}
	})

	ginkgo.It("keeps or opens the row exactly as the Python does", func() {
		gomega.Expect(fixture.IsStopped).NotTo(gomega.BeEmpty())
		for _, row := range fixture.IsStopped {
			block := row.Block
			gomega.Expect(IsStopped(&block)).To(gomega.Equal(row.IsStopped), "case %q", row.Case)
		}
	})
})

// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"encoding/json"
	"os"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// Asserted against fixtures captured from `scripts/flag_provenance.py` at
// claude-supervisor 77a383fe. Regenerate only via testdata/leafport/README.md.

type flagProvenanceFixture struct {
	Rows []struct {
		Case            string  `json:"case"`
		Kind            string  `json:"kind"`
		Block           *string `json:"block"`
		ScalarFlagSetBy *string `json:"scalar_flag_set_by"`
		ScalarAbsent    *string `json:"scalar_absent"`
		FlagSet         bool    `json:"flag_set"`
		FlagAdmits      bool    `json:"flag_admits"`
		FlagRefusal     *string `json:"flag_refusal"`
		IsApproved      bool    `json:"is_approved"`
		ApprovalInstant *string `json:"approval_instant"`
	} `json:"rows"`
}

func loadFlagProvenanceFixture() flagProvenanceFixture {
	raw, err := os.ReadFile("../testdata/leafport/flag_provenance.json")
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	var fixture flagProvenanceFixture
	gomega.Expect(json.Unmarshal(raw, &fixture)).To(gomega.Succeed())
	return fixture
}

func sameOptional(got *string, want *string, context string) {
	if want == nil {
		gomega.Expect(got).To(gomega.BeNil(), context)
		return
	}
	gomega.Expect(got).NotTo(gomega.BeNil(), context)
	gomega.Expect(*got).To(gomega.Equal(*want), context)
}

var _ = ginkgo.Describe("flag provenance", func() {
	var fixture flagProvenanceFixture

	ginkgo.BeforeEach(func() {
		fixture = loadFlagProvenanceFixture()
	})

	ginkgo.It("matches the Python for every captured case and kind", func() {
		gomega.Expect(fixture.Rows).NotTo(gomega.BeEmpty())

		for _, row := range fixture.Rows {
			context := row.Case + "/" + row.Kind
			kind := row.Kind

			sameOptional(Scalar(row.Block, "flag_set_by"), row.ScalarFlagSetBy, context+" scalar_flag_set_by")
			sameOptional(Scalar(row.Block, "nope"), row.ScalarAbsent, context+" scalar_absent")
			if row.Block == nil {
				gomega.Expect(row.FlagSet).To(gomega.BeFalse(), context+" flag_set on an unreadable page")
			} else {
				gomega.Expect(FlagSet(*row.Block, kind)).To(gomega.Equal(row.FlagSet), context+" flag_set")
				gomega.Expect(FlagAdmits(*row.Block, kind)).To(gomega.Equal(row.FlagAdmits), context+" flag_admits")
			}
			sameOptional(FlagRefusal(row.Block, kind), row.FlagRefusal, context+" flag_refusal")
			gomega.Expect(IsApproved(row.Block, kind)).To(gomega.Equal(row.IsApproved), context+" is_approved")
			sameOptional(ApprovalInstant(row.Block, kind), row.ApprovalInstant, context+" approval_instant")
		}
	})
})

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

// deferredRowsSource is a row source that also answers the count-only deferred
// read, as VaultAPIFlaggedRowsSource does.
type deferredRowsSource struct {
	rows     []FlaggedRow
	deferred []FlaggedRow
}

func (s deferredRowsSource) Rows(context.Context) ([]FlaggedRow, error) { return s.rows, nil }

func (s deferredRowsSource) DeferredRows(context.Context) ([]FlaggedRow, error) {
	return s.deferred, nil
}

// stubCommandRunner answers the exec source with a fixed predicate payload.
type stubCommandRunner struct{ out []byte }

func (r stubCommandRunner) Run(context.Context, string, ...string) ([]byte, error) {
	return r.out, nil
}

// The population is FLAGGED rows of this tick's own vault family (SC1). Both
// specs below reproduce a defect the first live verify of v0.88.0 found
// (2026-12-06): the private family reported total=134 against 103 flagged rows in
// the index, and the seibert family — with zero flagged rows — reported 41.
var _ = ginkgo.Describe("the row-state population", func() {
	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)

	ginkgo.It("excludes an unflagged row the goal/topic query admitted", func() {
		state, reason := ClassifyRowState(RowStateInput{Unflagged: true, Reason: "flag-provenance-unrecorded"})
		gomega.Expect(state).To(gomega.Equal(RowStateExcluded))
		gomega.Expect(reason).To(gomega.Equal(rowReasonUnflagged))
	})

	ginkgo.It("counts only the flagged rows of a tick, not every row it considered", func() {
		tick := &FlaggedTick{OwnVault: DaemonVault{Name: "private-personal"}, Logf: func(string, ...any) {}}
		rows := []FlaggedRow{
			{Kind: "task", Vault: "private-personal", Name: "flagged-task", Flag: true},
			{Kind: "goal", Vault: "private-personal", Name: "unflagged-goal", Flag: false},
			{Kind: "topic", Vault: "private-personal", Name: "unflagged-topic", Flag: false},
		}
		result := &FlaggedTickResult{Refused: []string{
			"private-personal/task/flagged-task: stopped",
			"private-personal/goal/unflagged-goal: flag-provenance-unrecorded",
			"private-personal/topic/unflagged-topic: flag-provenance-unrecorded",
		}}
		counts := AggregateRowStates(tick.classifyRowStates(context.Background(), rows, result, now))
		gomega.Expect(counts.Total()).To(gomega.Equal(1))
		gomega.Expect(counts.Broken).To(gomega.Equal(1))
	})

	ginkgo.It("counts a deferred row only in its own family's tick", func() {
		source := deferredRowsSource{deferred: []FlaggedRow{
			{Kind: "task", Vault: "private-personal", Name: "deferred-private", Deferred: true, Flag: true},
			{Kind: "task", Vault: "seibert-brogrammers", Name: "deferred-seibert", Deferred: true, Flag: true},
		}}
		private := &FlaggedTick{Source: source, OwnVault: DaemonVault{Name: "private-personal"}, Logf: func(string, ...any) {}}
		seibert := &FlaggedTick{Source: source, OwnVault: DaemonVault{Name: "seibert-brogrammers"}, Logf: func(string, ...any) {}}

		privateEntries := private.appendDeferredStates(context.Background(), nil)
		gomega.Expect(privateEntries).To(gomega.HaveLen(1))
		gomega.Expect(privateEntries[0].Key).To(gomega.Equal("private-personal/task/deferred-private"))
		gomega.Expect(privateEntries[0].State).To(gomega.Equal(RowStateWaiting))

		seibertEntries := seibert.appendDeferredStates(context.Background(), nil)
		gomega.Expect(seibertEntries).To(gomega.HaveLen(1))
		gomega.Expect(seibertEntries[0].Key).To(gomega.Equal("seibert-brogrammers/task/deferred-seibert"))
	})

	ginkgo.It("marks every row the flagged-rows predicate returns as flagged", func() {
		// `Flag` is json:"-", so without this the exec source's rows would all read
		// unflagged and the classifier would exclude the whole population.
		source := ExecFlaggedRowsSource{
			Script: "/unused",
			Runner: stubCommandRunner{out: []byte(`{"rows":[{"kind":"task","vault":"private-personal","name":"a"}]}`)},
		}
		rows, err := source.Rows(context.Background())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(rows).To(gomega.HaveLen(1))
		gomega.Expect(rows[0].Flag).To(gomega.BeTrue())
	})
})

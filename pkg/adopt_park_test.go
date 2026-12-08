// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// fakeTranscripts answers the one question the adopt path asks of a transcript.
type fakeTranscripts struct {
	answered bool
	err      error
	calls    int
}

func (f *fakeTranscripts) State(
	context.Context,
	string,
	*string,
) (*TranscriptState, error) {
	return nil, nil
}

func (f *fakeTranscripts) Answered(
	context.Context,
	string,
	*string,
	string,
) (bool, error) {
	f.calls++
	return f.answered, f.err
}

var _ = ginkgo.Describe("parkSettledWhileUnwatched", func() {
	var (
		ctx    context.Context
		fake   *fakeTranscripts
		s      *supervisor
		record SessionRecord
		q      Question
	)

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
		fake = &fakeTranscripts{}
		s = &supervisor{transcripts: fake}
		record = SessionRecord{ID: "s1", Cwd: "/tmp/project"}
		q = Question{RequestID: "r1", ToolUseID: "tool-1"}
	})

	ginkgo.It("reports settled when the call already carries a result", func() {
		fake.answered = true

		gomega.Expect(s.parkSettledWhileUnwatched(ctx, record, q)).To(gomega.BeTrue())
		gomega.Expect(fake.calls).To(gomega.Equal(1))
	})

	ginkgo.It("keeps the park when the call is still open", func() {
		fake.answered = false

		gomega.Expect(s.parkSettledWhileUnwatched(ctx, record, q)).To(gomega.BeFalse())
	})

	// A read that errors is "could not tell", never "settled": dropping a park the
	// daemon could not read would deny a call that may still be waiting.
	ginkgo.It("keeps the park when the read fails", func() {
		fake.err = errors.Errorf(ctx, "transcript unreadable")

		gomega.Expect(s.parkSettledWhileUnwatched(ctx, record, q)).To(gomega.BeFalse())
	})

	ginkgo.It("keeps the park without reading when the record carries no tool_use id", func() {
		q.ToolUseID = ""

		gomega.Expect(s.parkSettledWhileUnwatched(ctx, record, q)).To(gomega.BeFalse())
		gomega.Expect(fake.calls).To(gomega.BeZero())
	})

	ginkgo.It("keeps the park without reading when the record carries no cwd", func() {
		record.Cwd = ""

		gomega.Expect(s.parkSettledWhileUnwatched(ctx, record, q)).To(gomega.BeFalse())
		gomega.Expect(fake.calls).To(gomega.BeZero())
	})

	ginkgo.It("keeps the park when no reader is wired", func() {
		s = &supervisor{}
		fake.answered = true

		gomega.Expect(s.parkSettledWhileUnwatched(ctx, record, q)).To(gomega.BeFalse())
	})
})

var _ = ginkgo.Describe("restoreAdoptedQuestion", func() {
	var (
		ctx    context.Context
		fake   *fakeTranscripts
		store  SessionStore
		s      *supervisor
		c      *child
		record SessionRecord
	)

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
		fake = &fakeTranscripts{}
		store = NewSessionStore(ginkgo.GinkgoT().TempDir())
		s = &supervisor{
			transcripts: fake,
			store:       store,
			pending:     NewPending(),
			now:         libtime.NewCurrentDateTime(),
		}
		c = &child{id: "s1"}
		record = SessionRecord{
			ID:  "s1",
			Cwd: "/tmp/project",
			Question: &Question{
				RequestID:   "r1",
				ToolUseID:   "tool-1",
				RequestedAt: libtime.NewCurrentDateTime().Now().Time(),
			},
		}
		_, err := store.Create(ctx, record)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	// The ghost: the park is rebuilt from the record and holds the roster until its
	// ORIGINAL deadline, though the child's call already carries a result.
	ginkgo.It("drops a settled park and clears it from the record", func() {
		fake.answered = true

		gomega.Expect(s.restoreAdoptedQuestion(ctx, record, c)).To(gomega.BeNil())
		gomega.Expect(c.session.Question).To(gomega.BeNil())

		stored, err := store.Load(ctx, "s1")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(stored.Question).To(gomega.BeNil())
	})

	// The case the restore exists for: the tool survived the restart and is still
	// polling, so the park must come back and stay answerable.
	ginkgo.It("restores a park whose call is still open", func() {
		fake.answered = false

		got := s.restoreAdoptedQuestion(ctx, record, c)
		gomega.Expect(got).NotTo(gomega.BeNil())
		gomega.Expect(got.RequestID).To(gomega.Equal("r1"))
		gomega.Expect(c.session.Question).NotTo(gomega.BeNil())
		gomega.Expect(c.session.Question.RequestID).To(gomega.Equal("r1"))

		stored, err := store.Load(ctx, "s1")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(stored.Question).NotTo(gomega.BeNil())
	})
})

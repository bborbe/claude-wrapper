// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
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

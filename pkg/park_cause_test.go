// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("timeoutDenialMessage", func() {
	hold := 15 * time.Minute

	ginkgo.It("names the wake outcome for a park that reached no answerer", func() {
		got := timeoutDenialMessage("Bash", hold, ParkCause{
			WakeResult:  "send-failed",
			WakeManager: "mgr-1",
		})
		gomega.Expect(got).To(gomega.ContainSubstring("send-failed"))
		gomega.Expect(got).To(gomega.ContainSubstring("mgr-1"))
		gomega.Expect(got).NotTo(gomega.ContainSubstring("operator-tier"))
	})

	ginkgo.It("names the refusal for a park a manager was refused", func() {
		got := timeoutDenialMessage("Bash", hold, ParkCause{
			RefusalTier: "operator",
			RefusalForm: "secret",
		})
		gomega.Expect(got).To(gomega.ContainSubstring("operator-tier"))
		gomega.Expect(got).To(gomega.ContainSubstring("secret"))
		gomega.Expect(got).NotTo(gomega.ContainSubstring("send-failed"))
	})

	ginkgo.It("returns two DIFFERENT texts for the two park histories", func() {
		// This is the whole criterion: the two outcomes must not both read as
		// "nothing happened", because they need different fixes.
		reachedNobody := timeoutDenialMessage("Bash", hold, ParkCause{
			WakeResult:  "send-failed",
			WakeManager: "mgr-1",
		})
		refused := timeoutDenialMessage("Bash", hold, ParkCause{
			RefusalTier: "operator",
			RefusalForm: "secret",
		})
		gomega.Expect(reachedNobody).NotTo(gomega.Equal(refused))
	})

	ginkgo.It("keeps the original sentence when the record says nothing", func() {
		got := timeoutDenialMessage("Bash", hold, ParkCause{})
		gomega.Expect(got).To(gomega.ContainSubstring("was escalated to your manager and not answered"))
		gomega.Expect(got).NotTo(gomega.ContainSubstring("Your manager was refused"))
		gomega.Expect(got).NotTo(gomega.ContainSubstring("The wake to your manager was recorded"))
	})

	ginkgo.It("prefers the refusal when a park has both records", func() {
		// A refusal is the sharper cause: it names why the answer was rejected,
		// where a wake line only names where the park went.
		got := timeoutDenialMessage("Bash", hold, ParkCause{
			WakeResult:  "delivered",
			WakeManager: "mgr-1",
			RefusalTier: "operator",
			RefusalForm: "secret",
		})
		gomega.Expect(got).To(gomega.ContainSubstring("operator-tier"))
		gomega.Expect(got).NotTo(gomega.ContainSubstring("was recorded `delivered`"))
	})
})

var _ = ginkgo.Describe("FileParkCauseReader", func() {
	var dir string

	ginkgo.BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "park-cause")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.AfterEach(func() {
		_ = os.RemoveAll(dir)
	})

	writeLines := func(name, body string) string {
		path := filepath.Join(dir, name)
		gomega.Expect(os.WriteFile(path, []byte(body), 0o600)).To(gomega.Succeed())
		return path
	}

	ginkgo.It("reads the last wake line for the gate and ignores other gates", func() {
		wakePath := writeLines("wakes.jsonl",
			`{"gate_id":"g1","manager_id":"mgr-old","result":"send-failed"}`+"\n"+
				`{"gate_id":"g2","manager_id":"other","result":"delivered"}`+"\n"+
				`{"gate_id":"g1","manager_id":"mgr-1","result":"delivered"}`+"\n")
		reader := &FileParkCauseReader{WakePath: wakePath}
		cause := reader.Cause("g1")
		gomega.Expect(cause.WakeResult).To(gomega.Equal("delivered"))
		gomega.Expect(cause.WakeManager).To(gomega.Equal("mgr-1"))
	})

	ginkgo.It("reads the refusal recorded against the gate", func() {
		refusalPath := writeLines("refusals.jsonl",
			`{"gate_id":"g1","tier":"operator","form":"secret"}`+"\n")
		reader := &FileParkCauseReader{RefusalPath: refusalPath}
		cause := reader.Cause("g1")
		gomega.Expect(cause.RefusalTier).To(gomega.Equal("operator"))
		gomega.Expect(cause.RefusalForm).To(gomega.Equal("secret"))
	})

	ginkgo.It("returns an empty cause for a missing file and an unknown gate", func() {
		reader := &FileParkCauseReader{
			WakePath:    filepath.Join(dir, "absent.jsonl"),
			RefusalPath: filepath.Join(dir, "absent2.jsonl"),
		}
		gomega.Expect(reader.Cause("g1").Empty()).To(gomega.BeTrue())
	})
})

var _ = ginkgo.Describe("PermissionTierGuard refusal recording", func() {
	ginkgo.It("writes the refusal against the park it refused", func() {
		recorder := &recordingRefusalRecorder{}
		guard := PermissionTierGuard{
			Scripts: &fakeScriptRunner{results: map[string]ScriptResult{
				"/probe.py": {Stdout: `{"tier":"operator","form":"secret","reason":"operator-only form: secret"}`},
			}},
			PermissionTierScript: "/probe.py",
			Recorder:             recorder,
		}
		refusal := guard.Refusal(
			context.Background(),
			&Question{RequestID: "gate-9", ToolName: "Bash", Input: map[string]any{"command": "ls"}},
			"session-7",
		)
		gomega.Expect(refusal).To(gomega.ContainSubstring("operator-tier"))
		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].GateID).To(gomega.Equal("gate-9"))
		gomega.Expect(recorder.records[0].SessionID).To(gomega.Equal("session-7"))
		gomega.Expect(recorder.records[0].Tier).To(gomega.Equal("operator"))
		gomega.Expect(recorder.records[0].Form).To(gomega.Equal("secret"))
	})
})

type recordingRefusalRecorder struct {
	records []RefusalRecord
}

func (r *recordingRefusalRecorder) RecordRefusal(_ context.Context, record RefusalRecord) error {
	r.records = append(r.records, record)
	return nil
}

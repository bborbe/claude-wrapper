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

var _ = ginkgo.Describe("runScript", func() {
	ginkgo.It("returns the checker's exit code without an error", func() {
		output, _, code, err := runScript(context.Background(), "sh", "-c", "echo owed; exit 10")
		gomega.Expect(err).To(gomega.Not(gomega.HaveOccurred()))
		gomega.Expect(code).To(gomega.Equal(10))
		gomega.Expect(output).To(gomega.ContainSubstring("owed"))
	})

	// The caller needs the child's own message to name a transport failure; the
	// 2026-12-08 `publish exited 126` outage was unrecoverable because only the
	// exit code was reported.
	ginkgo.It("returns the child's stderr separately on a non-zero exit", func() {
		_, errText, code, err := runScript(context.Background(), "sh", "-c", "echo boom >&2; exit 1")
		gomega.Expect(err).To(gomega.Not(gomega.HaveOccurred()))
		gomega.Expect(code).To(gomega.Equal(1))
		gomega.Expect(errText).To(gomega.ContainSubstring("boom"))
	})

	// A cancelled context SIGKILLs the child, and ExitCode() reports -1 for a
	// signal-terminated process. Returning that code with a nil error made every
	// caller read a daemon shutdown as the checker's own -1 verdict and record a
	// false `check-failed` row.
	ginkgo.It("reports a cancellation as an error rather than a -1 verdict", func() {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(100 * time.Millisecond)
			cancel()
		}()
		_, _, code, err := runScript(ctx, "sleep", "5")
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(code).To(gomega.Equal(-1))
	})
})

var _ = ginkgo.Describe("NewLapsePublisher", func() {
	ginkgo.It("includes the child's stderr in the publish error", func() {
		dir := ginkgo.GinkgoT().TempDir()
		script := filepath.Join(dir, "publish.sh")
		gomega.Expect(os.WriteFile(script,
			[]byte("#!/bin/sh\necho 'teamvault: permission denied' >&2\nexit 126\n"),
			0o755)).To(gomega.Succeed())

		err := NewLapsePublisher(script, "/api/x")(context.Background(), "escalation")

		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.ContainSubstring("publish exited 126"))
		gomega.Expect(err.Error()).To(gomega.ContainSubstring("teamvault: permission denied"))
	})
})

// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// unreadableVaultPath returns a path that exists but cannot be read as a
// directory: a regular file. It is the deterministic stand-in for a TCC denial —
// `os.Open` succeeds, the directory read fails — and it needs no permission bits,
// so it behaves the same for root and for CI.
func unreadableVaultPath(dir string) string {
	path := filepath.Join(dir, "vault-is-a-file")
	gomega.Expect(os.WriteFile(path, []byte("not a vault"), 0o600)).To(gomega.Succeed())
	return path
}

// unreadableVault points the fixture's only vault at such a path and rebuilds
// the executor over it.
func unreadableVault(f *openExecutorFixture) {
	f.vault.Path = unreadableVaultPath(f.dir)
	f.vaults.vaults = []Vault{f.vault}
	f.executor = f.build()
}

var _ = ginkgo.Describe("ProbeVaults", func() {
	var ctx context.Context

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
	})

	ginkgo.It("returns nil for a readable vault root", func() {
		dir := ginkgo.GinkgoT().TempDir()
		gomega.Expect(ProbeVaults(ctx, []Vault{{Name: "v1", Path: dir}})).To(gomega.Succeed())
	})

	ginkgo.It("names the vault and its path when the root cannot be read", func() {
		dir := ginkgo.GinkgoT().TempDir()
		path := unreadableVaultPath(dir)

		err := ProbeVaults(ctx, []Vault{{Name: "v1", Path: path}})

		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.ContainSubstring("v1"))
		gomega.Expect(err.Error()).To(gomega.ContainSubstring(path))
	})

	ginkgo.It("skips a vault with no configured path", func() {
		gomega.Expect(ProbeVaults(ctx, []Vault{{Name: "v1"}})).To(gomega.Succeed())
	})

	ginkgo.It("stops at the first unreadable vault and names it", func() {
		good := ginkgo.GinkgoT().TempDir()
		bad := unreadableVaultPath(ginkgo.GinkgoT().TempDir())

		err := ProbeVaults(ctx, []Vault{
			{Name: "good", Path: good},
			{Name: "bad", Path: bad},
		})

		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.ContainSubstring("bad"))
		gomega.Expect(err.Error()).NotTo(gomega.ContainSubstring("good"))
	})
})

var _ = ginkgo.Describe("OpenExecutor — daemon-wide vault read failure", func() {
	var ctx context.Context

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
	})

	ginkgo.It("SC1: returns exactly one daemon-unreadable verdict for the whole batch", func() {
		f := newOpenExecutorFixture()
		unreadableVault(f)

		verdicts := f.executor.OpenRequest(
			ctx, []OpenRow{openTaskRow("A"), openTaskRow("B")}, "caller-1",
		)

		gomega.Expect(verdicts).To(gomega.HaveLen(1))
		gomega.Expect(verdicts[0].Reason).To(gomega.Equal("daemon-unreadable"))
		gomega.Expect(verdicts[0].Reason).To(gomega.Equal(OpenReasonDaemonUnreadable))
		gomega.Expect(verdicts[0].Message).To(gomega.ContainSubstring("v1"))
		gomega.Expect(verdicts[0].Message).To(gomega.ContainSubstring("daemon cannot read its vault"))
		gomega.Expect(verdicts[0].Branch).To(gomega.Equal(OpenBranchRefused))
		gomega.Expect(verdicts[0].Remedy).To(gomega.ContainSubstring("Full-Disk-Access"))
		for _, verdict := range verdicts {
			gomega.Expect(verdict.Reason).NotTo(gomega.Equal(OpenReasonRowUnreadable))
		}
		gomega.Expect(f.headless.requests).To(gomega.BeEmpty())
		gomega.Expect(f.tabOpener.requests).To(gomega.BeEmpty())
	})

	ginkgo.It("SC2: writes one log line naming the token, not one per row", func() {
		f := newOpenExecutorFixture()
		unreadableVault(f)

		f.executor.OpenRequest(ctx, []OpenRow{openTaskRow("A"), openTaskRow("B")}, "caller-1")

		gomega.Expect(f.logs.lines).To(gomega.HaveLen(1))
		gomega.Expect(f.logs.lines[0]).To(gomega.ContainSubstring("daemon-unreadable"))
		gomega.Expect(f.logs.lines[0]).To(gomega.ContainSubstring("rows=2"))
	})

	ginkgo.It("an unreadable vault list is the same daemon-wide fault, answered once", func() {
		f := newOpenExecutorFixture()
		f.vaults.err = stderrors.New("vaults.json unreadable")
		f.executor = f.build()

		verdicts := f.executor.OpenRequest(
			ctx, []OpenRow{openTaskRow("A"), openTaskRow("B"), openTaskRow("C")}, "caller-1",
		)

		gomega.Expect(verdicts).To(gomega.HaveLen(1))
		gomega.Expect(verdicts[0].Reason).To(gomega.Equal(OpenReasonDaemonUnreadable))
		gomega.Expect(verdicts[0].Message).To(gomega.ContainSubstring("vaults.json unreadable"))
		gomega.Expect(f.logs.lines).To(gomega.HaveLen(1))
	})

	ginkgo.It("SC3: a broken page under a readable vault stays row-unreadable", func() {
		f := newOpenExecutorFixture()
		// A self-referencing symlink named `<name>.md`: the stat fails with ELOOP,
		// which is not IsNotExist, so the page reads as found-but-unreadable. That is
		// a per-row fault, not a daemon one. A permission bit would not do: it needs
		// no root, so the case is the same on a laptop and in CI.
		gomega.Expect(os.MkdirAll(
			filepath.Join(f.dir, openTaskTestFolder), 0o755,
		)).To(gomega.Succeed())
		link := filepath.Join(f.dir, openTaskTestFolder, "Broken.md")
		gomega.Expect(os.Symlink(link, link)).To(gomega.Succeed())

		verdicts := f.executor.OpenRequest(ctx, []OpenRow{openTaskRow("Broken")}, "caller-1")

		gomega.Expect(verdicts).To(gomega.HaveLen(1))
		gomega.Expect(verdicts[0].Reason).To(gomega.Equal(OpenReasonRowUnreadable))
		gomega.Expect(verdicts[0].Reason).NotTo(gomega.Equal(OpenReasonDaemonUnreadable))
	})
})

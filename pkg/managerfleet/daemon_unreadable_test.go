// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package managerfleet_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/claude-wrapper/pkg"
)

// unreadableVaultPath returns a path that exists but cannot be read as a
// directory: a regular file. It is the deterministic stand-in for a TCC denial —
// the open succeeds, the directory read fails — and it needs no permission bits,
// so it behaves the same for root and for CI.
func unreadableVaultPath(dir string) string {
	path := filepath.Join(dir, "vault-is-a-file")
	Expect(os.WriteFile(path, []byte("not a vault"), 0o600)).To(Succeed())
	return path
}

var _ = Describe("Census — daemon-wide vault read failure", func() {
	It("SC2: returns one document-level daemon-unreadable error, not a row per manager", func() {
		f := newFleet()
		path := unreadableVaultPath(GinkgoT().TempDir())

		census := f.censusOver(fixedVaults{vaults: []pkg.Vault{{Name: testVault, Path: path}}})
		report, err := census.Run(context.Background())

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("daemon-unreadable"))
		Expect(err.Error()).To(ContainSubstring(testVault))
		Expect(err.Error()).To(ContainSubstring(path))
		Expect(report.Managers).To(BeEmpty())
	})

	It("leaves a readable vault alone", func() {
		f := newFleet()

		census := f.census()
		_, err := census.Run(context.Background())

		Expect(err).NotTo(HaveOccurred())
	})
})

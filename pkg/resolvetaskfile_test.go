// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// Asserted against fixtures captured from `scripts/resolve-task-file.py` at
// claude-supervisor 77a383fe. The fixture tree is rebuilt here so the paths in the
// expectations are the same shape the capture saw.

type resolveFixture struct {
	Resolve []struct {
		In        string   `json:"in"`
		Path      string   `json:"path"`
		Ambiguous []string `json:"ambiguous"`
	} `json:"resolve"`
}

func loadResolveFixture() resolveFixture {
	raw, err := os.ReadFile("../testdata/leafport/resolve_task_file.json")
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	var fixture resolveFixture
	gomega.Expect(json.Unmarshal(raw, &fixture)).To(gomega.Succeed())
	return fixture
}

func writeFixtureFile(root, rel string) {
	full := filepath.Join(root, rel)
	gomega.Expect(os.MkdirAll(filepath.Dir(full), 0o755)).To(gomega.Succeed())
	gomega.Expect(os.WriteFile(full, []byte("---\n---\n"), 0o600)).To(gomega.Succeed())
}

var _ = ginkgo.Describe("resolve task file", func() {
	var root string

	ginkgo.BeforeEach(func() {
		var err error
		root, err = os.MkdirTemp("", "leafport-vaults-")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		for _, rel := range []string{
			"vault-a/tasks/Alpha.md",
			"vault-a/tasks/Gamma Task.md",
			"vault-a/tasks/Some Long Goal Name Here And Then Some.md",
			"vault-a/goals/Goal One.md",
			"vault-a/goals/Some Long Goal Name Here.md",
			"vault-b/tasks/Alpha.md",
			"vault-b/tasks/Delta.md",
		} {
			writeFixtureFile(root, rel)
		}
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(os.RemoveAll(root)).To(gomega.Succeed())
	})

	ginkgo.It("resolves every captured name the same way the Python does", func() {
		fixture := loadResolveFixture()
		gomega.Expect(fixture.Resolve).NotTo(gomega.BeEmpty())

		vaults := []VaultRef{
			{Path: filepath.Join(root, "vault-a"), TasksDir: "tasks", GoalsDir: "goals"},
			{Path: filepath.Join(root, "vault-b"), TasksDir: "tasks", GoalsDir: ""},
		}

		for _, row := range fixture.Resolve {
			path, ambiguous := Resolve(row.In, vaults)

			gotPath := ""
			if path != "" {
				rel, err := filepath.Rel(root, path)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gotPath = rel
			}
			gotAmbiguous := make([]string, 0, len(ambiguous))
			for _, candidate := range ambiguous {
				rel, err := filepath.Rel(root, candidate)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gotAmbiguous = append(gotAmbiguous, rel)
			}
			sort.Strings(gotAmbiguous)

			gomega.Expect(gotPath).To(gomega.Equal(row.Path), "name %q", row.In)
			gomega.Expect(gotAmbiguous).To(gomega.Equal(row.Ambiguous), "name %q", row.In)
		}
	})
})

// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// This is a port of claude-supervisor's `scripts/resolve-task-file.py` — the rule that
// turns a session's registry name into the one vault page it names. Asserted against
// fixtures captured from the Python at 77a383fe
// (testdata/leafport/resolve_task_file.json).

// truncationMinPrefix gates the prefix tier: a registry name is a TRUNCATED title, and
// the truncation is long. The test is a prefix on the stem, not a substring glob.
const truncationMinPrefix = 20

var (
	// leadingDecoration strips the `⚙ ` marker a registry name carries and a title does
	// not. It is a session-label rule, never a filename rule.
	leadingDecoration = regexp.MustCompile(`^[^\p{L}\p{N}_(]+`)
	whitespaceRun     = regexp.MustCompile(`\s+`)
	foldCaser         = cases.Fold()
)

// VaultRef is one configured vault and the folders the resolver reads.
type VaultRef struct {
	Path     string
	TasksDir string
	GoalsDir string
}

func dir(v VaultRef, key string) string {
	if key == "tasks_dir" {
		return v.TasksDir
	}
	return v.GoalsDir
}

// NormalizeSessionName is a casefolded, decoration-stripped session label.
func NormalizeSessionName(name string) string {
	text := strings.TrimSpace(norm.NFKC.String(name))
	text = leadingDecoration.ReplaceAllString(text, "")
	return foldCaser.String(strings.TrimSpace(whitespaceRun.ReplaceAllString(text, " ")))
}

// NormalizeBasename is a casefolded, whitespace-collapsed filename key WITHOUT the
// decoration strip — applying that to an on-disk basename would fold `- Notes.md` and
// `Notes.md` into one key and turn a unique resolution into a false ambiguity.
func NormalizeBasename(text string) string {
	normalized := strings.TrimSpace(norm.NFKC.String(text))
	return foldCaser.String(whitespaceRun.ReplaceAllString(normalized, " "))
}

// Matches reports whether a directory entry's basename names this stem.
//
// Exact by default. The prefix tier is reached only when the exact tier found nothing,
// is length-gated, and still requires a `.md` entry — otherwise it would match an
// attachment or a sibling that merely starts with the stem.
func Matches(basename, stem string, prefix bool) bool {
	if !prefix {
		return basename == stem
	}
	bare := strings.TrimSuffix(stem, ".md")
	return len([]rune(bare)) >= truncationMinPrefix &&
		strings.HasSuffix(basename, ".md") &&
		strings.HasPrefix(basename, bare)
}

// Hits returns every regular file `<stem>` under `<vault>/<key>`, across all vaults.
//
// A missing folder is skipped, and an absolute or `..`-bearing folder is refused rather
// than honoured: it would probe a directory the vault does not own.
func Hits(vaults []VaultRef, key, stem string, prefix bool) []string {
	var found []string
	for _, vault := range vaults {
		folder := dir(vault, key)
		if folder == "" || filepath.IsAbs(folder) || strings.Contains(folder, "..") {
			continue
		}
		full := filepath.Join(vault.Path, folder)
		entries, err := os.ReadDir(full)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !Matches(NormalizeBasename(entry.Name()), stem, prefix) {
				continue
			}
			info, statErr := entry.Info()
			if statErr != nil || info.IsDir() {
				continue
			}
			found = append(found, filepath.Join(full, entry.Name()))
		}
	}
	return found
}

// Resolve returns the page a name names, plus the candidates when it is ambiguous.
//
// A task beats a same-named goal, in any vault. Certainty beats guess across folders as
// well as within one: the prefix tiers run only after both exact tiers found nothing.
func Resolve(name string, vaults []VaultRef) (string, []string) {
	stem := NormalizeSessionName(name)
	stem = strings.TrimSuffix(stem, ".md") + ".md"

	tasks := Hits(vaults, "tasks_dir", stem, false)
	if len(tasks) == 1 {
		return tasks[0], nil
	}
	goals := Hits(vaults, "goals_dir", stem, false)
	if len(tasks) == 0 {
		if len(goals) == 1 {
			return goals[0], nil
		}
		if len(goals) == 0 {
			tasks = Hits(vaults, "tasks_dir", stem, true)
			if len(tasks) == 1 {
				return tasks[0], nil
			}
			if len(tasks) == 0 {
				goals = Hits(vaults, "goals_dir", stem, true)
				if len(goals) == 1 {
					return goals[0], nil
				}
				return "", goals
			}
			return "", tasks
		}
		return "", goals
	}
	// An ambiguous tasks tier never consults goals_dir, so only its own candidates may
	// be announced.
	return "", tasks
}

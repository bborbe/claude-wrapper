// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// DefaultStandingPermissionStoreDir is where claude-supervisor's
// `scripts/standing-permission.py` writes a grant.
//
// ⚠️ It is that script's directory, not a second store. The asking half writes
// `<key>.json` here; this reader is the consuming half, so the shape is the
// script's (`load_grant`) verbatim rather than a new schema.
const DefaultStandingPermissionStoreDir = "~/.claude/state/standing-permissions"

// StandingPermissionDirEnv overrides the store directory. It is the same
// variable `standing-permission.py` reads, so a test or a relocated store points
// both halves at one path.
const StandingPermissionDirEnv = "STANDING_PERMISSION_DIR"

// standingGrantKeyPattern is `standing-permission.py`'s KEY_RE, verbatim: one
// lowercase path segment. The store's own writer refuses anything else, and a
// reader that accepted more would trust a filename the writer never produces.
var standingGrantKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// StandingGrant is one stored standing permission.
//
// The field set is `standing-permission.py`'s `write_grant` body, verbatim.
type StandingGrant struct {
	Key       string `json:"key"`
	Tool      string `json:"tool"`
	Input     string `json:"input"`
	Action    string `json:"action"`
	Form      string `json:"form"`
	CardID    string `json:"card_id"`
	GrantedAt string `json:"granted_at"`
	GrantedBy string `json:"granted_by"`
}

// StandingGrantReader finds a stored grant that covers a parked call.
//
// It reports false for an absent store, an unreadable one, and every unusable
// file — a reader that failed open would release a park no operator answered.
type StandingGrantReader interface {
	Match(ctx context.Context, question Question) (*StandingGrant, bool)
}

// NewStandingGrantStore creates a reader over dir.
//
// An empty dir falls back to DefaultStandingPermissionStoreDir. The caller
// resolves StandingPermissionDirEnv at the composition root and passes the
// value in, so this constructor reads no process environment of its own. A
// leading `~` is expanded.
func NewStandingGrantStore(dir string) StandingGrantReader {
	if dir == "" {
		dir = DefaultStandingPermissionStoreDir
	}
	if expanded, err := expandHome(dir); err == nil {
		dir = expanded
	}
	return &standingGrantStore{dir: dir}
}

type standingGrantStore struct {
	dir string
}

// Match returns the first stored grant that covers the call, or false.
//
// Files are visited in name order, so two grants for the same call resolve
// deterministically. Every file is validated independently: one bad entry is
// skipped, never fatal, and never makes a later good entry invisible.
func (s *standingGrantStore) Match(ctx context.Context, question Question) (*StandingGrant, bool) {
	if s.dir == "" || question.ToolName == "" {
		return nil, false
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		// An absent or unreadable store is "no grant", not an error: the park
		// falls through to today's path, which is the fail-closed direction.
		return nil, false
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			// A cancelled read is "no grant": the park falls through to today's
			// path rather than releasing a call the caller no longer waits on.
			return nil, false
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		key := strings.TrimSuffix(entry.Name(), ".json")
		if !standingGrantKeyPattern.MatchString(key) {
			// An unknown key shape is not a key this store's writer produces, so
			// the file is ignored rather than trusted.
			continue
		}
		grant, ok := readStandingGrant(filepath.Join(s.dir, entry.Name()), key)
		if !ok || !grant.covers(question) {
			continue
		}
		return grant, true
	}
	return nil, false
}

// readStandingGrant loads one store file, or reports it unusable.
//
// The fail-closed rules, all of which read as NO GRANT:
//   - the body is not readable or not a JSON object;
//   - the `key` inside disagrees with the filename;
//   - `card_id`, `tool` or `input` is empty — a grant with no provenance, no
//     target or no scope cannot be matched to a call.
func readStandingGrant(path string, key string) (*StandingGrant, bool) {
	raw, err := os.ReadFile(path) //#nosec G304 -- path is this store's own directory entry
	if err != nil {
		return nil, false
	}
	var grant StandingGrant
	if err := json.Unmarshal(raw, &grant); err != nil {
		return nil, false
	}
	if grant.Key != key {
		return nil, false
	}
	if grant.CardID == "" || grant.Tool == "" || grant.Input == "" {
		return nil, false
	}
	return &grant, true
}

// covers reports whether the grant is for exactly this call.
//
// A grant is call-scoped: the key's name alone releases nothing, so a grant for
// one tool+input pair is ignored for any other.
func (g *StandingGrant) covers(question Question) bool {
	if g.Tool != question.ToolName {
		return false
	}
	return standingGrantInputMatches(g.Input, question)
}

// standingGrantInputMatches compares the stored input against the live call.
//
// Bash stores the command text; every other tool stores the JSON of its input.
// The JSON side is canonicalized on both ends before comparison, so a stored
// `{"a": 1}` and a live `{"a":1}` are the same call — the store's writer and
// this reader must not disagree on whitespace alone.
func standingGrantInputMatches(stored string, question Question) bool {
	if question.ToolName == "Bash" {
		command, ok := question.Input["command"].(string)
		if !ok {
			return false
		}
		return stored == command
	}
	live, err := json.Marshal(question.Input)
	if err != nil {
		return false
	}
	if canonical, cerr := canonicalJSON(stored); cerr == nil {
		return canonical == string(live)
	}
	return stored == string(live)
}

// canonicalJSON re-encodes a JSON document through `any`, which sorts object
// keys and drops insignificant whitespace.
func canonicalJSON(text string) (string, error) {
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// standingGrantAllows reports the grant that releases this call, or false.
//
// ⚠️ The live tier is re-classified HERE, through `permission-tier.py`, AFTER
// the store read. A store file is a local fact anything can write, so the file
// alone never releases an operator-only action: an operator-tier verdict
// refuses, and an unwired guard refuses too because Refusal fails closed.
func standingGrantAllows(
	ctx context.Context,
	reader StandingGrantReader,
	guard PermissionTierGuard,
	question Question,
) (*StandingGrant, bool) {
	if reader == nil {
		return nil, false
	}
	grant, ok := reader.Match(ctx, question)
	if !ok {
		return nil, false
	}
	// ⚠️ The recorder is dropped on THIS path deliberately. A standing grant is
	// re-classified at the park site, where no manager has been asked anything — writing
	// a refusal record here would make the timeout denial tell the worker "your manager
	// was refused" when no manager was ever involved, and because a refusal outranks the
	// wake line it would also mask a `send-failed` / `no-manager` wake. Only the answer
	// path (RefuseSettledAnswer) records a refusal.
	guard.Recorder = nil
	if guard.Refusal(ctx, &question, "") != "" {
		return nil, false
	}
	return grant, true
}

// releaseStandingGrant answers a park with a stored grant and records it.
//
// ⚠️ The answer lands BEFORE the record, for the same reason applyPolicy orders
// them that way: a `decided_by: standing-grant` row means the grant released
// this park, and writing it first would record a delivery that never happened.
func (s *supervisor) releaseStandingGrant(
	ctx context.Context,
	id string,
	c *child,
	question Question,
	grant *StandingGrant,
) bool {
	kind := question.Kind
	if kind == "" {
		kind = AnswerKindPermission
	}
	if err := s.Answer(ctx, id, question.RequestID, Answer{
		Kind:     kind,
		Behavior: string(ActionAllow),
	}); err != nil {
		log.Printf(
			"WARNING: standing grant for %s could not be delivered: %v",
			question.RequestID, err,
		)
		return false
	}
	s.policy.Decider.RecordStandingGrant(ctx, id, c.policy, question, grant)
	card := ""
	if grant != nil {
		card = grant.CardID
	}
	log.Printf("standing-grant allow %s for %s (card %s)", question.ToolName, id, card)
	return true
}

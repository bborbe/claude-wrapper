// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "strings"

// statedWaitOperatorMarkers name a wait only the operator can clear.
//
// They are the vocabulary the closers actually use, measured 2026-12-08 on the
// rows the broken count was misreporting: `you run: open <url>`, `pick — merge
// #317 as-is or split`, `blocked on your observation line`. A marker list is
// deliberately narrow: a closer that states no wait is NOT a wait, and guessing
// at prose would turn every stalled row into a waiting one.
var statedWaitOperatorMarkers = []string{
	"you run:",
	"pick —",
	"approve:",
	"blocked on",
}

// statedWaitOtherMarkers name a wait on something that is not the operator but
// can still change on its own.
var statedWaitOtherMarkers = []string{
	"waits on the fleet manager",
	"waiting on the fleet manager",
	"waits on another session",
	"waiting on another session",
}

// ClassifyStatedWait turns a session's closing text into a wait verdict.
//
// ok is false when the closer names no wait at all — including a closer that
// declares the work complete, which is the case that must stay `broken`: a
// session saying it is done while the page still carries open boxes needs
// closing or re-scoping, and that is a fault, not a wait.
//
// onOperator reports which waiting state the row belongs in: true when the wait
// is the operator's move, false when it is another session's, a PR's or a
// date's. A `⏰ Ends:` declaration is classified by the same rules the park gate
// uses, so the two cannot disagree about what a machine wait is.
func ClassifyStatedWait(closer string) (onOperator bool, ok bool) {
	if closer == "" {
		return false, false
	}
	if declaration, found := ClassifyParked(closer); found {
		return declaration.Class == ParkedOnCard, true
	}
	if containsAnyFold(closer, statedWaitOperatorMarkers) {
		return true, true
	}
	if containsAnyFold(closer, statedWaitOtherMarkers) {
		return false, true
	}
	return false, false
}

// containsAnyFold reports whether s contains any of the markers, ignoring case.
func containsAnyFold(s string, markers []string) bool {
	folded := strings.ToLower(s)
	for _, marker := range markers {
		if strings.Contains(folded, strings.ToLower(marker)) {
			return true
		}
	}
	return false
}

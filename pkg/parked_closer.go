// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// parkedCloserTailBytes bounds one closer read.
//
// A closer lives at the end of a session's event stream by definition, so the
// read is a bounded tail: a 9 MB event file costs the same as a small one. This
// window is deliberately separate from transcriptTailBytes — the two bound
// different reads and must be able to change independently.
const parkedCloserTailBytes = 256 * 1024

// ParkedClass is the closed set of observables a closer can park on.
type ParkedClass string

const (
	// ParkedOnCard is a wait on an attention card being answered.
	ParkedOnCard ParkedClass = "parked-on-card"
	// ParkedOnPR is a wait on a pull request reaching a state.
	ParkedOnPR ParkedClass = "parked-on-pr"
	// ParkedOnHost is a wait on a host answering on a port.
	ParkedOnHost ParkedClass = "parked-on-host"
	// ParkedUntil is a wait on a date, or on anything this build cannot probe.
	ParkedUntil ParkedClass = "parked-until"
)

// PullRequestRef is the pull request a closer names, split into separate argv
// elements so no shell is ever involved.
type PullRequestRef struct {
	Owner  string
	Repo   string
	Number int
}

// ParkedDeclaration is one classified `⏰ Ends:` declaration.
type ParkedDeclaration struct {
	// Class is the wait's class and is also the skip reason the tick records.
	Class ParkedClass
	// Text is the declaration with the marker and surrounding space removed.
	Text string
	// PR is set for parked-on-pr.
	PR PullRequestRef
	// Host and Port are set for parked-on-host; Port is 22 when the
	// declaration names none.
	Host string
	Port int
	// Deadline is the clock a parked-until declaration names. It is nil when
	// the declaration names something this build cannot probe.
	Deadline *time.Time
}

var (
	// parkedCardPattern matches any declaration mentioning a card, case
	// insensitively, wherever the word sits in the text.
	parkedCardPattern = regexp.MustCompile(`(?i)\bcard\b`)
	// parkedPRPattern matches one whitespace-delimited owner/repo#number token.
	// It is anchored and starts alphanumeric, so a leading `-` cannot match and
	// no flag can be smuggled into the argv. The number is at least 1.
	parkedPRPattern = regexp.MustCompile(
		`^([A-Za-z0-9][A-Za-z0-9._-]*)/([A-Za-z0-9][A-Za-z0-9._-]*)#([1-9][0-9]*)$`,
	)
	// parkedHostPortPattern matches one name:port token. The name must either
	// start with a letter or contain a dot, so a bare numeric token such as
	// `14:30` — a clock, not a host — cannot match. The port range is checked
	// after parsing.
	parkedHostPortPattern = regexp.MustCompile(
		`^([A-Za-z][A-Za-z0-9.-]*|[A-Za-z0-9][A-Za-z0-9.-]*\.[A-Za-z0-9.-]*):([0-9]+)$`,
	)
	// parkedIPv4Pattern matches four numeric octets; the 0-255 range is checked
	// after parsing, so `v1.2.3` and `999.1.1.1` both fail.
	parkedIPv4Pattern = regexp.MustCompile(`^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$`)
)

// LastCloser returns the session's last closer text from its event stream, or
// "".
//
// The closer is the last text the session produced. It is read from the last
// assistant record that carries text, because a session whose FINAL record is a
// tool call still stated its closer one or more records earlier in the same
// turn — the shape that read `broken` while the wait was there. Only when no
// assistant record in the tail carries text is the last `result` event's own
// text used; assistant text always takes precedence, so the two sources cannot
// disagree about which one is the closer. A missing, unreadable or undecodable
// file yields "" rather than an error — no closer means the row keeps the
// existing clock resume.
func LastCloser(path string) string {
	closer, ok := lastCloserText(path)
	if !ok {
		return ""
	}
	return closer
}

// lastCloserText returns the session's last closer text and whether the file
// could be read at all.
//
// One bounded pass over the tail: the last assistant record carrying text wins,
// and the last `result` event's text is the fallback.
func lastCloserText(path string) (string, bool) {
	lines, ok := readCloserTail(path)
	if !ok {
		return "", false
	}
	var sources closerSources
	for _, line := range lines {
		if !addCloserSource(&sources, line) {
			return "", false
		}
	}
	if sources.assistant != "" {
		return sources.assistant, true
	}
	return sources.result, true
}

// readCloserTail returns the newline-terminated records in the file's bounded
// tail, trimmed, with blank lines dropped, and false when the file cannot be
// read at all.
//
// The first fragment of a tail window is discarded because it starts mid-line.
// Only newline-terminated lines count; a fragment ending at io.EOF is a partial
// write and is dropped rather than parsed.
func readCloserTail(path string) ([]string, bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return nil, false
	}
	offset := int64(0)
	if info.Size() > parkedCloserTailBytes {
		offset = info.Size() - parkedCloserTailBytes
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, false
	}

	reader := bufio.NewReader(file)
	if offset > 0 {
		// The window starts mid-line, so the first fragment is a truncated
		// record. Discard everything through its newline; it is never parsed.
		if _, err := reader.ReadString('\n'); err != nil && err != io.EOF {
			return nil, false
		}
	}

	lines := make([]string, 0, 64)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err != io.EOF {
				return nil, false
			}
			break
		}
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines, true
}

// closerSources collects the two texts a closer can come from.
type closerSources struct {
	assistant string
	result    string
}

// addCloserSource folds one encoded record into the sources and reports whether
// it decoded.
//
// A later assistant record overwrites an earlier one, so the walk lands on the
// last record carrying text even when the final record is a tool call.
func addCloserSource(sources *closerSources, line string) bool {
	var record transcriptRecord
	if json.Unmarshal([]byte(line), &record) != nil {
		return false
	}
	switch record.Type {
	case "assistant":
		if text := assistantText(line); strings.TrimSpace(text) != "" {
			sources.assistant = text
		}
	case "result":
		if strings.TrimSpace(record.Result) != "" {
			sources.result = record.Result
		}
	}
	return true
}

// assistantText joins the text blocks of one encoded assistant record.
//
// A record with no text block yields "", which is what makes a tool-only last
// record produce no closer.
func assistantText(line string) string {
	var record transcriptRecord
	if json.Unmarshal([]byte(line), &record) != nil {
		return ""
	}
	var body messageBody
	if json.Unmarshal(record.Message, &body) != nil {
		return ""
	}
	texts := make([]string, 0, len(body.Content))
	for _, block := range body.Content {
		if block.Type == "text" {
			texts = append(texts, block.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// ClassifyParked turns a closer's last `⏰ Ends:` declaration into exactly one
// wait class.
//
// The returned bool is false when the closer carries no `⏰ Ends:` line at all —
// a `⏰ Next:` pointer alone is not a park. A declaration that names something
// this build cannot address safely falls through to ParkedUntil with a nil
// Deadline, so nothing out of range ever reaches a command or a dial.
func ClassifyParked(closer string) (ParkedDeclaration, bool) {
	text, ok := parkedDeclarationText(closer)
	if !ok {
		return ParkedDeclaration{}, false
	}
	declaration := ParkedDeclaration{Class: ParkedUntil, Text: text}
	if parkedCardPattern.MatchString(text) {
		declaration.Class = ParkedOnCard
		return declaration, true
	}
	if ref, ok := parkedPRRef(text); ok {
		declaration.Class = ParkedOnPR
		declaration.PR = ref
		return declaration, true
	}
	// ⚠️ The clock is checked BEFORE the host, and the order is load-bearing: a
	// declaration naming both a clock and a host token must bound at the clock,
	// because a `parked-on-host` row is never released by MAX_AGE_S — classifying
	// it as a host would pin the row past the clock it named.
	if deadline := parkedDeadline(text); deadline != nil {
		declaration.Class = ParkedUntil
		declaration.Deadline = deadline
		return declaration, true
	}
	if host, port, ok := parkedHost(text); ok {
		declaration.Class = ParkedOnHost
		declaration.Host = host
		declaration.Port = port
		return declaration, true
	}
	return declaration, true
}

// parkedDeclarationText returns the trimmed remainder of the last line carrying
// the machine-wait marker, and false when no line carries one.
func parkedDeclarationText(closer string) (string, bool) {
	text := ""
	found := false
	for _, line := range strings.Split(closer, "\n") {
		index := strings.Index(line, machineWaitEnds)
		if index < 0 {
			continue
		}
		text = strings.TrimSpace(line[index+len(machineWaitEnds):])
		found = true
	}
	return text, found
}

// parkedPRRef returns the first owner/repo#number token, if any.
func parkedPRRef(text string) (PullRequestRef, bool) {
	for _, token := range strings.Fields(text) {
		match := parkedPRPattern.FindStringSubmatch(token)
		if match == nil {
			continue
		}
		number, err := strconv.Atoi(match[3])
		if err != nil {
			continue
		}
		return PullRequestRef{Owner: match[1], Repo: match[2], Number: number}, true
	}
	return PullRequestRef{}, false
}

// parkedHost returns the first host token, defaulting the port to 22 when the
// token carries no port. A bare word, a token with more than one colon, and a
// dotted token that is not four valid octets are all rejected.
func parkedHost(text string) (string, int, bool) {
	for _, token := range strings.Fields(text) {
		if match := parkedHostPortPattern.FindStringSubmatch(token); match != nil {
			// ⚠️ A dotted-numeric name must pass the SAME octet range check the bare
			// IPv4 form does. Without it `999.1.1.1:80` classifies as parked-on-host,
			// which is never released by MAX_AGE_S — so the row is pinned forever
			// instead of falling through to parked-until. The name pattern accepts it
			// because it contains dots. Measured 2026-11-18 by the PR reviewer.
			if ipv4 := parkedIPv4Pattern.FindStringSubmatch(match[1]); ipv4 != nil &&
				!octetsValid(ipv4[1:]) {
				continue
			}
			port, err := strconv.Atoi(match[2])
			if err == nil && port >= 1 && port <= 65535 {
				return match[1], port, true
			}
			continue
		}
		if match := parkedIPv4Pattern.FindStringSubmatch(token); match != nil {
			if octetsValid(match[1:]) {
				return token, 22, true
			}
		}
	}
	return "", 0, false
}

// octetsValid reports whether every IPv4 octet parses and is 0-255.
func octetsValid(octets []string) bool {
	for _, octet := range octets {
		value, err := strconv.Atoi(octet)
		if err != nil || value < 0 || value > 255 {
			return false
		}
	}
	return true
}

// parkedDeadline returns the first token that parses as a clock, or nil when no
// token names one.
//
// ⚠️ `2006-01-02T15:04` is accepted alongside RFC3339 because the live
// declarations write that shape — `2026-11-18T14:30` parsed as neither RFC3339
// nor a bare date, so it fell to the MAX_AGE_S expiry instead of the clock it
// named. Measured 2026-11-18 in review.
//
// There is deliberately no `"2006-01-02 15:04"` layout: the token comes from
// strings.Fields, which never yields a space-containing token, so such a layout
// could never match.
func parkedDeadline(text string) *time.Time {
	layouts := []string{time.RFC3339, "2006-01-02T15:04", "2006-01-02"}
	for _, token := range strings.Fields(text) {
		for _, layout := range layouts {
			if deadline, err := time.ParseInLocation(layout, token, time.Local); err == nil {
				return &deadline
			}
		}
	}
	return nil
}

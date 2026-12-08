// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/errors"
)

// OperatorPrefix is the voice a board answer is delivered in.
//
// ⚠️ It is a provenance claim: a manager answering in its own voice must use
// `Manager answer, via supervisor:` instead, or the worker reads an inference as
// the operator's own words. The board IS the operator, so this is the prefix its
// answers carry.
const OperatorPrefix = "Operator answer, via supervisor:"

// ManagerPrefix is the voice a manager's board answer is delivered in. The
// store marks such an answer `answerer: manager`; it must never reach the
// worker wrapped in OperatorPrefix, which would turn a manager's decision into
// a claimed operator release.
const ManagerPrefix = "Manager answer, via supervisor:"

// ManagerAnswerer is the store's `answer.answerer` value for a manager's answer.
const ManagerAnswerer = "manager"

// GateAnswererAnsweredBy is the store's `answered_by` value the gate-answerer
// writes. It is the discriminator `via` names, so a gate-answerer answer is not
// recorded as the shared `wrapper` constant.
const GateAnswererAnsweredBy = "supervisor:gate-answerer"

// FreshnessSkew is how far an item may predate the park it would settle.
//
// The two timestamps are written by different processes, so an exact ordering
// cannot be asserted. It is small on purpose: the guard exists to stop an answer
// from an EARLIER gate settling a LATER park.
const FreshnessSkew = 5 * time.Second

// BoardItem is one attention-store item, in the shape the delivery arms read.
type BoardItem struct {
	ItemID          string `json:"item_id"`
	State           string `json:"state"`
	AnswerMechanism string `json:"answer_mechanism"`
	ProducerID      string `json:"producer_id"`
	// LivenessRef names the session this card's answer belongs to — its subject.
	// A manager that relays a worker's question posts with `owner:<worker>`, so
	// the answer must go to the worker, not the relaying manager. It is read in
	// preference to ProducerID; ProducerID is the fallback for a card that names
	// no session.
	LivenessRef string `json:"liveness_ref"`
	// DedupKey is the caller's fixed slug for a condition card. It is how a
	// producer recognises its OWN card already on the board, so a repeated cycle
	// posts nothing rather than relying on the store's own suppression alone.
	DedupKey   string        `json:"dedup_key"`
	Decision   string        `json:"decision"`
	Answers    []BoardAnswer `json:"answers"`
	Answer     *BoardAnswer  `json:"answer"`
	ResolvedBy string        `json:"resolved_by"`
	// AnsweredBy is the arm that answered the card, as the store records it:
	// `supervisor:gate-answerer` for the gate-answerer, `attention-board` for an
	// operator board click, `manager` for a by-hand answer_permission. It is the
	// only provenance the store exposes, so it is what lets `via` name the arm
	// instead of the shared `wrapper` constant.
	AnsweredBy string `json:"answered_by"`
	CreatedAt  string `json:"created_at"`
	// RequestID is the permission gate this card's answer settled — the wrapper's
	// own request id, not the store's item id. The store stamps it on the
	// open → answered transition from the answer body, so it is absent while the
	// card is open and on every card answered before the route carried it.
	//
	// It is the per-request identity `closeSettledCard` matches on: a producer
	// answers many parks over its life, so a card joined only by producer can be
	// stamped by an answer for a different gate.
	RequestID string `json:"request_id,omitempty"`
	// Payload is the card's operator-facing content. A permission card's payload
	// is `<ToolName>: <detail>`, which is what lets a card that carries no
	// RequestID still be joined to the park it was raised for.
	Payload string `json:"payload"`
}

// BoardAnswer is one answer unit inside an item.
type BoardAnswer struct {
	Kind   string   `json:"kind"`
	Value  string   `json:"value"`
	Values []string `json:"values"`
	Tab    string   `json:"tab"`
	// Answerer is whose answer this is — `operator` or `manager`. Empty on every
	// answer recorded before the store carried it, which reads as the operator's.
	Answerer string `json:"answerer"`
}

// BoardStore is the attention store's read and record surface.
type BoardStore interface {
	// Open lists the items currently open. The list is the render path and
	// carries open items only.
	Open(ctx context.Context) ([]BoardItem, error)
	// Get reads one item in any state — the post-transition read a settlement
	// needs.
	Get(ctx context.Context, itemID string) (BoardItem, error)
	// RecordAttempt records what this process observed about a delivery.
	//
	// targetSession is the session this arm actually typed into. It is stored on
	// the attempt record so a wrong-pane delivery is a store query rather than a
	// daemon-log dig: without it every record reads `delivered` with only a carrier
	// named, and a reader cannot tell a correct delivery from a misroute.
	RecordAttempt(
		ctx context.Context,
		itemID string,
		carrier string,
		outcome string,
		targetSession string,
	) error
	// Answer posts an answer to an open item, closing it out of the open queue. It
	// is how a manager's `answer_permission` closes the card that otherwise stays
	// open for a gate already settled. `decision` is `allow`/`deny` for a
	// permission card and empty for other kinds.
	//
	// requestID names the permission gate the answer settled. It is optional — an
	// empty value is the pre-route call every other card class still makes — and
	// when present the store stamps it on the item, so the card records WHICH gate
	// it settled rather than only that someone answered it.
	Answer(ctx context.Context, itemID string, answeredBy string, resolvedBy string, decision string, requestID string) error
}

// NewBoardStore creates a store client.
func NewBoardStore(baseURL string, client *http.Client) BoardStore {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &boardStore{baseURL: strings.TrimRight(baseURL, "/"), client: client}
}

type boardStore struct {
	baseURL string
	client  *http.Client
}

func (s *boardStore) Open(ctx context.Context) ([]BoardItem, error) {
	var items []BoardItem
	if err := s.getJSON(ctx, "/api/1.0/attention", &items); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *boardStore) Get(ctx context.Context, itemID string) (BoardItem, error) {
	var item BoardItem
	if err := s.getJSON(ctx, "/api/1.0/attention/"+itemID, &item); err != nil {
		return BoardItem{}, err
	}
	return item, nil
}

func (s *boardStore) RecordAttempt(
	ctx context.Context,
	itemID string,
	carrier string,
	outcome string,
	targetSession string,
) error {
	body, err := json.Marshal(map[string]string{
		"carrier":        carrier,
		"outcome":        outcome,
		"target_session": targetSession,
	})
	if err != nil {
		return errors.Wrapf(ctx, err, "marshal attempt failed")
	}
	url := s.baseURL + "/api/1.0/attention/" + itemID + "/attempt"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return errors.Wrapf(ctx, err, "build attempt request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return errors.Wrapf(ctx, err, "record attempt failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return errors.Errorf(ctx, "attempt record rejected with %d", resp.StatusCode)
	}
	return nil
}

// Answer posts one answer, closing an open item out of the open queue.
//
// A 404 or 409 means the card is already terminal (pruned, or answered by someone
// else), so the answer is a no-op rather than an error: the gate this call exists
// to close is already closed.
func (s *boardStore) Answer(
	ctx context.Context,
	itemID string,
	answeredBy string,
	resolvedBy string,
	decision string,
	requestID string,
) error {
	body := map[string]string{"answered_by": answeredBy}
	if resolvedBy != "" {
		body["resolved_by"] = resolvedBy
	}
	if decision != "" {
		body["decision"] = decision
	}
	// The gate this answer settled. Sent only when known: an absent field is the
	// store's own "no gate recorded" state, which is what every card class that
	// has no permission park behind it leaves it as.
	if requestID != "" {
		body["request_id"] = requestID
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return errors.Wrapf(ctx, err, "marshal answer failed")
	}
	url := s.baseURL + "/api/1.0/attention/" + itemID + "/answer"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(encoded))
	if err != nil {
		return errors.Wrapf(ctx, err, "build answer request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return errors.Wrapf(ctx, err, "post answer failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusConflict {
		return nil
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		return errors.Errorf(ctx, "answer rejected with %d", resp.StatusCode)
	}
	return nil
}

func (s *boardStore) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+path, nil)
	if err != nil {
		return errors.Wrapf(ctx, err, "build request failed")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return errors.Wrapf(ctx, err, "request %s failed", path)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return errors.Errorf(ctx, "store returned %d for %s", resp.StatusCode, path)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return errors.Wrapf(ctx, err, "decode %s failed", path)
	}
	return nil
}

// BoardDelivery carries a board answer to the park it settles.
//
// It runs in the DAEMON, once, rather than in every session's own supervisor:
// the wrapper is the process that holds the parks, so one poller reaches every
// child on this machine. That is the whole point of the slice — it is what lets
// the per-session node supervisor go away for the headless path.
type BoardDelivery struct {
	Supervisor Supervisor
	Store      BoardStore
	Decider    *PermissionDecider
	// AnswerTier resolves the manager that must answer a question-kind park.
	//
	// ⚠️ The zero value DELIVERS rather than defers — an unwired resolver, a read
	// failure and a cannot-tell verdict all settle the card. "Deliver when unsure"
	// costs one settle; "defer when unsure" costs a 15-minute auto-deny and a
	// worker that exits having done nothing.
	AnswerTier AnswerTierResolver
	// async runs the question-kind resolution off the tick path; nil means `go`.
	// The probe's timeout is 10 s against a 2 s interval, so a resolution must
	// never block the loop. Tests inject a synchronous runner.
	async func(func())
	// Interval is the fast cadence, used while anything is parked.
	Interval time.Duration
	// IdleInterval is the slow cadence, used with nothing parked. It is not zero:
	// a server holding no park still reads occasionally so the delivery trail
	// keeps its `failed` record.
	IdleInterval time.Duration
	// IdleCheck is how often the park set is re-examined without an HTTP read.
	IdleCheck time.Duration
	Carrier   string
}

// Run polls until the context is cancelled.
func (d *BoardDelivery) Run(ctx context.Context) error {
	interval := d.Interval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	idleInterval := d.IdleInterval
	if idleInterval <= 0 {
		idleInterval = 30 * time.Second
	}
	idleCheck := d.IdleCheck
	if idleCheck <= 0 {
		idleCheck = 250 * time.Millisecond
	}
	// The first read must always happen, so the watch set is populated.
	lastRead := time.Time{}
	watching := map[string]string{}
	for {
		parked := len(d.parkedSessions(ctx)) > 0
		due := lastRead.IsZero() || time.Since(lastRead) >= idleInterval
		if parked || due {
			lastRead = time.Now()
			d.tick(ctx, watching)
		}
		wait := idleCheck
		if parked {
			wait = interval
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// tick reads the open items, then settles every watched item that was answered.
func (d *BoardDelivery) tick(ctx context.Context, watching map[string]string) {
	items, err := d.Store.Open(ctx)
	if err != nil {
		log.Printf("board delivery: the store is unreadable, parks keep their own timeout: %v", err)
		return
	}
	for _, item := range items {
		if item.AnswerMechanism == "permission" || item.AnswerMechanism == "message" {
			watching[item.ItemID] = item.AnswerMechanism
		}
	}
	for itemID, mechanism := range watching {
		item, readErr := d.Store.Get(ctx, itemID)
		if readErr != nil {
			// Guarded per item: one pruned item must not wedge delivery for every
			// later item, and a dropped id must not be re-read forever.
			delete(watching, itemID)
			log.Printf("board delivery: item %s could not be read (%v) — dropped", itemID, readErr)
			continue
		}
		if item.State != "answered" {
			if item.State != "open" {
				delete(watching, itemID)
			}
			continue
		}
		// ⚠️ Delete only once the item is settled. Deleting first discards the
		// answer permanently on a transient failure — an unreadable session list
		// or a failed Answer — and the park then falls through to its own
		// fail-open timeout.
		if err := d.deliver(ctx, item, mechanism); err != nil {
			log.Printf("board delivery: item %s stays watched for retry: %v", itemID, err)
			continue
		}
		delete(watching, itemID)
	}
}

// deliver settles the park an answered item belongs to.
// It reports an error only for a transient failure the caller should retry; a
// card that can never settle anything reports nil, so it is dropped rather than
// re-read forever.
func (d *BoardDelivery) deliver(ctx context.Context, item BoardItem, mechanism string) error {
	sessions, err := d.Supervisor.List(ctx)
	if err != nil {
		return errors.Wrapf(ctx, err, "list sessions for %s", item.ItemID)
	}
	session := findSession(sessions, subjectSessionID(item))
	if session == nil {
		// Not this process's session: stay silent so ~N non-owners cannot
		// outvote the owner's real outcome.
		return nil
	}
	if session.Question == nil {
		// This process owns the session and it holds no park, so the park the
		// card answers is gone. Record a terminal attempt before dropping the
		// card: a silent drop is indistinguishable from an answer no carrier
		// ever tried, which is the gap SC4's probe cannot see.
		if d.Store != nil {
			if recordErr := d.Store.RecordAttempt(ctx, item.ItemID, d.carrier()+":park-gone", "failed", session.ID); recordErr != nil {
				log.Printf("board delivery: attempt record for %s failed: %v", item.ItemID, recordErr)
			}
		}
		return nil
	}
	question := *session.Question
	if d.refusesOtherPark(ctx, item, question, session.ID) {
		return nil
	}
	if mechanism == "message" && question.Kind == AnswerKindQuestion {
		// ⚠️ A question park is owned by the manager channel when a manager is
		// resolved for it. Resolve OFF the tick path: the probe's timeout is 10 s
		// against a 2 s interval, so a resolution must never block the loop.
		d.runAsync(func() { d.deliverQuestion(ctx, item, session, question) })
		return nil
	}
	return d.settle(ctx, item, session, question, mechanism)
}

// deliverQuestion settles a question-kind park only when no manager is resolved
// for it.
//
// ⚠️ A manager is resolved at DELIVERY time, not park time: one that died between
// the park and the card answer correctly reads "no manager" and delivers, where a
// park-time read would have deferred and stranded the worker.
//
// A failed settle is logged and not retried: `tick` has already dropped the item,
// and a question park falls through to the manager channel or its own timeout.
func (d *BoardDelivery) deliverQuestion(
	ctx context.Context,
	item BoardItem,
	session *Session,
	question Question,
) {
	if d.managerOwnsPark(ctx, session.ID) {
		log.Printf(
			"board delivery: item %s answers a question park — a manager is resolved; the manager channel owns it; not settling",
			item.ItemID,
		)
		return
	}
	if err := d.settle(ctx, item, session, question, "message"); err != nil {
		log.Printf("board delivery: item %s question delivery failed: %v", item.ItemID, err)
	}
}

// managerOwnsPark reports whether a manager is resolved for the worker's park.
//
// ⚠️ Fail safe on the zero value: an unwired resolver, a read failure and a
// cannot-tell verdict all DELIVER. "Deliver when unsure" costs one settle;
// "defer when unsure" costs a 15-minute auto-deny and a worker that exits having
// done nothing.
func (d *BoardDelivery) managerOwnsPark(ctx context.Context, workerID string) bool {
	if d.AnswerTier == nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, answerTierProbeTimeout)
	defer cancel()
	// ⚠️ The answerer must be NON-EMPTY: `answer-tier.py` exits 2 with no JSON
	// when either id is blank, which `Resolve` reports as a read failure and the
	// rule would then always deliver. The board arm is not a session, so it names
	// itself by its carrier; only `Expected`/`Tier` are read, never `Allowed`.
	tier, failure := d.AnswerTier.Resolve(probeCtx, workerID, d.carrier())
	if failure != "" {
		log.Printf(
			"board delivery: answer-tier probe for %q unavailable: %s — delivering",
			workerID, failure,
		)
		return false
	}
	return tier.Expected != "" && tier.Tier != AnswerTierCannotTell
}

// runAsync runs f off the delivery loop. Tests inject a synchronous runner so
// the decision is assertable without racing a goroutine.
func (d *BoardDelivery) runAsync(f func()) {
	if d.async != nil {
		d.async(f)
		return
	}
	go f()
}

// settle delivers one already-built answer and records the attempt.
func (d *BoardDelivery) settle(
	ctx context.Context,
	item BoardItem,
	session *Session,
	question Question,
	mechanism string,
) error {
	answer, ok := answerFor(item, mechanism, question, session)
	if !ok {
		return nil
	}
	if err := d.Supervisor.Answer(ctx, session.ID, question.RequestID, answer); err != nil {
		if d.Store != nil {
			if recordErr := d.Store.RecordAttempt(ctx, item.ItemID, d.carrier(), "failed", session.ID); recordErr != nil {
				log.Printf("board delivery: attempt record for %s failed: %v", item.ItemID, recordErr)
			}
		}
		return errors.Wrapf(ctx, err, "settle %s", question.RequestID)
	}
	if d.Decider != nil {
		decider := d.Decider
		if via := viaForAnsweredBy(item.AnsweredBy); via != "" {
			// A per-settle copy, never a mutation of the shared decider: settle is
			// reached from the tick loop and from a question-park goroutine, so
			// setting d.Decider.Via in place would race.
			copied := *d.Decider
			copied.Via = via
			decider = &copied
		}
		decider.RecordSettled(
			ctx, session.ID, PolicyContext{Cwd: session.Cwd}, question,
			answer.Behavior, DecidedByStore, answer.Message, nil,
		)
	}
	if d.Store != nil {
		if err := d.Store.RecordAttempt(ctx, item.ItemID, d.carrier(), "delivered", session.ID); err != nil {
			log.Printf("board delivery: attempt record for %s failed: %v", item.ItemID, err)
		}
	}
	log.Printf("board delivery: %s settled %s (%s)", mechanism, question.RequestID, item.ItemID)
	return nil
}

// viaForAnsweredBy maps the store's `answered_by` provenance to the `via` value
// the permission record carries. Only the gate-answerer is named today; every
// other arm — an operator board click, a by-hand answer_permission — keeps the
// default `wrapper`. A new answering arm extends this map, so `via` stays the
// field that separates arms rather than a constant.
func viaForAnsweredBy(answeredBy string) string {
	if answeredBy == GateAnswererAnsweredBy {
		return "gate-answerer"
	}
	return ""
}

// refusesOtherPark reports whether an item names a gate other than the current
// park, and records that refusal before returning.
//
// ⚠️ A card that names its gate settles only that gate. The session lookup in
// deliver joins by producer, and one producer runs many parks over its life, so
// without this an answer for an EARLIER park would release or block this one. The
// request id is the only per-request identity the store carries, so it decides
// alone when present.
//
// The mismatch is permanent, so the refusal is recorded as a terminal attempt and
// the caller drops the card: returning an error would re-watch it and retry it
// forever.
func (d *BoardDelivery) refusesOtherPark(
	ctx context.Context,
	item BoardItem,
	question Question,
	targetSession string,
) bool {
	if item.RequestID == "" || item.RequestID == question.RequestID {
		return false
	}
	log.Printf(
		"board delivery: item %s names gate %s but the current park is %s — refusing to settle",
		item.ItemID, item.RequestID, question.RequestID,
	)
	if d.Store != nil {
		if recordErr := d.Store.RecordAttempt(ctx, item.ItemID, d.carrier()+":park-gone", "failed", targetSession); recordErr != nil {
			log.Printf("board delivery: attempt record for %s failed: %v", item.ItemID, recordErr)
		}
	}
	return true
}

// answerFor builds the answer one answered item settles its park with.
//
// It reports false when the item cannot settle anything, so the caller neither
// answers nor records an attempt for a card that carried no verdict.
func answerFor(item BoardItem, mechanism string, question Question, session *Session) (Answer, bool) {
	switch mechanism {
	case "permission":
		if item.Decision != "allow" && item.Decision != "deny" {
			log.Printf("board delivery: item %s carries no decision", item.ItemID)
			return Answer{}, false
		}
		// The same freshness test the message arm applies. A permission card is
		// joined to a park by producer, so an old `allow` would otherwise release
		// a LATER park of the same worker — the one case where a stale answer
		// executes a command nobody approved.
		if stale(item, question) {
			log.Printf("board delivery: item %s predates its park — refusing to settle", item.ItemID)
			return Answer{}, false
		}
		// ⚠️ The arm guard, ported verbatim: a permission gate releases only on an
		// arm answer, and the sole exception is a board answer on a HEADLESS park.
		// A permission approval EXECUTES a command, so it is the one class a
		// scripted click must not be able to take; a tab worker answers in its own
		// tab, so a board answer for one is a defect rather than an answer.
		if item.ResolvedBy == "" && session.Mode != "headless" {
			log.Printf(
				"board delivery: item %s carries no resolved_by and its producer is not headless — refusing to release a permission gate",
				item.ItemID,
			)
			return Answer{}, false
		}
		return Answer{Kind: question.Kind, Behavior: item.Decision}, true
	case "message":
		return messageAnswer(item, question)
	default:
		return Answer{}, false
	}
}

// messageAnswer turns an answered `message` card into a park settlement.
//
// ⚠️ deny + a message, never allow: an allow runs an AskUserQuestion in a
// tty-less session, where it waits and the worker exits unanswered.
func messageAnswer(item BoardItem, question Question) (Answer, bool) {
	text := messageTextOf(item)
	if text == "" {
		log.Printf("board delivery: item %s carries no answer content", item.ItemID)
		return Answer{}, false
	}
	if stale(item, question) {
		log.Printf("board delivery: item %s predates its park — refusing to settle", item.ItemID)
		return Answer{}, false
	}
	return Answer{
		Kind:     question.Kind,
		Behavior: "deny",
		Message:  voicedMessage(item, text),
	}, true
}

// voicedMessage prefixes the answer text with the voice of the party who gave
// it. A manager's answer carries ManagerPrefix exactly once — the supervisor's
// gate answerer already writes it into the value — and never OperatorPrefix.
func voicedMessage(item BoardItem, text string) string {
	if !managerAnswered(item) {
		return OperatorPrefix + " " + text
	}
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, ManagerPrefix) {
		return trimmed
	}
	return ManagerPrefix + " " + trimmed
}

// managerAnswered reports whether a manager supplied any of the item's answer
// content.
func managerAnswered(item BoardItem) bool {
	if item.Answer != nil && item.Answer.Answerer == ManagerAnswerer {
		return true
	}
	for _, entry := range item.Answers {
		if entry.Answerer == ManagerAnswerer {
			return true
		}
	}
	return false
}

// stale reports whether an item was answered at an earlier gate than the park it
// would settle.
//
// The park is joined by producer, and one producer answers many cards over its
// life, so without this an old answer would settle a new park.
func stale(item BoardItem, question Question) bool {
	if item.CreatedAt == "" || question.RequestedAt.IsZero() {
		return false
	}
	createdAt, err := time.Parse(time.RFC3339, item.CreatedAt)
	if err != nil {
		return false
	}
	return createdAt.Before(question.RequestedAt.Add(-FreshnessSkew))
}

func (d *BoardDelivery) carrier() string {
	if d.Carrier != "" {
		return d.Carrier
	}
	return "claude-wrapper:board"
}

// parkedSessions returns the sessions holding a park right now.
func (d *BoardDelivery) parkedSessions(ctx context.Context) []Session {
	sessions, err := d.Supervisor.List(ctx)
	if err != nil {
		return nil
	}
	parked := make([]Session, 0, len(sessions))
	for _, session := range sessions {
		if session.Question != nil {
			parked = append(parked, session)
		}
	}
	return parked
}

// findSession returns the session whose id equals the given id.
func findSession(sessions []Session, id string) *Session {
	if id == "" {
		return nil
	}
	for index := range sessions {
		if sessions[index].ID == id {
			return &sessions[index]
		}
	}
	return nil
}

// subjectSessionID recovers the session a board item's answer belongs to.
//
// LivenessRef is the card's subject and is read first: `session:<id>` names the
// session directly, `owner:<id>` names the session the answer belongs to, and
// `heartbeat:<path>` names a file whose base name is the session id. ProducerID
// is the fallback, so a card with no ref — or one this code cannot parse — keeps
// the producer routing it had before.
//
// Mirrors `sessionIDFromItem` in attention-controller's pkg/provenance.go. The
// two must agree: the store resolves the same card for the operator's pane, and
// this resolves it for delivery, so a disagreement would send the answer and the
// operator to different sessions.
func subjectSessionID(item BoardItem) string {
	if id := sessionFromLivenessRef(strings.TrimSpace(item.LivenessRef)); id != "" {
		return id
	}
	return strings.TrimPrefix(strings.TrimSpace(item.ProducerID), "session:")
}

// sessionFromLivenessRef returns the session id a `liveness_ref` names, or "".
//
// The three legal markers are handled here rather than nested inside
// subjectSessionID so the fallback stays one line: an unparseable ref, an empty
// id after the marker, or no ref at all all yield "", which the caller reads as
// "fall back to the producer".
func sessionFromLivenessRef(ref string) string {
	if id, ok := strings.CutPrefix(ref, "session:"); ok {
		return strings.TrimSpace(id)
	}
	if id, ok := strings.CutPrefix(ref, "owner:"); ok {
		return strings.TrimSpace(id)
	}
	if path, ok := strings.CutPrefix(ref, "heartbeat:"); ok {
		base := filepath.Base(strings.TrimSpace(path))
		if base == "." || base == string(filepath.Separator) {
			return ""
		}
		return base
	}
	return ""
}

// messageTextOf renders an item's answer content as one line of text.
//
// A refusal rather than a default: an item that reads answered with no content is
// not an answer to anything, and settling a park on it would tell the worker it
// had been answered when nobody said anything.
func messageTextOf(item BoardItem) string {
	lines := make([]string, 0, len(item.Answers))
	for _, entry := range item.Answers {
		text := oneAnswerText(entry)
		if text == "" {
			return ""
		}
		if entry.Tab != "" {
			lines = append(lines, fmt.Sprintf("%s: %s", entry.Tab, text))
			continue
		}
		lines = append(lines, text)
	}
	if len(lines) > 0 {
		return strings.Join(lines, "\n")
	}
	if item.Answer != nil {
		return oneAnswerText(*item.Answer)
	}
	return ""
}

// oneAnswerText is one answer unit's text, or empty when it carries none.
//
// `skip` is empty deliberately: it is the operator declining to answer, which is
// not a thing to type at a worker.
func oneAnswerText(answer BoardAnswer) string {
	switch answer.Kind {
	case "text":
		return strings.TrimSpace(answer.Value)
	case "option":
		values := make([]string, 0, len(answer.Values))
		for _, value := range answer.Values {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				values = append(values, trimmed)
			}
		}
		if len(values) > 0 {
			return strings.Join(values, ", ")
		}
		return strings.TrimSpace(answer.Value)
	default:
		return ""
	}
}

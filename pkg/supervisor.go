// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"crypto/rand"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bborbe/attention-controller/pkg/windows"
	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

// SpawnOptions is what a caller may ask for when starting a child.
type SpawnOptions struct {
	Cwd              string `json:"cwd"`
	Model            string `json:"model"`
	PermissionMode   string `json:"permission_mode"`
	PermissionPrompt string `json:"permission_prompt"`
	// Env is merged OVER this process's environment, never substituted for it.
	//
	// A caller that resolved an environment for the child — a mode handover, a
	// router base URL, a per-call override — has no other way to hand it over,
	// and the loss is invisible from the outside: the child starts, answers and
	// behaves differently. Replacing the environment instead of merging would
	// drop PATH and HOME and break the child outright, which is why the
	// inherited half is always kept.
	Env map[string]string `json:"env"`
	// Role is the resolved role the spawn runs under (`agent`, `manager`, …).
	//
	// Carried into the session and the ledger row because the fleet caps count BY
	// it: a record with no role reads as a worker, so a headless manager would be
	// charged to the worker cap and never to the manager cap.
	Role string `json:"role,omitempty"`
	// Resume continues an existing conversation instead of starting one.
	//
	// The session's id is then the RESUMED id, so the record id and the child's
	// claude session id are the same value in both spawn shapes. Resuming an id
	// whose child is still running is refused (ErrSessionLive).
	Resume string `json:"resume"`
	// MCPConfigs are additional MCP config files, loaded alongside the generated
	// one.
	//
	// This is what makes a launcher's own config reachable: it arrives as a CLI
	// flag, not as a setting, so no setting source can reach it, and a child
	// without it has measurably fewer servers than its hand-started twin.
	MCPConfigs []string `json:"mcp_configs"`
	// Label is the agent's human name, carried into the permissions record so a
	// decision is attributable without a second lookup.
	Label string `json:"label"`
	// Vault is the vault the spawn is bound to. It decides which family state
	// root the session's directory is created under, so a spawn for a seibert task
	// lands in the seibert root. Empty means the primary root.
	Vault string `json:"vault,omitempty"`
	// Policy is a per-spawn policy overlay path, evaluated ahead of the user
	// overlay and the bundled defaults.
	//
	// A relative path resolves against the child's cwd, the same rule the node
	// server applies. A file that cannot be read refuses the spawn rather than
	// quietly becoming "no override".
	Policy string `json:"policy"`
	// Mode is "headless" or "interactive". Empty means headless, which is what
	// every wrapper child is today.
	//
	// ⚠️ It gates ONE thing: a board answer may release a `permission` gate only
	// for a headless producer. A tab worker answers its own prompts in its tab, so
	// a board click for one is a defect rather than an answer — and a permission
	// approval EXECUTES a command.
	Mode string `json:"mode"`
}

// Supervisor owns the claude children this process spawned.
//
// It owns them deliberately: a store that observes someone else's session can
// report a question, but only the process holding the child can answer it.
type Supervisor interface {
	Spawn(ctx context.Context, options SpawnOptions) (*Session, error)
	List(ctx context.Context) ([]Session, error)
	Get(ctx context.Context, id string) (*Session, error)
	Send(ctx context.Context, id string, text string) error
	// SetPermissionMode changes the permission mode of a running child and
	// returns the mode the child itself reports for it.
	//
	// The caller must hold the session lock: a control request written between
	// two steps of a sequence would land in the middle of a run.
	SetPermissionMode(ctx context.Context, id string, mode string) (string, error)
	Answer(ctx context.Context, id string, requestID string, answer Answer) error
	RegisterQuestion(ctx context.Context, id string, question Question) error
	// ForgetQuestion drops a request the child has stopped waiting on.
	//
	// It must be called when the child-facing tool's hold expires: without it the
	// session keeps reporting a question nothing is waiting on, so every later
	// read says "parked" and every later send returns that stale request instead
	// of awaiting its own turn.
	ForgetQuestion(ctx context.Context, id string, requestID string) error
	PollAnswer(ctx context.Context, requestID string) (PendingAnswer, error)
	Stop(ctx context.Context, id string) error
	Subscribe(ctx context.Context, id string) ([]Event, <-chan Event, func(), error)
	// SubscribeFrom streams a child's events from a resume point, so a client
	// whose connection broke can continue where it stopped instead of replaying
	// the session and re-delivering events it already consumed.
	//
	// from is a sequence number previously handed out in a frame id; a negative
	// value means "from the start of what is retained". ErrStreamGap reports that
	// the requested point is no longer retained, which a caller must surface
	// rather than silently substituting a different one.
	SubscribeFrom(ctx context.Context, id string, from int) (
		replay []Event, firstSeq int, live <-chan Event, cancel func(), err error)
	// Adopt registers every child a previous daemon left running, so a restart
	// does not lose the sessions streaming across it. It returns the adopted ids
	// and one row per record it did not adopt, with the reason — so a dropped
	// record is reported rather than silently pruned.
	Adopt(ctx context.Context) (AdoptReport, error)
	// Drain waits for each child to reach a turn boundary, up to bound, and
	// reports what it found. It never kills a child.
	Drain(ctx context.Context, bound time.Duration) DrainReport
	// EnforceStartupDeadline terminates every child that has rested in
	// StateStarting past the configured bound without ever emitting an init
	// event, and reports how many it stopped.
	//
	// StateStarting leaves only through applyInit, so a child that never emits
	// init is unreachable by every other closing verb — the idle reaper refuses
	// it `wrapper-busy` because it is not idle. This is the only mechanism that
	// can clear it without an external trigger.
	EnforceStartupDeadline(ctx context.Context) int
}

// NewSupervisor creates a Supervisor that runs the given claude binary.
//
// selfURL is this process's own base URL (e.g. "http://localhost:18090"); every
// child's permission tool is pointed at it so questions come back here.
//
// The supervisor deliberately takes no context. A child is bound to a durable
// event file and a FIFO, not to this process, so nothing about it should be
// cancelled when this process's own work ends — an earlier version bound the
// child to a process context and every daemon shutdown killed every worker.
func NewSupervisor(
	claudeBin string,
	now libtime.CurrentDateTimeGetter,
	selfURL string,
	store SessionStore,
) Supervisor {
	return NewSupervisorWithPolicy(
		context.Background(), claudeBin, now, selfURL, store, SupervisorPolicy{})
}

// SupervisorPolicy wires the in-process approval policy into a supervisor.
//
// It is a separate argument rather than a constructor option so a caller that
// has no policy (every existing test) keeps the old two-argument behaviour and
// gets an undecided park, which is what it had before this slice.
type SupervisorPolicy struct {
	// Decider applies the rules and writes the permissions record. Nil leaves
	// every park for the manager.
	Decider *PermissionDecider
	// PermissionTimeout is how long a headless park waits before it is denied.
	//
	// The wrapper is the only process that can release a headless child's park,
	// so this is where the 15-minute window the node server enforced now lives.
	// Zero disables the timeout entirely.
	PermissionTimeout time.Duration
	// Ledger receives the terminal verdict of every turn this supervisor closes.
	//
	// ⚠️ It belongs HERE, on the process that holds the child, and nowhere else.
	// The child's turn end is observable only from inside this process — the
	// event stream is read by the child's own tailer — so a second writer would
	// have to guess at it, and the node server's own terminal patch is retired in
	// favour of this one. Nil is legal: the child runs, and only the verdict is
	// unrecorded.
	Ledger LedgerReader
	// TaskResolver, when set, is consulted at every turn end: a child whose
	// anchored task is completed or aborted is closed once idle. Nil disables it.
	TaskResolver AnchoredTaskResolver
	// OpenCards, when set, is read before a headless worker is stopped: a
	// session with an open attention card is waiting on the operator and is kept.
	// A read error also keeps it — failing closed, because a store that cannot be
	// read may hold a card for any session. Nil means no store is configured and
	// is treated as "no cards", not as a read failure.
	OpenCards OpenCardReader
	// StandingGrants, when set, is read before a park is left for the manager: a
	// stored grant that covers this call releases it with no new card. Nil
	// disables the read, which is the behaviour every build before this field had.
	StandingGrants StandingGrantReader
	// TierGuard re-classifies the LIVE call before a standing grant releases it.
	// Its zero value refuses (Refusal fails closed), so a daemon that cannot
	// classify never releases a grant — the correct degradation.
	TierGuard PermissionTierGuard
}

// NewSupervisorWithPolicy creates a Supervisor with an approval policy.
func NewSupervisorWithPolicy(
	ctx context.Context,
	claudeBin string,
	now libtime.CurrentDateTimeGetter,
	selfURL string,
	store SessionStore,
	policy SupervisorPolicy,
	opts ...SupervisorOption,
) Supervisor {
	s := &supervisor{
		ctx:       ctx,
		claudeBin: claudeBin,
		now:       now,
		selfURL:   selfURL,
		store:     store,
		mutex:     sync.RWMutex{},
		sessions:  map[string]*child{},
		pending:   NewPending(),
		policy:    policy,
		ledger:    policy.Ledger,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

type supervisor struct {
	// ctx is the process lifetime. Goroutines the supervisor starts on its own
	// behalf — the policy timeout, the drain — read it so a draining daemon stops
	// them rather than leaving them to fire against a dead process.
	ctx       context.Context
	claudeBin string
	now       libtime.CurrentDateTimeGetter
	// afterFunc arms the deny timer and reports when it fires. Nil means a real
	// timer; a test injects one so the deadline computation and the answer race
	// are exercised deterministically instead of against the wall clock.
	afterFunc func(time.Duration) <-chan time.Time
	// selfURL is this process's own base URL, handed to every child's
	// permission tool so it reports its questions HERE.
	//
	// It is a field rather than the constant it used to be: a wrapper started on
	// any other port gave its children `http://localhost:18090`, so the child
	// registered its question against a different process — silently, because the
	// tool only logs a failed registration. Measured 2026-10-29 on a :18091
	// instance, where the child's question never reached the wrapper that spawned
	// it.
	selfURL string
	// exitRecorder writes how each child ended. Nil disables the record.
	exitRecorder SessionExitRecorder
	// parkCauses reads what the record says happened to a park, so the timeout denial
	// can name its cause. Nil yields an empty cause and the original sentence.
	parkCauses ParkCauseReader
	// store owns the durable half: the child's endpoints and the record that lets
	// a successor find them.
	store    SessionStore
	mutex    sync.RWMutex
	sessions map[string]*child
	// starting holds the ids of resume spawns in flight; see reserve.
	starting map[string]struct{}
	// liveness answers "is this session live right now" for a resume's target.
	// Nil means the foreign-live check in reserve is skipped, which is the
	// correct degradation for a supervisor built without a probe.
	liveness Liveness
	pending  Pending
	// policy is the in-process approval policy; the zero value leaves every park
	// for the manager.
	policy SupervisorPolicy
	// ledger is where a turn end files its terminal verdict. It is the policy's
	// own Ledger, copied here so a child does not read a struct the caller could
	// still mutate.
	ledger LedgerReader
	// parkWaker wakes the manager of a session whose gate just parked. Nil
	// disables the wake and leaves the park on its own timeout — the behaviour
	// every build before this field had.
	parkWaker ParkWaker
}

// Spawn starts one claude child in stream-json duplex mode.
//
// --include-partial-messages is load-bearing rather than cosmetic: without it
// the stream carries only completed assistant messages, so an open turn is not
// observable and State can only ever read idle between turns. The partial
// stream events are what make StateGenerating distinguishable from StateIdle.
//
// A resume is keyed by the RESUMED id, not a fresh one: one claude conversation
// is one record, however often it is resumed. Minting a new id per resume left
// the original record behind as `exited` under the claude session id while the
// live question sat under an id nothing else knew — so every reader that looked
// a session up by its claude id (the attention watcher, the board) found the
// dead record and refused an answer that was deliverable. Measured 2026-11-05 on
// session 5cceb1ea, whose live question sat under 127ca1b0.
//
// An exited record under that id is replaced. A live one is refused: two
// children on one conversation would both write its transcript, and the second
// would silently take over the first's record and question.
//
// ⚠️ Known window: the exited child's `--mcp-stdio` grandchild carries the same
// --session-id. It exits on its parent's stdin EOF, but a registration it had
// already in flight can land on the replacing record, where it used to hit the
// exited one and get 410. Such a question names a gate no running child waits
// on; answering it resolves nothing. Closing it needs a per-child generation in
// the MCP args, which is not worth the argv change for a sub-second window.
func (s *supervisor) Spawn(ctx context.Context, options SpawnOptions) (*Session, error) {
	id := newID()
	if options.Resume != "" {
		id = options.Resume
		if err := s.reserve(ctx, id); err != nil {
			return nil, err
		}
		defer s.release(id)
	}
	c, err := s.startChild(ctx, id, options)
	if err != nil {
		return nil, err
	}
	s.mutex.Lock()
	s.sessions[id] = c
	s.mutex.Unlock()
	return c.snapshot(), nil
}

func (s *supervisor) List(ctx context.Context) ([]Session, error) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	result := make([]Session, 0, len(s.sessions))
	for _, c := range s.sessions {
		result = append(result, *c.snapshot())
	}
	return result, nil
}

func (s *supervisor) Get(ctx context.Context, id string) (*Session, error) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	c, ok := s.sessions[id]
	if !ok {
		return nil, errors.Wrapf(ctx, ErrSessionNotFound, "unknown session %q", id)
	}
	return c.snapshot(), nil
}

// Subscribe streams one child's events: the replay of what it has already
// emitted, then everything that follows.
//
// The channel closes when the child exits, or when the caller falls more than
// subscriberBuffer events behind — the two cases are deliberately the same
// signal, because in both the stream has stopped being a faithful account of
// the child. Cancel must be called once the caller stops reading; it is safe to
// call more than once.
func (s *supervisor) Subscribe(ctx context.Context, id string) ([]Event, <-chan Event, func(), error) {
	replay, _, live, cancel, err := s.SubscribeFrom(ctx, id, -1)
	return replay, live, cancel, err
}

// SubscribeFrom streams one child's events from a resume point.
//
// firstSeq is the sequence number of replay[0]; a caller labels the events that
// follow the replay by counting up from firstSeq+len(replay). The child hands out
// no per-event number because Event is the child's own JSON, kept verbatim, and a
// supervision field smuggled into it would be a lie about what the child said.
func (s *supervisor) SubscribeFrom(
	ctx context.Context,
	id string,
	from int,
) ([]Event, int, <-chan Event, func(), error) {
	s.mutex.RLock()
	c, ok := s.sessions[id]
	s.mutex.RUnlock()
	if !ok {
		return nil, 0, nil, nil, errors.Wrapf(ctx, ErrSessionNotFound, "unknown session %q", id)
	}
	return c.subscribeFrom(from)
}

// DrainReport is what a shutdown found when it waited for turn boundaries.
type DrainReport struct {
	// Sessions is one row per child the daemon was holding when it drained.
	Sessions []DrainResult `json:"sessions"`
}

// DrainResult is one child's drain outcome.
type DrainResult struct {
	ID    string `json:"id"`
	State State  `json:"state"`
	// WaitedMillis is how long the drain held this child before giving up.
	WaitedMillis int64 `json:"waited_millis"`
	// Interrupted is true when the bound expired while the child was still
	// mid-turn, and Reason names why.
	//
	// Interrupted is a statement about the DRAIN, not about the child: the child
	// keeps running and is adopted by the next daemon. Recording it is what keeps
	// "the restart cost a turn boundary" and "the restart cut a turn short" from
	// reading the same afterwards.
	Interrupted bool   `json:"interrupted"`
	Reason      string `json:"reason,omitempty"`
}

// Drain waits for every child to reach a turn boundary, up to bound, and reports
// what it found. It never kills a child.
//
// The children are not this drain's to end: each one owns a durable event file
// and a FIFO, so it survives the daemon by construction. What a drain buys is the
// difference between a restart that lands between turns and one that lands inside
// one — the second is not an error, but a caller that asked for a clean stop is
// entitled to know which happened.
func (s *supervisor) Drain(ctx context.Context, bound time.Duration) DrainReport {
	s.mutex.RLock()
	children := make([]*child, 0, len(s.sessions))
	for _, c := range s.sessions {
		children = append(children, c)
	}
	s.mutex.RUnlock()

	results := make([]DrainResult, len(children))
	var waitGroup sync.WaitGroup
	for index, c := range children {
		waitGroup.Add(1)
		go func(index int, c *child) {
			defer waitGroup.Done()
			results[index] = s.drainOne(ctx, c, bound)
		}(index, c)
	}
	waitGroup.Wait()
	return DrainReport{Sessions: results}
}

// drainOne waits for one child's turn boundary.
func (s *supervisor) drainOne(ctx context.Context, c *child, bound time.Duration) DrainResult {
	deadline := time.Now().Add(bound)
	for {
		snapshot := c.snapshot()
		if snapshot.State != StateGenerating && snapshot.PendingTurns == 0 {
			return DrainResult{ID: c.id, State: snapshot.State}
		}
		if time.Now().After(deadline) {
			reason := fmt.Sprintf("drain bound %s expired with the turn still open", bound)
			if err := s.recordInterruption(ctx, c.id, reason); err != nil {
				log.Printf("WARNING: record interruption for %s failed: %v", c.id, err)
			}
			c.mutex.Lock()
			c.session.Interrupted = reason
			c.mutex.Unlock()
			return DrainResult{
				ID:           c.id,
				State:        snapshot.State,
				WaitedMillis: bound.Milliseconds(),
				Interrupted:  true,
				Reason:       reason,
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// recordInterruption writes the drain's verdict into the session's durable
// record, so it survives the daemon that wrote it.
func (s *supervisor) recordInterruption(ctx context.Context, id string, reason string) error {
	return s.store.Update(ctx, id, func(record *SessionRecord) {
		record.Interrupted = reason
	})
}

// persistQuestion writes the session's current question into its record, so a
// successor can restore it.
func (s *supervisor) persistQuestion(ctx context.Context, id string, question *Question) error {
	if err := s.store.Update(ctx, id, func(record *SessionRecord) {
		record.Question = question
	}); err != nil {
		return errors.Wrapf(ctx, err, "persist question for %s failed", id)
	}
	return nil
}

func (s *supervisor) Answer(ctx context.Context, id string, requestID string, answer Answer) error {
	s.mutex.RLock()
	c, ok := s.sessions[id]
	s.mutex.RUnlock()
	if !ok {
		return errors.Wrapf(ctx, ErrSessionNotFound, "unknown session %q", id)
	}
	if err := s.pending.Resolve(ctx, requestID, answer); err != nil {
		return err
	}
	c.clearQuestion(requestID)
	if err := s.persistQuestion(ctx, id, c.snapshot().Question); err != nil {
		log.Printf("WARNING: %v", err)
	}
	return nil
}

// syntheticModel is the message.model the child reports for a turn a local
// slash command answered instead of a model.
//
// Measured 2026-10-29: `/model <name>` written as a user turn produces an
// assistant event whose message.model is exactly this string. Storing it would
// replace the last real model with a value that names no model at all, so every
// later read would report it as the one that answered.
const syntheticModel = "<synthetic>"

// modelProbeTurn is written after a model change to obtain the new model's
// first real answer.
//
// A change cannot read its own effect: the `/model` command's own turn is
// synthetic. One cheap turn makes the read-back the next assistant event rather
// than an inference from the caller's argument.
const modelProbeTurn = "Reply with only the word OK."

// controlRequestTimeout bounds one control exchange. The child answers a
// set_permission_mode request immediately, so a silence here is a child that
// will never answer and must surface rather than hang the caller.
const controlRequestTimeout = 30 * time.Second

// Send writes one user turn to the child's stdin.
//
// Without this the wrapper can start a child and watch it, but never make it
// do anything — and a child that is never asked never reaches a permission
// gate, so the question path could not be exercised at all.
func (s *supervisor) Send(ctx context.Context, id string, text string) error {
	s.mutex.RLock()
	c, ok := s.sessions[id]
	s.mutex.RUnlock()
	if !ok {
		return errors.Wrapf(ctx, ErrSessionNotFound, "unknown session %q", id)
	}
	return c.send(ctx, text)
}

// SetPermissionMode changes the permission mode of a running child and returns
// the mode the child itself reports for it.
func (s *supervisor) SetPermissionMode(
	ctx context.Context,
	id string,
	mode string,
) (string, error) {
	if !isPermissionMode(mode) {
		return "", errors.Wrapf(ctx, ErrInvalidSessionChange,
			"permission mode %q is not one of %v", mode, AvailablePermissionModes())
	}
	s.mutex.RLock()
	c, ok := s.sessions[id]
	s.mutex.RUnlock()
	if !ok {
		return "", errors.Wrapf(ctx, ErrSessionNotFound, "unknown session %q", id)
	}
	return c.setPermissionMode(ctx, mode)
}

// RegisterQuestion records a permission request raised by the child's MCP tool.
func (s *supervisor) RegisterQuestion(ctx context.Context, id string, question Question) error {
	s.mutex.RLock()
	c, ok := s.sessions[id]
	s.mutex.RUnlock()
	if !ok {
		return errors.Wrapf(ctx, ErrSessionNotFound, "unknown session %q", id)
	}
	if c.isExited() {
		return errors.Wrapf(ctx, ErrSessionExited, "session %q exited", id)
	}
	question.RequestedAt = s.now.Now().Time()
	s.pending.Register(question.RequestID, question)
	c.setQuestion(question)
	// Persisted, because the question has to be answerable after a restart: the
	// tool that raised it is a grandchild of the child and outlives the daemon, so
	// a successor that forgot the request would make a deliverable answer
	// undeliverable. A park that cannot be persisted is refused rather than held:
	// a successor would find neither the question nor its timer, and the helper
	// would fall back to its default — the fail-open this timer exists to prevent.
	if err := s.persistQuestion(ctx, id, &question); err != nil {
		s.pending.Forget(question.RequestID)
		c.clearQuestion(question.RequestID)
		return err
	}
	// A park the policy already released needs no timeout: scheduling one would
	// leave a goroutine holding a 15-minute timer for the common case.
	if !s.applyPolicy(ctx, id, c, question) {
		s.scheduleTimeout(id, c, question)
		// The park stands, so somebody is waiting on a manager's turn. Wake that
		// manager now instead of leaving the wait to the next sweep tick.
		s.wakeParkOwner(ctx, id, question)
	}
	return nil
}

// resolvePolicy builds the rule set a child is spawned under.
//
// A relative per-spawn path resolves against the child's cwd, the same rule the
// node server applies. An unreadable overlay refuses the spawn: a typo must not
// quietly become "no override", which would apply the bundled rules to a worker
// the operator deliberately narrowed.
func (s *supervisor) resolvePolicy(
	ctx context.Context,
	options SpawnOptions,
) (PolicyContext, error) {
	// ⚠️ An empty cwd is resolved to this process's working directory rather than
	// left empty: `match: "cwd"` compares against it, so an empty one makes every
	// `Write`/`Edit` escalate — the bundled defaults would silently stop applying
	// to the workers they were written for.
	cwd := options.Cwd
	if cwd == "" {
		if resolved, err := os.Getwd(); err == nil {
			cwd = resolved
		}
	}
	spawnPath := options.Policy
	if spawnPath != "" && !filepath.IsAbs(spawnPath) && cwd != "" {
		spawnPath = filepath.Join(cwd, spawnPath)
	}
	rules, err := ResolvePolicy(ctx, spawnPath)
	if err != nil {
		return PolicyContext{}, errors.Wrapf(ctx, err, "resolve policy for spawn failed")
	}
	return PolicyContext{
		Label:      options.Label,
		Cwd:        cwd,
		PolicyPath: spawnPath,
		Rules:      rules,
	}, nil
}

// applyPolicy decides a permission park in-process.
//
// ⚠️ The decision happens HERE, not on a poll. This process holds the park, so
// an allow or deny is recorded and answered before the child's tool has made its
// first read — which is what removes the node server's 2-second interval from
// the latency of a policy-allowed prompt.
func (s *supervisor) applyPolicy(ctx context.Context, id string, c *child, question Question) bool {
	if s.policy.Decider == nil || !IsPermissionQuestion(question) {
		return false
	}
	verdict := s.policy.Decider.Decide(ctx, id, c.policy, question)
	if verdict.Action != ActionAllow && verdict.Action != ActionDeny {
		// A stored standing grant releases a call the rules escalate, before the
		// park is left for the manager. The live tier is re-classified inside
		// standingGrantAllows, so a store file never releases an operator-tier
		// action.
		if grant, ok := standingGrantAllows(
			ctx, s.policy.StandingGrants, s.policy.TierGuard, question,
		); ok {
			if s.releaseStandingGrant(ctx, id, c, question, grant) {
				return true
			}
		}
		// Escalate: leave the park exactly where it is, for the manager — and
		// record it, or the log reads as "the policy saw nothing".
		s.policy.Decider.RecordDecided(ctx, id, c.policy, question, verdict)
		return false
	}
	behavior := string(verdict.Action)
	// ⚠️ The answer's kind must match the park's. A question-class park answered
	// with a permission-kind answer is refused by the registry, which would leave
	// the park open while the log claimed it was released.
	kind := question.Kind
	if kind == "" {
		kind = AnswerKindPermission
	}
	if err := s.Answer(ctx, id, question.RequestID, Answer{
		Kind:     kind,
		Behavior: behavior,
	}); err != nil {
		log.Printf(
			"WARNING: policy %s for %s could not be delivered: %v",
			behavior, question.RequestID, err,
		)
		return false
	}
	// Recorded only now: the row means the policy released this park, so it must
	// follow the delivery rather than precede it.
	s.policy.Decider.RecordDecided(ctx, id, c.policy, question, verdict)
	matched := ""
	if rule := verdict.MatchedRule(); rule != nil {
		matched = *rule
	}
	log.Printf("policy %s %s for %s (%s)", behavior, question.ToolName, id, matched)
	return true
}

// scheduleTimeout denies a park nobody answered in time.
//
// The window is the node server's 15 minutes, and it lives here because this is
// the only process that can release a wrapper child's park. A timeout writes its
// own record: a deny that reached no log would be indistinguishable from a policy
// deny, which is the attribution gap `decided_by` exists to close.
// scheduleTimeout denies a park nothing settled, once the policy's window expires.
//
// ⚠️ It takes no caller context, deliberately. `RegisterQuestion` is called with
// the POST /question request's context, which is cancelled the moment that
// handler returns — watching it would end the timer immediately and the deny
// would never fire, leaving the child's own tool hold to answer `allow` by
// default. The timer is tied to the supervisor's lifetime and nothing else.
func (s *supervisor) scheduleTimeout(
	id string,
	c *child,
	question Question,
) {
	if s.policy.PermissionTimeout <= 0 {
		return
	}
	if question.ToolName == askUserQuestionToolName {
		// A question's timeout is the child tool's own hold; the wrapper only
		// times out a permission park, which is the one the policy can deny.
		return
	}
	// The deadline belongs to the PARK, not to this process. A park adopted by a
	// successor has already waited part of its window, and arming a fresh full
	// timeout would outlast the child tool's hold — handing the verdict back to
	// the tool's default, which is the fail-open this timer exists to prevent.
	requestedAt := question.RequestedAt
	if requestedAt.IsZero() {
		// A record written before RequestedAt was persisted carries no start
		// time; treat the park as starting now rather than never expiring.
		requestedAt = s.now.Now().Time()
	}
	deadline := requestedAt.Add(s.policy.PermissionTimeout)
	go func() {
		// A park whose deadline has already passed is denied at once: it is
		// overdue, and waiting another window would be the same fail-open one
		// restart later.
		if wait := deadline.Sub(s.now.Now().Time()); wait > 0 {
			var fired <-chan time.Time
			if s.afterFunc != nil {
				fired = s.afterFunc(wait)
			} else {
				timer := time.NewTimer(wait)
				defer timer.Stop()
				fired = timer.C
			}
			select {
			case <-s.ctx.Done():
				return
			case <-fired:
			}
		}
		pending, err := s.pending.Peek(question.RequestID)
		if err != nil || pending.Answered || pending.Question.RequestID == "" {
			return
		}
		if err := s.Answer(s.ctx, id, question.RequestID, Answer{
			Kind:     AnswerKindPermission,
			Behavior: "deny",
			Message:  timeoutDenialMessage(question.ToolName, s.policy.PermissionTimeout, s.parkCause(question.RequestID)),
		}); err != nil {
			log.Printf("WARNING: permission timeout for %s could not be delivered: %v",
				question.RequestID, err)
			return
		}
		latency := int(s.now.Now().Time().Sub(requestedAt).Milliseconds())
		if s.policy.Decider != nil {
			s.policy.Decider.RecordSettled(
				s.ctx, id, c.policy, question,
				"deny", DecidedByTimeout,
				timeoutDenialMessage(question.ToolName, s.policy.PermissionTimeout, s.parkCause(question.RequestID)), &latency,
			)
		}
		log.Printf("permission timeout: denied %s for %s after %s",
			question.ToolName, id, s.policy.PermissionTimeout)
	}()
}

// timeoutDenialMessage is the text a timeout deny delivers to the child.
//
// A bare `denied by claude-wrapper` after a 15-minute wait tells the worker it
// was refused and nothing else: not that the request was escalated rather than
// judged, not that a manager could still release it, and not what to do next.
// The timeout is the one denial a headless worker can act on — the park was
// escalated to the manager that owns it, so the message names that route.
//
// ⚠️ One sentence for both outcomes is the defect this exists to remove: a park
// that reached NO answerer and a park a manager was REFUSED must not both read
// as "nothing happened", because they need different fixes. `cause` carries what
// the record says — the wake ledger's result token and the classifier's refusal —
// and appends it, so the worker can tell which of the two it hit.
func timeoutDenialMessage(toolName string, hold time.Duration, cause ParkCause) string {
	if toolName == "" {
		toolName = "the command"
	}
	message := fmt.Sprintf(
		"claude-wrapper: %s was escalated to your manager and not answered within %s; "+
			"nothing was authorised. Route it to your manager (SendMessage) or have the manager "+
			"answer the parked gate, then retry.",
		toolName, hold,
	)
	return message + causeClause(cause)
}

// parkCause reads what the record says happened to `gateID`. A supervisor with no
// reader yields an empty cause, and the denial keeps its original sentence.
func (s *supervisor) parkCause(gateID string) ParkCause {
	if s.parkCauses == nil {
		return ParkCause{}
	}
	return s.parkCauses.Cause(gateID)
}

// PollAnswer reports whether the pending request has been answered yet.
func (s *supervisor) PollAnswer(ctx context.Context, requestID string) (PendingAnswer, error) {
	return s.pending.Peek(requestID)
}

// ForgetQuestion drops a request nothing is waiting on any more.
func (s *supervisor) ForgetQuestion(ctx context.Context, id string, requestID string) error {
	s.mutex.RLock()
	c, ok := s.sessions[id]
	s.mutex.RUnlock()
	if !ok {
		return errors.Wrapf(ctx, ErrSessionNotFound, "unknown session %q", id)
	}
	// Bind the request to its owning session before dropping it. Forget is keyed
	// by request id alone, so without this a caller naming the wrong session
	// would discard another session's waiter — leaving that park without its
	// daemon-side timeout and its helper to fall back to its default.
	current := c.snapshot().Question
	if current == nil {
		return nil
	}
	if current.RequestID != requestID {
		return errors.Wrapf(
			ctx,
			ErrAnswerUnsupported,
			"session %q is parked on %q, not %q",
			id, current.RequestID, requestID,
		)
	}
	s.pending.Forget(requestID)
	c.clearQuestion(requestID)
	if err := s.persistQuestion(ctx, id, c.snapshot().Question); err != nil {
		log.Printf("WARNING: %v", err)
	}
	return nil
}

func (s *supervisor) Stop(ctx context.Context, id string) error {
	s.mutex.RLock()
	c, ok := s.sessions[id]
	s.mutex.RUnlock()
	if !ok {
		return errors.Wrapf(ctx, ErrSessionNotFound, "unknown session %q", id)
	}
	// The daemon sends this kill, so it names itself rather than recording the
	// signal as coming from outside the process.
	return c.stopWithSender(ctx, "stop-api")
}

// StopAs stops a session and names the job doing it, so the exit record can
// attribute the kill. It is the attribution-aware sibling of Stop; a caller
// that does not know its own name uses Stop.
func (s *supervisor) StopAs(ctx context.Context, id string, sender string) error {
	s.mutex.RLock()
	c, ok := s.sessions[id]
	s.mutex.RUnlock()
	if !ok {
		return errors.Wrapf(ctx, ErrSessionNotFound, "unknown session %q", id)
	}
	return c.stopWithSender(ctx, sender)
}

// newID returns a random UUID v4.
//
// It must be a UUID: `claude --session-id` rejects anything else outright
// ("Invalid session ID. Must be a valid UUID."), and the child exits before
// producing a single event — which reads as a spawn that silently failed.
func newID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand failing is not recoverable in any useful way here.
		panic(err)
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", buf[0:4], buf[4:6], buf[6:8], buf[8:10], buf[10:16])
}

func (s *supervisor) startChild(ctx context.Context, id string, options SpawnOptions) (*child, error) {
	// Validated first, so a refusal costs no temp file: writeMCPConfig below
	// already writes one, and a rejected spawn must leave nothing behind.
	if err := validateEnv(ctx, options.Env); err != nil {
		return nil, err
	}
	if err := validateArgv(ctx, options); err != nil {
		return nil, err
	}
	// Resolved BEFORE the child starts: an unreadable overlay must refuse the
	// spawn with no process behind it, not return an error while a live, unreaped
	// child holds stdin and an undrained stdout pipe.
	policy, err := s.resolvePolicy(ctx, options)
	if err != nil {
		return nil, err
	}
	options.Model = childModel(id, options.Model)
	mcpConfig, err := writeMCPConfig(ctx, id, s.selfURL, s.childHold())
	if err != nil {
		return nil, err
	}
	files, err := s.store.Create(ctx, SessionRecord{
		ID:        id,
		Cwd:       options.Cwd,
		Options:   options,
		Vault:     options.Vault,
		StartedAt: s.now.Now().Time().UTC(),
	})
	if err != nil {
		return nil, err
	}
	// exec.Command, never exec.CommandContext: a child bound to a context dies
	// with it, and this child is supposed to outlive the daemon that spawned it.
	// That binding was the second half of the "every restart kills every worker"
	// defect — the first half was the daemon dying, which took the pipes with it.
	// #nosec G204 -- claudeBin is an operator-supplied flag, never request input.
	cmd := exec.Command(s.claudeBin, buildArgs(id, options, mcpConfig)...)
	cmd.Dir = options.Cwd
	// The child inherits THIS process's environment unless it is given its own,
	// so a caller's resolved environment would otherwise be discarded without a
	// word — the child starts, answers, and behaves differently.
	cmd.Env = spawnEnv(os.Environ(), options.Env)
	cmd.Stdin = files.ChildStdin
	cmd.Stdout = files.EventsWriter
	// The child is given its OWN write end of its own stdin, so a parent death
	// never produces an EOF on it. A FIFO reports EOF when its last writer closes,
	// and without this descriptor the daemon is that writer — so the child would
	// read EOF the instant the daemon died and finish its input stream, which is
	// how a survivor would still lose its turn. The descriptor is held, never
	// written: it exists only to keep the FIFO open from the child's own side.
	cmd.ExtraFiles = []*os.File{files.ChildStdin}
	// Setsid detaches the child from this process's session and process group, so
	// the group-wide signal launchd sends when the job stops cannot reach it. The
	// child has to outlive a `launchctl kickstart -k`, and that kill is delivered
	// to the group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = files.Stdin.Close()
		_ = files.ChildStdin.Close()
		_ = files.EventsWriter.Close()
		_ = s.store.Remove(ctx, id)
		return nil, errors.Wrapf(ctx, err, "start claude failed")
	}
	// The child now holds its own copies of the child-side descriptor (stdin and
	// the ExtraFiles keep-alive), so the daemon's copy is closed. The daemon keeps
	// writing through files.Stdin, which never passed through Fd() and so still
	// accepts a write deadline.
	_ = files.ChildStdin.Close()
	// The child holds its own copy of both endpoints now, so the spawning side
	// closes its stdout handle: a regular file needs no reader-side keep-alive, and
	// leaving it open would keep the file alive for the daemon's lifetime for no
	// benefit.
	_ = files.EventsWriter.Close()

	record, childStart := s.newSessionRecord(id, cmd.Process.Pid, options)
	if err := s.store.Save(ctx, record); err != nil {
		// The child is already running and adoptable by its pid only if the record
		// says so; a record that cannot be written means the next daemon will not
		// find it. Killing it here would be the old defect, so it keeps running and
		// the loss is logged.
		log.Printf("WARNING: session %s is not adoptable: %v", id, err)
	}

	c := &child{
		id:           id,
		pid:          cmd.Process.Pid,
		procStart:    childStart,
		now:          s.now,
		cmd:          cmd,
		stdin:        files.Stdin,
		eventsPath:   files.EventsPath,
		subscribers:  map[int]chan Event{},
		tailDone:     make(chan struct{}),
		policy:       policy,
		ledger:       s.ledger,
		exitRecorder: s.exitRecorder,
		ctx:          s.ctx,
		taskResolver: s.policy.TaskResolver,
		openCards:    s.policy.OpenCards,
		session: Session{
			ID:        id,
			State:     StateStarting,
			Stall:     &Stall{},
			Controls:  []Control{ControlMessage},
			Cwd:       options.Cwd,
			Mode:      sessionMode(options.Mode),
			Role:      options.Role,
			StartedAt: s.now.Now().Time().UTC(),
		},
	}
	//nolint:gosec // the child outlives every request; there is no request ctx to inherit
	go c.tail()
	go c.watch()
	return c, nil
}

// DefaultPermissionMode is how a child is spawned unless the caller says
// otherwise.
//
// `auto` rather than `bypassPermissions`: auto approves what policy permits and
// routes the remainder to the permission-prompt tool, which is what makes a
// pending question observable at all. Measured 2026-10-28, `--permission-prompts
// host` emits no control_request on stdout or stderr, so a child that asks with
// no tool configured blocks until killed — the failure this default avoids.
const DefaultPermissionMode = "auto"

// DefaultPermissionTimeout is how long an unanswered headless park waits before
// it is denied.
//
// ⚠️ READ from windows.Default, never a literal here. Rule R17 requires a
// channel's window to outlast the card's route to its last answerer, and a
// headless permission card climbs goal (120 s) → topic (300 s) → fleet (600 s)
// → operator. The definition is `attention-controller`'s
// `pkg/windows/windows.json`; a second copy of the number is what let it sit
// below that route.
var DefaultPermissionTimeout = windows.Default.HeadlessPark()

// childHoldMargin keeps the child's own hold just past the daemon's timeout, so
// the daemon's deny is the verdict the tool reads rather than the tool giving up
// first with its own default.
const childHoldMargin = time.Minute

// childHold is how long a child's permission tool waits for an answer.
//
// Zero timeout (no policy wired) keeps the historical 90-second hold: with no
// daemon-side timeout there is nothing to wait for, and a child parked forever on
// an unanswered prompt is the failure the channel exists to avoid.
func (s *supervisor) childHold() time.Duration {
	if s.policy.PermissionTimeout <= 0 {
		return 90 * time.Second
	}
	return s.policy.PermissionTimeout + childHoldMargin
}

// sessionMode resolves a spawn's mode, defaulting to headless.
//
// Empty means headless because every child this daemon spawns today is one: a
// tab worker arrives with slice 2 and names itself then.
func sessionMode(mode string) string {
	if mode == "interactive" {
		return "interactive"
	}
	return "headless"
}

// holdArgs renders the child tool's hold as CLI arguments.
func holdArgs(hold time.Duration) []string {
	if hold <= 0 {
		return nil
	}
	return []string{"--mcp-hold", hold.String()}
}

// fallbackModelLauncher names the launcher whose model a child runs on when no
// caller, task or vault launcher resolved one.
//
// A child is a bare `claude --print`, so with no `--model` it takes Claude
// Code's own default from settings.json, which the router sends to the
// Anthropic subscription rather than deepseek. Measured 2026-11-12: a headless
// worker with no `--model` sent `claude-opus-5-5` while every other worker
// carried `deepseek-v4-flash-max[1m]`. Deliberately global — it applies only
// when every narrower source resolved nothing.
const fallbackModelLauncher = "cc-private-deepseek"

// resolveChildModel returns model, or fallbackLauncher's model when model is
// blank. "" only when the fallback launcher cannot be read either.
func resolveChildModel(model, fallbackLauncher string) string {
	if model = strings.TrimSpace(model); model != "" {
		return model
	}
	return LauncherModel(fallbackLauncher)
}

// childModel resolves the model a spawn passes to its child and warns when
// none resolved, since that child silently runs on Claude Code's default.
func childModel(id, model string) string {
	resolved := resolveChildModel(model, fallbackModelLauncher)
	if resolved == "" {
		log.Printf(
			"WARNING: spawn %s: no model resolved (fallback launcher %q unreadable); child runs on Claude Code's default",
			id,
			fallbackModelLauncher,
		)
	}
	return resolved
}

// buildArgs pins the flags the wrapper depends on. The stream formats are
// --print-only, which is why phase 1 wraps only children it spawns.
func buildArgs(id string, options SpawnOptions, mcpConfig string) []string {
	mode := options.PermissionMode
	if mode == "" {
		mode = DefaultPermissionMode
	}
	args := []string{
		"--print",
		"--verbose",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--include-partial-messages",
	}
	// Resuming and minting an id are mutually exclusive: the resumed
	// conversation already has one, and passing both would leave the CLI holding
	// two identities for a single conversation.
	if options.Resume != "" {
		args = append(args, "--resume", options.Resume)
	} else {
		args = append(args, "--session-id", id)
	}
	args = append(args,
		"--permission-mode", mode,
		// --mcp-config is variadic, so the extra files belong immediately after
		// the generated one and before the next flag.
		"--mcp-config", mcpConfig,
	)
	args = append(args, options.MCPConfigs...)
	args = append(args, "--permission-prompt-tool", "mcp__claude-wrapper__"+PermissionToolName)
	if options.Model != "" {
		args = append(args, "--model", options.Model)
	}
	// The label is the session's display name and the join key a reap or a
	// session-connect resolves a live child by. Without --name the CLI derives a
	// name (e.g. private-personal-a3), which joins to nothing. An empty label
	// keeps that derived name, so the option stays optional.
	if options.Label != "" {
		args = append(args, "--name", options.Label)
	}
	if options.PermissionPrompt != "" {
		args = append(args, "--permission-prompts", options.PermissionPrompt)
	}
	return args
}

// validateEnv refuses an environment key that cannot be expressed as KEY=VALUE.
//
// Refused rather than filtered, on the same reasoning the option itself exists
// for: a key silently dropped is a value the child does not have, and a child
// missing one value looks exactly like one that was never given it.
//
// A NUL in the VALUE is refused too, and not for symmetry: execve treats each
// entry as an opaque NUL-terminated string, so a value containing one reaches
// os/exec and fails at cmd.Start with EINVAL — which surfaces as a 500 for what
// is plainly a caller error, the exact confusion the statusFor mapping exists to
// avoid.
func validateEnv(ctx context.Context, env map[string]string) error {
	for key, value := range env {
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return errors.Wrapf(ctx, ErrInvalidSpawnOptions, "env key %q is not a valid environment name", key)
		}
		if strings.ContainsRune(value, 0) {
			return errors.Wrapf(ctx, ErrInvalidSpawnOptions, "env value for %q contains a NUL byte", key)
		}
	}
	return nil
}

// uuidPattern is the shape `claude` accepts for a session id. newID mints one
// and its doc records the CLI's refusal ("Invalid session ID. Must be a valid
// UUID.") when the shape is wrong; `--resume` takes the same kind of value, so a
// malformed one has to be refused here rather than left to exit before producing
// a single event.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// validateArgv refuses values that would not reach the child as the argument
// they look like.
//
// ⚠️ This is not cosmetic validation. `--mcp-config` is VARIADIC, so every entry
// is appended straight into argv — an entry beginning with `-` is parsed as a
// FLAG rather than a path, and `mcp_configs: ["--dangerously-skip-permissions"]`
// would silently change the child's permission posture instead of being refused.
// The same reasoning covers `resume`, which sits immediately after `--resume` and
// would otherwise consume the next flag as its value.
func validateArgv(ctx context.Context, options SpawnOptions) error {
	for _, config := range options.MCPConfigs {
		if config == "" {
			return errors.Wrapf(ctx, ErrInvalidSpawnOptions, "mcp_configs contains an empty entry")
		}
		if strings.HasPrefix(config, "-") {
			return errors.Wrapf(ctx, ErrInvalidSpawnOptions,
				"mcp config %q begins with '-' and would be parsed as a flag", config)
		}
		// Same reason as the env-value check: a NUL survives JSON, is rejected by
		// os/exec at cmd.Start, and surfaces as a 500 for what is plainly a caller
		// error. `resume` cannot carry one — uuidPattern already excludes it.
		if strings.ContainsRune(config, 0) {
			return errors.Wrapf(ctx, ErrInvalidSpawnOptions, "mcp config %q contains a NUL byte", config)
		}
	}
	if options.Resume != "" && !uuidPattern.MatchString(options.Resume) {
		return errors.Wrapf(ctx, ErrInvalidSpawnOptions, "resume %q is not a UUID", options.Resume)
	}
	return nil
}

// childEnv merges overrides over the inherited environment.
//
// An override REPLACES the inherited value for its key rather than appending a
// second copy: a duplicated key resolves to whichever copy the child reads
// first, which is not something a caller can observe from outside. Keys are
// emitted in sorted order so one spawn's environment is reproducible.
func childEnv(inherited []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return inherited
	}
	merged := make([]string, 0, len(inherited)+len(overrides))
	for _, entry := range inherited {
		if key, _, ok := strings.Cut(entry, "="); ok {
			if _, replaced := overrides[key]; replaced {
				continue
			}
		}
		merged = append(merged, entry)
	}
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		merged = append(merged, key+"="+overrides[key])
	}
	return merged
}

// child is one running claude process and the state read off its stream.
type child struct {
	mutex   sync.RWMutex
	writeMu sync.Mutex
	// writeTimeout bounds one stdin write. Zero means defaultChildWriteTimeout.
	writeTimeout time.Duration
	// writeBroken is set, under writeMu, when a write timed out. A timed-out write
	// may have put part of a JSONL line into the FIFO, so any later line would be
	// spliced onto it; every later write is refused instead.
	writeBroken bool
	id          string
	pid         int
	// procStart is the child process's own start time, captured at spawn or
	// adoption. Together with pid it identifies one process instance, so a holder
	// whose pid was reused by an unrelated process can be proved stale rather than
	// read as live. Zero means unknown, which never proves reuse.
	procStart   time.Time
	now         libtime.CurrentDateTimeGetter
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	eventsPath  string
	lastEventAt time.Time
	session     Session
	// events retains what the child has already emitted so a subscriber that
	// arrives mid-turn still sees the turn it missed.
	events []Event
	// firstSeq is the sequence number of events[0]. Sequence numbers are line
	// indexes in the event file, which is what makes them stable across a restart:
	// a resume point handed to a client before the restart still names the same
	// line afterwards.
	firstSeq int
	// subscribers holds one channel per live Subscribe caller, keyed by an id
	// that only exists so cancel can find its own entry.
	subscribers map[int]chan Event
	nextSubID   int
	// pendingTurns counts turns written here that the child has not closed.
	//
	// It is the only signal that covers the gap between our write and the
	// child's own message_start: State still reads idle in that window, so a
	// caller that wrote a turn would be invisible to anything reading State.
	pendingTurns int
	// zeroTurns tracks the turn in flight, so a close that produced nothing can be
	// told apart from a finished turn — see retryZeroTurn.
	zeroTurns zeroTurnGuard
	// retrying is set while a zero-turn re-send has been decided but not yet
	// written. It is a reservation, not a status: the retry spends its budget
	// under this mutex and then releases it to write, so without the flag a
	// duplicate turn end arriving in that window would read the child idle and
	// SIGKILL it before the re-send's own pendingTurns++ landed — losing the one
	// attempt the budget allows. keepReasonLocked reads it as an open turn.
	retrying bool
	// procGone reports that the child's process is no longer running. The tailer
	// reads it to decide whether an empty read means "wait" or "finished", which is
	// what lets it drain the last events before the session is settled.
	procGone atomic.Bool
	// lastKillSender names the daemon job that signalled this child, and
	// lastKillSignal is the signal it sent. Both are written under mutex
	// immediately before the signal is delivered, so reap can attribute the exit
	// to the job that caused it rather than reporting an anonymous kill.
	lastKillSender string
	lastKillSignal syscall.Signal
	// exitSignal is the signal recovered from the reaped WaitStatus. It is the
	// only place the signal survives: exec.ExitCode() collapses a signal kill to
	// -1. Zero for an adopted child, which was never Wait'ed.
	exitSignal syscall.Signal
	// tailDone closes once the event tailer has returned, so the watcher settles
	// the session only after every event the child wrote has been applied.
	tailDone chan struct{}
	// policy is the rule set this child was SPAWNED under, held so a park is
	// judged by the overlay in force at spawn rather than by whatever the files
	// say when it parks.
	policy PolicyContext
	// ledger receives this child's terminal verdicts. Nil is legal — the child
	// runs and only the verdict goes unrecorded.
	ledger LedgerReader
	// ledgerMu serializes this child's ledger writes, and ledgerSeq is the turn
	// sequence of the newest one already written.
	//
	// ⚠️ **The pair exists because the writes are asynchronous and turns are not.**
	// A turn's verdict is filed off the event loop, so it can still be in flight
	// when the manager writes the NEXT turn — and a late verdict landing after that
	// turn's re-open would leave a running worker reading `done`. Guarding the row
	// with the turn's own sequence drops the stale write instead of reordering the
	// row, which the store has no compare-and-set to prevent.
	ledgerMu  sync.Mutex
	ledgerSeq uint64
	// ledgerTerminalTurn is the newest turn whose TERMINAL verdict has been written.
	//
	// ⚠️ It exists because `ledgerSeq` alone cannot order a re-open against a
	// verdict for the SAME turn: the send path re-opens turn N with `running` and
	// reap may write turn N's `error` first if the child dies in between, after
	// which a late `running` write would pass a `turn < ledgerSeq` guard and leave a
	// dead turn reading live. A re-open therefore never overwrites a terminal write
	// for its own turn; a terminal write always may.
	ledgerTerminalTurn uint64
	// turnSeq counts the turns this child has been asked for, under c.mutex. It is
	// the ordering key above, and the last value names the turn that was open when
	// the child left.
	turnSeq uint64
	// ctx is the process lifetime, so a ledger write still in flight when the
	// daemon stops is cancelled with it instead of outliving the process that
	// could report it.
	ctx context.Context
	// taskResolver finds this session's anchored task at turn end; nil disables
	// close-on-terminal-task.
	taskResolver AnchoredTaskResolver
	// openCards is the attention store, consulted before a headless worker is
	// stopped: an open card means the worker is waiting on the operator, and
	// stopping it would orphan exactly that card. Nil means no store is
	// configured, which is "no cards" — not an unreadable one.
	openCards OpenCardReader
	// ending is set under c.mutex at the moment a headless stop commits to
	// killing the child, so `send` refuses a turn that would otherwise be
	// accepted and then lost by the kill. It is never cleared on the stop path:
	// the child is gone. A failed kill clears it.
	ending bool
	// cardRetries counts consecutive attention-store read failures for this
	// child, under c.mutex. It bounds the keep-after-a-store-error branch: a keep
	// with no re-check turns a transient outage into a permanent leak, so the
	// budget is finite and the last attempt stops the child anyway.
	cardRetries int
	// cardRetryTimer is the armed re-check, or nil. Kept so `reap` can cancel it:
	// an uncancelled timer fires against a pid that may already be reused, and
	// this path ends in a SIGKILL.
	cardRetryTimer *time.Timer
	// cardRetryDelayValue overrides the re-check interval. Zero uses the package
	// default; a test sets it so the stop-after-budget path runs without waiting.
	cardRetryDelayValue time.Duration
	// exitRecorder is the daemon's exit store; nil means the record is disabled.
	exitRecorder SessionExitRecorder
}

func (c *child) snapshot() *Session {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	clone := c.session
	if c.session.Question != nil {
		question := *c.session.Question
		clone.Question = &question
	}
	clone.Controls = append([]Control{}, c.session.Controls...)
	clone.PendingTurns = c.pendingTurns
	clone.AssistantTurns = c.zeroTurns.turns()
	if c.session.Stall != nil {
		stall := *c.session.Stall
		stall.PendingHooks = append([]string{}, c.session.Stall.PendingHooks...)
		stall.Phase = stallPhase(&stall)
		clone.Stall = &stall
	}
	if !c.lastEventAt.IsZero() {
		age := int(c.now.Now().Time().Sub(c.lastEventAt).Seconds())
		clone.LastEventAgeSeconds = &age
	}
	return &clone
}

// stopWithSender stops the child and records the calling job's name, so the
// exit record can name the job that closed the session instead of reporting an
// anonymous kill.
func (c *child) stopWithSender(ctx context.Context, sender string) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.session.State == StateExited {
		return errors.Wrapf(ctx, ErrSessionExited, "session %q already exited", c.id)
	}
	// Signalled by pid rather than through *exec.Cmd: an adopted child was started
	// by a daemon that no longer exists, so this process holds no Cmd for it and
	// Process would be nil.
	if err := c.killLocked(sender); err != nil {
		return errors.Wrapf(ctx, err, "kill session %q failed", c.id)
	}
	return nil
}

// killLocked signals the child with SIGKILL and records who sent it, so reap
// can attribute the exit. The caller must hold c.mutex: the sender and the
// signal must be set in the same critical section that delivers the signal, or
// a concurrent reap reads a stale name.
func (c *child) killLocked(sender string) error {
	c.lastKillSender = sender
	c.lastKillSignal = syscall.SIGKILL
	if err := syscall.Kill(c.pid, syscall.SIGKILL); err != nil {
		// ⚠️ The signal was never delivered, so a later natural exit must not be
		// attributed to this sender — the stale name would outlive the failed kill.
		c.lastKillSender = ""
		c.lastKillSignal = 0
		return err
	}
	return nil
}

// signalFromExitErr recovers the signal that killed a child from the reaped
// process state. It returns 0 when the child exited on its own, and for an
// error that is not an *exec.ExitError.
func signalFromExitErr(err error) syscall.Signal {
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		return 0
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		return 0
	}
	return ws.Signal()
}

// stopIfStillStarting kills the child only if, at the instant the signal is
// issued under the same lock apply() holds while it calls applyInit, the child
// is still a starting session past the bound with no model.
//
// The caller reaches this after taking its own snapshot, and a snapshot plus a
// later kill is two separate lock acquisitions: a child that emits init in
// between would be killed with a populated model, which is exactly the case the
// model guard exists to prevent. Deciding inside this critical section closes
// that window. It reports whether the child was killed.
func (c *child) stopIfStillStarting(
	ctx context.Context,
	now time.Time,
	bound time.Duration,
) (bool, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if !shouldTerminateStarting(c.session, now, bound) {
		return false, nil
	}
	// Signalled by pid rather than through *exec.Cmd: an adopted child was started
	// by a daemon that no longer exists, so this process holds no Cmd for it and
	// Process would be nil.
	if err := c.killLocked("startup-deadline"); err != nil {
		return false, errors.Wrapf(ctx, err, "kill session %q failed", c.id)
	}
	return true, nil
}

// send writes one user turn to the child's stdin as JSONL.
func (c *child) send(ctx context.Context, text string) error {
	c.mutex.RLock()
	state := c.session.State
	c.mutex.RUnlock()
	if state == StateExited {
		return errors.Wrapf(ctx, ErrSessionExited, "session %q exited", c.id)
	}
	payload := map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": []any{map[string]any{"type": "text", "text": text}},
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return errors.Wrapf(ctx, err, "marshal message failed")
	}
	// Count the turn BEFORE the write, not after it.
	//
	// apply() takes only c.mutex, so a result applied between the write
	// returning and a later increment would find the counter at zero, skip its
	// decrement, and leave the count stuck at one for the child's lifetime —
	// refusing every subsequent run on a child that is actually idle. Counting
	// first makes the window impossible; a failed write rolls it back.
	c.mutex.Lock()
	// ⚠️ The `ending` check is INSIDE this lock, not beside the state read above.
	// `ending` is set under the same mutex by the headless stop path, so this
	// either increments first (the stop then sees a pending turn and keeps the
	// child) or is refused — there is no window where a turn is counted and then
	// killed. A refused send is an error the caller can retry against a new
	// session; an accepted-then-lost turn is invisible.
	if c.ending {
		c.mutex.Unlock()
		return errors.Wrapf(ctx, ErrSessionExited, "session %q is ending", c.id)
	}
	c.pendingTurns++
	c.zeroTurns.begin(text)
	// The turn's own sequence, taken here so it precedes any result that can close
	// it: the row's writes are ordered by this number, and a turn that has not been
	// numbered yet cannot be superseded.
	c.turnSeq++
	turn := c.turnSeq
	c.mutex.Unlock()

	// Re-open the ledger row BEFORE the turn is written, and synchronously.
	//
	// ⚠️ **The order is load-bearing, not tidy.** A child can answer within
	// milliseconds, and its `result` closes the turn with a terminal patch. If the
	// re-open were fired off in the background it could land AFTER that verdict and
	// leave a finished turn reading `running` — the exact inversion this change
	// exists to remove. Writing it first makes the result's verdict the later
	// write by construction, whatever the store's latency.
	//
	// A row that does not exist yet is normal on a spawn's opening turn: the spawn
	// row is POSTed after this call returns, and it is non-terminal, so nothing is
	// lost. That case is logged without a WARNING by patchVerdict.
	//
	// ⚠️ **Bounded, and never queued behind a verdict.** This is the one ledger write
	// on a caller's critical path — the turn cannot be written until it returns —
	// so a store slowdown must not become a fleet-wide stall. It therefore takes a
	// short deadline AND refuses to wait for ledgerMu: a write already in flight
	// means the row is about to be re-opened by nobody, and the turn's own result
	// will set it a moment later. The caller's ctx is used so a cancelled request
	// leaves no write behind it.
	if c.ledger != nil {
		c.tryPatchVerdict(turn, false, ctx, NewTurnStartedLedgerPatch())
	}

	writeErr := c.writeLine(ctx, encoded)
	if writeErr != nil {
		c.mutex.Lock()
		c.pendingTurns--
		// The queue must stay in step with pendingTurns, or the turn this failed
		// write never delivered would be the one a later close is judged against.
		c.zeroTurns.dropLast()
		c.mutex.Unlock()
		// The row was re-opened to `running` a moment ago, and rolling the counter
		// back is not enough: `reap` only writes an abandoned verdict for an open
		// turn, so a child that dies on this failed write would leave the row
		// asserting a turn that was never delivered — a dead worker reading live.
		c.recordFailedTurn(turn, writeErr)
		return errors.Wrapf(ctx, writeErr, "write message to session %q failed", c.id)
	}
	return nil
}

// defaultChildWriteTimeout bounds one write to a child's stdin.
//
// A healthy child drains its stdin continuously, so a line lands in the FIFO
// buffer at once and the bound is never approached. It exists for the child that
// has stopped reading: without it the write waits forever, and the flagged tick,
// which reaches it synchronously, stops with it.
const defaultChildWriteTimeout = 30 * time.Second

// deadlineWriter is the part of *os.File a bounded write needs.
type deadlineWriter interface {
	SetWriteDeadline(t time.Time) error
}

// writeLine writes one JSONL line to the child's stdin, bounded by the write
// deadline.
//
// A write that misses the deadline returns ErrSendTimeout and marks the child's
// stdin broken: a partial line may already sit in the FIFO, so a later line
// would be spliced onto it and the child would read neither.
//
// A stdin that cannot take a deadline is refused, never written unbounded: an
// unbounded write is exactly the stall this exists to prevent, and a silent
// fallback to it would hide the regression rather than report it.
func (c *child) writeLine(ctx context.Context, line []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.writeBroken {
		return errors.Wrapf(ctx, ErrSendTimeout, "session %q stdin is broken by an earlier timed-out write", c.id)
	}
	timeout := c.writeTimeout
	if timeout <= 0 {
		timeout = defaultChildWriteTimeout
	}
	writer, ok := c.stdin.(deadlineWriter)
	if !ok {
		return errors.Errorf(ctx, "session %q stdin cannot take a write deadline", c.id)
	}
	// Wall clock on purpose, not c.now: a write deadline is a real-time bound that
	// fifoWriter checks against the real clock, exactly as os.File does. A deadline
	// taken from an injected (possibly fake) clock would disagree with that check —
	// a fake clock in the past would time every write out at once.
	deadline := time.Now().Add(timeout)
	// A caller with an earlier deadline of its own is not kept waiting past it.
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := writer.SetWriteDeadline(deadline); err != nil {
		return errors.Wrapf(ctx, err, "set write deadline on session %q stdin failed", c.id)
	}
	defer func() { _ = writer.SetWriteDeadline(time.Time{}) }()
	_, err := c.stdin.Write(append(line, '\n'))
	if err == nil {
		return nil
	}
	if stderrors.Is(err, os.ErrDeadlineExceeded) {
		c.writeBroken = true
		return errors.Wrapf(ctx, ErrSendTimeout, "session %q did not read its stdin before %s", c.id, deadline.Format(time.RFC3339))
	}
	return errors.Wrapf(ctx, err, "write session %q stdin failed", c.id)
}

// setPermissionMode writes the SDK's own control request and waits for the
// child's answer.
//
// A permission mode is not reachable as a user turn: measured 2026-10-29, none
// of the child's 219 slash commands changes it, and send wraps text into a user
// message. The control channel is the only path, and the child answers it with
// the mode it now holds — which is the read-back, since this process stores no
// mode of its own.
func (c *child) setPermissionMode(ctx context.Context, mode string) (string, error) {
	if c.isExited() {
		return "", errors.Wrapf(ctx, ErrSessionExited, "session %q exited", c.id)
	}
	_, live, cancel := c.subscribe()
	defer cancel()

	requestID := "perm-mode-" + newID()
	if err := c.writeControl(ctx, requestID, map[string]any{
		"subtype": "set_permission_mode",
		"mode":    mode,
	}); err != nil {
		return "", err
	}

	waitCtx, cancelWait := context.WithTimeout(ctx, controlRequestTimeout)
	defer cancelWait()
	for {
		select {
		case <-waitCtx.Done():
			return "", errors.Wrapf(ctx, waitCtx.Err(),
				"waiting for the child to answer permission mode %q", mode)
		case event, open := <-live:
			if !open {
				return "", errors.Wrapf(ctx, ErrSessionExited,
					"stream closed before the child answered permission mode %q", mode)
			}
			reported, done, err := permissionModeAnswer(ctx, event, requestID, mode)
			if err != nil {
				return "", err
			}
			if done {
				return reported, nil
			}
		}
	}
}

// permissionModeAnswer reports whether one event answers the given request, and
// with which mode.
//
// It is a function rather than an inline block so the response shape is testable
// without a live child: the envelope is the SDK's, not this repo's, and a silent
// shape change must fail a test rather than read as a timeout.
func permissionModeAnswer(
	ctx context.Context,
	event Event,
	requestID string,
	mode string,
) (string, bool, error) {
	if event["type"] != "control_response" {
		return "", false, nil
	}
	response, ok := event["response"].(map[string]any)
	if !ok || response["request_id"] != requestID {
		return "", false, nil
	}
	if subtype, _ := response["subtype"].(string); subtype != "success" {
		return "", false, errors.Errorf(ctx, "child refused permission mode %q: %v", mode, response)
	}
	inner, _ := response["response"].(map[string]any)
	reported, _ := inner["mode"].(string)
	if reported == "" {
		return "", false, errors.Errorf(ctx, "child answered %q without reporting a mode", requestID)
	}
	return reported, true, nil
}

// writeControl writes one SDK control request as JSONL.
//
// Unlike send it does not touch pendingTurns: a control request is not a turn
// and the child never answers it with a result event, so counting it would leave
// the counter one too high for the child's lifetime and refuse every later run.
func (c *child) writeControl(ctx context.Context, requestID string, request map[string]any) error {
	encoded, err := json.Marshal(map[string]any{
		"type":       "control_request",
		"request_id": requestID,
		"request":    request,
	})
	if err != nil {
		return errors.Wrapf(ctx, err, "marshal control request failed")
	}
	if writeErr := c.writeLine(ctx, encoded); writeErr != nil {
		return errors.Wrapf(ctx, writeErr, "write control request to session %q failed", c.id)
	}
	return nil
}

func (c *child) isExited() bool {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return c.session.State == StateExited
}

func (c *child) setQuestion(question Question) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	clone := question
	c.session.Question = &clone
	c.session.Controls = []Control{ControlAnswer, ControlMessage}
}

func (c *child) clearQuestion(requestID string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.session.Question != nil && c.session.Question.RequestID == requestID {
		c.session.Question = nil
	}
}

// tail reads the child's event file as it grows and folds each line into state.
func (c *child) tail() {
	defer close(c.tailDone)
	tailFile(context.Background(), c.eventsPath, func(seq int, line []byte, replayed bool) {
		if len(line) == 0 {
			return
		}
		var event map[string]any
		if err := json.Unmarshal(line, &event); err != nil {
			return
		}
		c.apply(seq, event, replayed)
	}, func() bool { return c.procGone.Load() })
}

// watch waits for the child's process to leave and then settles the session.
//
// It waits for the tailer first: the process can exit while its last events are
// still unread, and settling before they are applied would report a session as
// exited without the result event that closed its turn.
func (c *child) watch() {
	var exitCode *int
	if c.cmd != nil {
		err := c.cmd.Wait()
		code := 0
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		}
		exitCode = &code
		// ⚠️ ExitCode() collapses a signal kill to -1. The signal itself lives only
		// in the WaitStatus, and this is the only place that holds it.
		if sig := signalFromExitErr(err); sig != 0 {
			c.mutex.Lock()
			c.exitSignal = sig
			c.mutex.Unlock()
		}
	} else {
		// An adopted child is not this process's child, so there is no exit status
		// to collect — only a pid that stops existing. Reporting a code here would
		// invent one. On darwin this is a kqueue NOTE_EXIT wait rather than a poll,
		// so an idle adopted session costs no wakeups.
		waitForProcessExit(c.pid)
	}
	c.procGone.Store(true)
	<-c.tailDone
	c.reap(exitCode)
}

// reap settles an exited child: state, counters, subscribers, and the replay buffer.
//
// ⚠️ Split out of `watch` so the exit path has ONE home. `watch` reaches it after the
// tailer has drained (the process can exit while its last events are still unread, and
// settling before they are applied would report a session as exited without the `result`
// that closed its turn); a test reaches it directly to pin what settling does to the
// retained events. `exitCode` is nil for an adopted child, which has no `Wait` to collect.
func (c *child) reap(exitCode *int) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.session.State == StateExited {
		// Already settled. The reserve-time release may have reaped a provably
		// stale holder, and the watch goroutine still blocked on the reused pid
		// reaches here when that unrelated process finally exits — settling twice
		// would double-record the exit and re-close subscribers.
		return
	}
	// Cancel any armed attention-store re-check: the child is gone, and the
	// retry's kill would land on a pid that may already be reused.
	c.stopCardRetryLocked()
	// A child that leaves mid-turn closes nothing, so its turn's verdict has to be
	// written here or it is never written at all. Read BEFORE the counter is
	// cleared, and only for a turn that was actually open: a worker that finished
	// its turn and then exited already has its `done` row, and writing `error` over
	// it would turn every clean shutdown into a failure.
	//
	// ⚠️ **`StateGenerating` is the second half, and it is the adopted child's
	// only signal.** An adopted child was handed no turn by THIS process, so its
	// counter is zero even when the replayed stream shows a turn still open — the
	// state is what the events say, and a stream whose last word was a
	// `message_start` is a turn nobody closed.
	if c.pendingTurns > 0 || c.session.State == StateGenerating {
		c.recordAbandonedTurn(exitCode)
	}
	c.session.State = StateExited
	// Recorded here rather than from a poller: this is the only place that holds
	// both the settled session and the wait status, and a poller would have to
	// reconstruct the second from the first.
	c.recordExitLocked(exitCode)
	// A child killed mid-turn closes nothing, so the counter would otherwise
	// stay positive for the life of the process and misreport the field.
	c.pendingTurns = 0
	c.session.Question = nil
	c.session.Controls = []Control{}
	c.session.ExitCode = exitCode
	c.closeSubscribers()
	// Release the replay buffer. A dead child can emit no further events, and this
	// slice holds up to maxRetainedEvents decoded maps (`Event` is map[string]any)
	// for the rest of the process lifetime, because exited records are never
	// removed from s.sessions. Measured at 51.15 % of the live heap across 45
	// records on a 1.2 GB footprint (2026-11-08). The Session record and its
	// metadata stay for listing; only the event history goes.
	//
	// ⚠️ Master's `consume` (a stdout scanner) is deliberately NOT taken: this
	// branch reads the child's output through `tailFile` over `events.jsonl`, so a
	// scanner-based reader would be a second, dead path with the pre-`seq` apply
	// signature. Only the buffer release is kept.
	c.events = nil
}

// apply is the single place an event becomes state. Every branch is derived
// from the event itself; none reads a clock.
//
// `replayed` marks a line that was already in the event file when this process
// opened it — the history an adopted child re-reads, never a turn that just
// closed here. It changes exactly one thing: a replayed result files NO ledger
// verdict, because the row already carries whatever that turn settled and
// re-writing it would stamp a fresh `ended_at` on an old turn (and, worse, flip a
// live mid-turn `running` row to `done` on every restart).
func (c *child) apply(seq int, event map[string]any, replayed bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.session.State == StateExited {
		// A child settled as provably stale must not be resurrected by a late
		// replay line; otherwise the holder reserve just released reads live again
		// and the deadlock returns.
		return
	}
	c.lastEventAt = c.now.Now().Time()
	if !replayed && c.session.State == StateStarting {
		c.recordStallLocked(event)
	}
	switch event["type"] {
	case "system":
		if event["subtype"] == "init" {
			c.applyInit(event)
		}
	case "assistant":
		c.applyAssistant(event)
	case "stream_event":
		c.applyStreamEvent(event)
	case "control_response":
		c.applyControlResponse(event)
	case "result":
		c.session.State = StateIdle
		if c.pendingTurns > 0 {
			c.pendingTurns--
		}
		// Pop the turn this result closes, so the retry decision below and the exit
		// record are both about THAT turn rather than the newest one written.
		c.zeroTurns.close()
		if !replayed {
			c.recordTurnVerdict(event, c.closedTurnLocked())
			c.checkTerminalTask()
		}
	}
	// The stall point describes a child that is still starting. Any event that
	// moves the state on — init, an assistant message, a result — is proof the
	// child got somewhere, so the point is dropped here rather than only in
	// applyInit: a session that leaves StateStarting by any other route must not
	// carry "awaiting-init" into its exit record.
	if c.session.State != StateStarting {
		c.session.Stall = nil
	}
	c.publish(seq, Event(event))
}

// publish retains one event for replay and hands it to every live subscriber.
//
// The caller must hold c.mutex — apply is the only caller, and it already does.
// Taking the lock here instead would deadlock, so the precondition is stated
// rather than enforced: a second caller that forgets it races the reader
// goroutine on c.events and c.subscribers.
//
// A subscriber that has fallen subscriberBuffer events behind is closed rather
// than skipped: a supervision stream with an invisible hole in it is worse than
// one that ends and says so.
func (c *child) publish(seq int, event Event) {
	// reap released the buffer when this child exited; a late event from the
	// reader goroutine must not re-retain it. reap sets State under the same lock
	// and closes every subscriber first, so nothing is delivered by returning here.
	if c.session.State == StateExited {
		return
	}
	if len(c.events) == 0 {
		c.firstSeq = seq
	}
	c.events = append(c.events, event)
	if len(c.events) > maxRetainedEvents {
		drop := len(c.events) - maxRetainedEvents
		// Compact in place. This previously read
		//   c.events = append([]Event{}, c.events[len(c.events)-maxRetainedEvents:]...)
		// which allocated a fresh maxRetainedEvents slice on EVERY event once the
		// buffer was full. Benchmarked at capacity (BenchmarkPublishAtCapacity):
		// 81 921 B/op and 2 allocs/op before, 0 B/op and 0 allocs/op after. On a live
		// wrapper it measured 76-80 % of cumulative allocation and ~129 MB/min
		// (2026-11-07, pprof alloc_space on a 1.2 GB footprint). copy has memmove
		// semantics, so the retained tail is shifted to the front correctly despite
		// the overlap, and the append above then reuses the existing capacity.
		//
		// ⚠️ `firstSeq` must advance by the same count. It is the absolute sequence
		// of events[0], and a resume point is checked against it — leaving it behind
		// after a trim would make a client asking for an event that IS still retained
		// look like a gap, and one asking for a dropped event look valid.
		c.events = c.events[:copy(c.events, c.events[drop:])]
		c.firstSeq += drop
	}
	for id, ch := range c.subscribers {
		select {
		case ch <- event:
		default:
			close(ch)
			delete(c.subscribers, id)
		}
	}
}

// subscribe returns everything the child has emitted so far plus a channel
// carrying what follows. The replay is copied under the lock, so a caller never
// races the reader goroutine.
func (c *child) subscribe() ([]Event, <-chan Event, func()) {
	replay, _, live, cancel, _ := c.subscribeFrom(-1)
	return replay, live, cancel
}

// subscribeFrom returns the events from a resume point onwards.
//
// from is a sequence number this child handed out before; a negative value asks
// for everything retained. firstSeq is the sequence number of replay[0], so a
// caller can label each replayed event without the child having to carry a
// number on every event.
func (c *child) subscribeFrom(from int) ([]Event, int, <-chan Event, func(), error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if from >= 0 && from < c.firstSeq {
		return nil, 0, nil, nil, errors.Wrapf(context.Background(), ErrStreamGap,
			"session %q no longer retains events before %d", c.id, c.firstSeq)
	}
	start := 0
	if from > c.firstSeq {
		start = from - c.firstSeq
	}
	if start > len(c.events) {
		start = len(c.events)
	}
	replay := append([]Event{}, c.events[start:]...)
	firstSeq := c.firstSeq + start
	live := make(chan Event, subscriberBuffer)
	if c.session.State == StateExited {
		close(live)
		return replay, firstSeq, live, func() {}, nil
	}
	id := c.nextSubID
	c.nextSubID++
	c.subscribers[id] = live
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			c.mutex.Lock()
			defer c.mutex.Unlock()
			if existing, ok := c.subscribers[id]; ok {
				close(existing)
				delete(c.subscribers, id)
			}
		})
	}
	return replay, firstSeq, live, cancel, nil
}

// closeSubscribers ends every live stream. Called once the child is gone, so a
// consumer stops waiting on events that can no longer arrive.
func (c *child) closeSubscribers() {
	for id, ch := range c.subscribers {
		close(ch)
		delete(c.subscribers, id)
	}
}

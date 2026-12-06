// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// durableSuite exercises the half of the design that makes a restart survivable:
// named endpoints the child holds its own end of, a record a successor can read,
// re-adoption, and a drain that waits for a turn boundary instead of severing one.
//
// The child here is a REAL process — a shell script speaking the same JSONL
// protocol on its stdin and stdout — because the claim under test is about file
// descriptors and process lifetime, and neither is observable through a mock.
var _ = ginkgo.Describe("durable session endpoints", func() {
	var (
		ctx   context.Context
		dir   string
		store SessionStore
	)

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
		dir = ginkgo.GinkgoT().TempDir()
		store = NewSessionStore(filepath.Join(dir, "sessions"))
	})

	// echoChild writes a script that announces itself, then answers every line it
	// reads on stdin with a result event. The wrapper never parses a prompt, so an
	// echo is enough to drive state: init makes the session idle, a result closes
	// whatever turn was open.
	echoChild := func() string {
		path := filepath.Join(dir, "echo-child.sh")
		script := "#!/bin/sh\n" +
			"printf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\",\"model\":\"m\",\"permissionMode\":\"auto\"}'\n" +
			"while IFS= read -r line; do\n" +
			"  printf '%s\\n' '{\"type\":\"result\",\"subtype\":\"success\"}'\n" +
			"done\n"
		gomega.Expect(os.WriteFile(path, []byte(script), 0o700)).To(gomega.Succeed())
		return path
	}

	newSupervisor := func(bin string) *supervisor {
		return &supervisor{
			ctx:       ctx,
			claudeBin: bin,
			now:       libtime.NewCurrentDateTime(),
			selfURL:   "http://localhost:0",
			store:     store,
			sessions:  map[string]*child{},
			pending:   NewPending(),
		}
	}

	childFor := func(s *supervisor, id string) *child {
		s.mutex.RLock()
		defer s.mutex.RUnlock()
		return s.sessions[id]
	}

	// spawn starts a child and registers a cleanup that kills it.
	//
	// The child is a REAL process started with Setsid (see supervisor.go), so it
	// outlives this test binary unless something kills it — and nothing does:
	// Drain deliberately leaves a live child alone (that is the "never severed"
	// property these specs assert), and no spec calls Stop. Left alone, every run
	// of this suite reparents its children to launchd, where they sleep in a
	// deleted ginkgo temp dir for the lifetime of the machine.
	//
	// DeferCleanup rather than AfterEach so the kill sits next to the Spawn it
	// belongs to, and runs LIFO after the spec body — the processAlive assertions
	// inside the body still see a live child.
	spawn := func(s *supervisor, options SpawnOptions) *Session {
		session, err := s.Spawn(ctx, options)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		ginkgo.DeferCleanup(func() {
			c := childFor(s, session.ID)
			if c == nil || c.pid <= 0 {
				// No recorded pid means there is no group to signal. Guarding it
				// matters: kill(0, …) would target THIS process's group, taking
				// the test binary and every sibling spec down with it.
				return
			}
			// -pid is the child's process group. Setsid makes the child a session
			// and group leader, so its group id equals its pid and anything it
			// started dies with it. ESRCH means it already exited on its own.
			if killErr := syscall.Kill(-c.pid, syscall.SIGKILL); killErr != nil &&
				!stderrors.Is(killErr, syscall.ESRCH) {
				gomega.Expect(killErr).NotTo(gomega.HaveOccurred())
			}
		})
		return session
	}

	ginkgo.It("keeps the child running and reachable after the spawning side drops its handles", func() {
		sup := newSupervisor(echoChild())
		session := spawn(sup, SpawnOptions{Cwd: dir})
		gomega.Eventually(func() State {
			return childFor(sup, session.ID).snapshot().State
		}, "5s").Should(gomega.Equal(StateIdle))

		// The spawning daemon's handles are dropped — which is what dying means for
		// a process holding a FIFO and a file. The child must not see an EOF: it
		// holds its own write end, and that is the whole reason the endpoints are
		// named rather than anonymous pipes.
		c := childFor(sup, session.ID)
		gomega.Expect(c.stdin.Close()).To(gomega.Succeed())

		gomega.Consistently(func() bool {
			return processAlive(c.pid)
		}, "1s").Should(gomega.BeTrue())

		// A successor opens the same endpoints and writes a turn. It lands, which
		// proves both that the child is still reading its stdin and that the path is
		// reachable by a process that did not start it.
		files, err := store.Open(ctx, session.ID)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		defer func() { _ = files.Stdin.Close() }()
		_, err = files.Stdin.Write([]byte("{\"type\":\"user\"}\n"))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		gomega.Eventually(func() int {
			return len(childFor(sup, session.ID).snapshot().Controls)
		}, "5s").Should(gomega.BeNumerically(">", 0))
		gomega.Expect(processAlive(c.pid)).To(gomega.BeTrue())
	})

	ginkgo.It("re-adopts a surviving child from its record and rebuilds its state", func() {
		sup := newSupervisor(echoChild())
		session := spawn(sup, SpawnOptions{Cwd: dir})
		gomega.Eventually(func() State {
			return childFor(sup, session.ID).snapshot().State
		}, "5s").Should(gomega.Equal(StateIdle))

		// A second supervisor over the same store stands in for the daemon that
		// starts after a restart: a fresh, empty in-memory map and nothing but the
		// record and the event file to go on.
		successor := newSupervisor(echoChild())
		report, err := successor.Adopt(ctx)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(report.Adopted).To(gomega.ConsistOf(session.ID))

		recovered, err := successor.Get(ctx, session.ID)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(recovered.ID).To(gomega.Equal(session.ID))
		gomega.Expect(recovered.Cwd).To(gomega.Equal(dir))
		// The state is rebuilt by replaying the event file, not carried over from
		// memory — so a replay that dropped the init event would leave this starting.
		gomega.Eventually(func() State {
			return childFor(successor, session.ID).snapshot().State
		}, "5s").Should(gomega.Equal(StateIdle))
	})

	ginkgo.It("restores the mode and policy an adopted child was spawned under", func() {
		sup := newSupervisor(echoChild())
		session := spawn(sup, SpawnOptions{Cwd: dir, Mode: "headless"})
		gomega.Eventually(func() State {
			return childFor(sup, session.ID).snapshot().State
		}, "5s").Should(gomega.Equal(StateIdle))

		spawned := childFor(sup, session.ID)

		successor := newSupervisor(echoChild())
		report, err := successor.Adopt(ctx)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(report.Adopted).To(gomega.ConsistOf(session.ID))

		recovered := childFor(successor, session.ID)

		// Mode is what a board answer is checked against: a permission gate releases
		// only for a headless producer. Left empty, an adopted headless worker looks
		// like a tab worker and the answer that arrived during the restart gap is
		// refused — the case adoption exists to serve.
		gomega.Expect(recovered.snapshot().Mode).To(gomega.Equal("headless"))

		// The policy is the rule set the child was SPAWNED under. An adopted child
		// with no rules escalates every park and then has it denied by the timeout,
		// which is the opposite of the in-process behaviour it was spawned with.
		gomega.Expect(recovered.policy).To(gomega.Equal(spawned.policy))
		gomega.Expect(recovered.policy.Rules).NotTo(gomega.BeEmpty())
	})

	// adoptPark spawns a live child and writes a permission park into its record,
	// so a successor has something to adopt. The age is measured from AFTER the
	// child is idle: computing it before the spawn would let setup time eat the
	// window and silently turn the spec into the overdue case. It returns the
	// session id and the request id the deny timer must resolve.
	adoptParkAs := func(sup *supervisor, parkAge time.Duration, requestID string) (string, string) {
		session := spawn(sup, SpawnOptions{Cwd: dir})
		gomega.Eventually(func() State {
			return childFor(sup, session.ID).snapshot().State
		}, "5s").Should(gomega.Equal(StateIdle))
		question := Question{
			RequestID:   requestID,
			Kind:        AnswerKindPermission,
			ToolName:    "Write",
			RequestedAt: sup.now.Now().Time().Add(-parkAge),
		}
		gomega.Expect(store.Update(ctx, session.ID, func(record *SessionRecord) {
			record.Question = &question
		})).To(gomega.Succeed())
		return session.ID, requestID
	}

	adoptPark := func(sup *supervisor, parkAge time.Duration) (string, string) {
		return adoptParkAs(sup, parkAge, "req-adopted-1")
	}

	pendingAnswer := func(sup *supervisor, requestID string) PendingAnswer {
		answer, err := sup.pending.Peek(requestID)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		return answer
	}

	// settled reports whether the park has been cleared on disk. A spec must wait
	// for this before returning: the timer goroutine persists the cleared
	// question, and the temp-dir cleanup must not race that write.
	settled := func(id string) bool {
		record, err := store.Load(ctx, id)
		if err != nil {
			return false
		}
		return record.Question == nil
	}

	ginkgo.It("denies an adopted park at its original deadline, not a full timeout after adoption", func() {
		// A fixed clock plus an injected timer makes the deadline arithmetic
		// observable: the spec asserts the duration the timer is ARMED with, not
		// merely that some deny eventually arrives.
		base := time.Now()
		sup := newSupervisor(echoChild())
		sup.now = fixedNow(base)
		sup.policy.PermissionTimeout = 10 * time.Minute
		id, requestID := adoptPark(sup, 9*time.Minute)

		armed := make(chan time.Duration, 1)
		fired := make(chan time.Time, 1)
		successor := newSupervisor(echoChild())
		successor.now = fixedNow(base)
		successor.policy.PermissionTimeout = 10 * time.Minute
		successor.afterFunc = func(wait time.Duration) <-chan time.Time {
			armed <- wait
			return fired
		}
		_, err := successor.Adopt(ctx)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		// The remainder, not a fresh window: 10m timeout, park 9m old.
		var waited time.Duration
		gomega.Eventually(armed, "1s").Should(gomega.Receive(&waited))
		gomega.Expect(waited).To(gomega.Equal(time.Minute))
		gomega.Expect(pendingAnswer(successor, requestID).Answered).To(gomega.BeFalse())

		fired <- base
		gomega.Eventually(func() bool {
			return pendingAnswer(successor, requestID).Answered
		}, "1s").Should(gomega.BeTrue())
		gomega.Expect(pendingAnswer(successor, requestID).Answer.Behavior).To(gomega.Equal("deny"))
		// The adopted deny carries the same text an un-restarted park's timeout
		// writes, so the child cannot tell the two paths apart.
		gomega.Expect(pendingAnswer(successor, requestID).Answer.Message).
			To(gomega.Equal(timeoutDenialMessage("Write", 10*time.Minute, ParkCause{})))
		gomega.Eventually(func() bool { return settled(id) }, "1s").Should(gomega.BeTrue())
	})

	ginkgo.It("denies an adopted park whose deadline already passed, without waiting", func() {
		base := time.Now()
		sup := newSupervisor(echoChild())
		sup.now = fixedNow(base)
		sup.policy.PermissionTimeout = 10 * time.Minute
		id, requestID := adoptPark(sup, 15*time.Minute)

		armed := make(chan time.Duration, 1)
		successor := newSupervisor(echoChild())
		successor.now = fixedNow(base)
		successor.policy.PermissionTimeout = 10 * time.Minute
		successor.afterFunc = func(wait time.Duration) <-chan time.Time {
			armed <- wait
			return make(chan time.Time)
		}
		_, err := successor.Adopt(ctx)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		// Overdue by 5m: the deny must land without a timer being armed at all.
		gomega.Eventually(func() bool {
			return pendingAnswer(successor, requestID).Answered
		}, "1s").Should(gomega.BeTrue())
		gomega.Expect(pendingAnswer(successor, requestID).Answer.Behavior).To(gomega.Equal("deny"))
		gomega.Consistently(armed, "200ms").ShouldNot(gomega.Receive())
		gomega.Eventually(func() bool { return settled(id) }, "1s").Should(gomega.BeTrue())
	})

	ginkgo.It("leaves an answer that wins the race with the timer standing", func() {
		base := time.Now()
		sup := newSupervisor(echoChild())
		sup.now = fixedNow(base)
		sup.policy.PermissionTimeout = 10 * time.Minute
		id, requestID := adoptPark(sup, 9*time.Minute)

		fired := make(chan time.Time, 1)
		successor := newSupervisor(echoChild())
		successor.now = fixedNow(base)
		successor.policy.PermissionTimeout = 10 * time.Minute
		successor.afterFunc = func(time.Duration) <-chan time.Time { return fired }
		_, err := successor.Adopt(ctx)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		gomega.Expect(successor.Answer(ctx, id, requestID, Answer{
			Kind:     AnswerKindPermission,
			Behavior: "allow",
		})).To(gomega.Succeed())

		// Fire the timer the deadline armed: it must find the park answered and
		// write nothing over it.
		fired <- base
		gomega.Consistently(func() string {
			return pendingAnswer(successor, requestID).Answer.Behavior
		}, "300ms").Should(gomega.Equal("allow"))
	})

	// A record written before Kind was persisted must still be denied: an empty
	// kind fails the registry's kind check, and the timer would then fire and
	// write nothing, handing the verdict back to the tool's default.
	ginkgo.It("denies an adopted park whose record carries no kind", func() {
		base := time.Now()
		sup := newSupervisor(echoChild())
		sup.now = fixedNow(base)
		sup.policy.PermissionTimeout = 10 * time.Minute
		id, requestID := adoptPark(sup, 15*time.Minute)
		gomega.Expect(store.Update(ctx, id, func(record *SessionRecord) {
			record.Question.Kind = ""
		})).To(gomega.Succeed())

		successor := newSupervisor(echoChild())
		successor.now = fixedNow(base)
		successor.policy.PermissionTimeout = 10 * time.Minute
		successor.afterFunc = func(time.Duration) <-chan time.Time { return make(chan time.Time) }
		_, err := successor.Adopt(ctx)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		gomega.Eventually(func() bool {
			return pendingAnswer(successor, requestID).Answered
		}, "1s").Should(gomega.BeTrue())
		gomega.Expect(pendingAnswer(successor, requestID).Answer.Behavior).To(gomega.Equal("deny"))
	})

	// Forget is keyed by request id alone; naming another session must not drop
	// this session's waiter, or its park loses the daemon-side timeout.
	ginkgo.It("refuses to forget a request that belongs to another session", func() {
		base := time.Now()
		sup := newSupervisor(echoChild())
		sup.now = fixedNow(base)
		sup.policy.PermissionTimeout = 10 * time.Minute
		_, requestID := adoptPark(sup, time.Minute)
		otherID, otherRequestID := adoptParkAs(sup, time.Minute, "req-other-2")

		successor := newSupervisor(echoChild())
		successor.now = fixedNow(base)
		successor.policy.PermissionTimeout = 10 * time.Minute
		successor.afterFunc = func(time.Duration) <-chan time.Time { return make(chan time.Time) }
		_, err := successor.Adopt(ctx)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		// Request ids are global in the registry, so an unchecked forget would
		// drop the owner's waiter and its timer.
		err = successor.ForgetQuestion(ctx, otherID, requestID)
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err).To(gomega.MatchError(ErrAnswerUnsupported))

		pending, peekErr := successor.pending.Peek(requestID)
		gomega.Expect(peekErr).NotTo(gomega.HaveOccurred())
		gomega.Expect(pending.Question.RequestID).To(gomega.Equal(requestID))
		pendingOther, peekErr := successor.pending.Peek(otherRequestID)
		gomega.Expect(peekErr).NotTo(gomega.HaveOccurred())
		gomega.Expect(pendingOther.Question.RequestID).To(gomega.Equal(otherRequestID))
	})

	ginkgo.It("prunes a record whose child is gone", func() {
		dead := SessionRecord{
			ID:        "11111111-2222-4333-8444-555555555555",
			ChildPID:  999999,
			Cwd:       dir,
			StartedAt: time.Now().UTC(),
		}
		files, err := store.Create(ctx, dead)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		_ = files.Stdin.Close()
		_ = files.EventsWriter.Close()

		sup := newSupervisor(echoChild())
		report, err := sup.Adopt(ctx)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(report.Adopted).To(gomega.BeEmpty())
		gomega.Expect(report.Skipped).To(gomega.ConsistOf(AdoptSkip{
			ID:     dead.ID,
			Dir:    dead.ID,
			Reason: "child pid is not alive",
		}))

		records, err := store.List(ctx)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(records).To(gomega.BeEmpty())
	})

	ginkgo.It("drains at a turn boundary without recording an interruption", func() {
		sup := newSupervisor(echoChild())
		session := spawn(sup, SpawnOptions{Cwd: dir})
		gomega.Eventually(func() State {
			return childFor(sup, session.ID).snapshot().State
		}, "5s").Should(gomega.Equal(StateIdle))

		report := sup.Drain(ctx, 5*time.Second)
		gomega.Expect(report.Sessions).To(gomega.HaveLen(1))
		gomega.Expect(report.Sessions[0].Interrupted).To(gomega.BeFalse())
		gomega.Expect(processAlive(childFor(sup, session.ID).pid)).To(gomega.BeTrue())
	})

	ginkgo.It("records an interruption when the bound expires mid-turn", func() {
		// This child announces a turn and never closes it, so the drain has to give
		// up on the bound — the case that must be recorded rather than silently
		// severed.
		path := filepath.Join(dir, "stuck-child.sh")
		script := "#!/bin/sh\n" +
			"printf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\",\"model\":\"m\"}'\n" +
			"printf '%s\\n' '{\"type\":\"stream_event\",\"event\":{\"type\":\"message_start\"}}'\n" +
			"while IFS= read -r line; do :; done\n"
		gomega.Expect(os.WriteFile(path, []byte(script), 0o700)).To(gomega.Succeed())

		sup := newSupervisor(path)
		session := spawn(sup, SpawnOptions{Cwd: dir})
		gomega.Eventually(func() State {
			return childFor(sup, session.ID).snapshot().State
		}, "5s").Should(gomega.Equal(StateGenerating))

		report := sup.Drain(ctx, 300*time.Millisecond)
		gomega.Expect(report.Sessions).To(gomega.HaveLen(1))
		gomega.Expect(report.Sessions[0].Interrupted).To(gomega.BeTrue())
		gomega.Expect(report.Sessions[0].Reason).To(gomega.ContainSubstring("drain bound"))

		// Recorded in the durable record, so it survives the daemon that observed it,
		// and exposed on the session, so a reader does not need the log.
		record, err := store.Load(ctx, session.ID)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(record.Interrupted).To(gomega.ContainSubstring("drain bound"))
		gomega.Expect(childFor(sup, session.ID).snapshot().Interrupted).
			To(gomega.ContainSubstring("drain bound"))

		// Never severed: the child is still running after the drain gave up.
		gomega.Expect(processAlive(childFor(sup, session.ID).pid)).To(gomega.BeTrue())
	})

	ginkgo.It("hands out sequence numbers a reconnect can resume from", func() {
		sup := newSupervisor(echoChild())
		session := spawn(sup, SpawnOptions{Cwd: dir})
		gomega.Eventually(func() State {
			return childFor(sup, session.ID).snapshot().State
		}, "5s").Should(gomega.Equal(StateIdle))

		replay, firstSeq, _, cancel, err := sup.SubscribeFrom(ctx, session.ID, -1)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		cancel()
		gomega.Expect(firstSeq).To(gomega.Equal(0))
		gomega.Expect(replay).NotTo(gomega.BeEmpty())
		emitted := len(replay)

		// Resuming at the end returns nothing yet, and says where the next event
		// will sit — which is what a client needs to keep numbering its own view.
		resumed, resumedSeq, _, cancelResumed, err := sup.SubscribeFrom(ctx, session.ID, emitted)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		cancelResumed()
		gomega.Expect(resumed).To(gomega.BeEmpty())
		gomega.Expect(resumedSeq).To(gomega.Equal(emitted))
	})

	ginkgo.It("refuses a resume point it no longer retains", func() {
		// A trimmed replay buffer is the case a client must not be handed silently:
		// the point it asks for is gone, and substituting the oldest retained event
		// would open an invisible hole in its stream.
		c := &child{
			id:          "c1",
			now:         libtime.NewCurrentDateTime(),
			session:     Session{State: StateIdle},
			subscribers: map[int]chan Event{},
			firstSeq:    10,
		}
		_, _, _, _, err := c.subscribeFrom(3)
		gomega.Expect(stderrors.Is(err, ErrStreamGap)).To(gomega.BeTrue())
	})
})

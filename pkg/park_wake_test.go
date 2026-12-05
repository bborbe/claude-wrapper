package pkg

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// recordingTurnSender records the turns a wake wrote. It is a real
// implementation of the seam the wake uses, not a mock of the supervisor.
type recordingTurnSender struct {
	mutex sync.Mutex
	sent  []string
}

func (s *recordingTurnSender) Send(_ context.Context, id string, _ string) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.sent = append(s.sent, id)
	return nil
}

func (s *recordingTurnSender) sentIDs() []string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return append([]string(nil), s.sent...)
}

type staticRoster struct {
	rows []AgentRow
	err  error
}

func (r *staticRoster) List(context.Context) ([]AgentRow, error) { return r.rows, r.err }

// stubAnswerTier is a fixed AnswerTierResolver: the wake reads Expected, Tier and
// the read-failure reason.
type stubAnswerTier struct {
	expected    string
	tier        string
	readFailure string
}

func (s stubAnswerTier) Resolve(context.Context, string, string) (AnswerTier, string) {
	return AnswerTier{Expected: s.expected, Tier: s.tier}, s.readFailure
}

func (r *staticRoster) Get(_ context.Context, agentID string) (*AgentRow, error) {
	for index := range r.rows {
		if r.rows[index].AgentID == agentID {
			return &r.rows[index], nil
		}
	}
	return nil, nil
}

type staticLiveness struct {
	live map[string]struct{}
}

func (l *staticLiveness) Live(context.Context) (map[string]struct{}, error) {
	return l.live, nil
}

type recordingWakeRecorder struct {
	mutex   sync.Mutex
	records []WakeRecord
}

func (r *recordingWakeRecorder) Record(_ context.Context, record WakeRecord) error {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.records = append(r.records, record)
	return nil
}

var _ = ginkgo.Describe("ParkWake", func() {
	var (
		ctx      context.Context
		sender   *recordingTurnSender
		recorder *recordingWakeRecorder
		clock    libtime.CurrentDateTime
		start    time.Time
	)

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
		sender = &recordingTurnSender{}
		recorder = &recordingWakeRecorder{}
		start = time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(libtime.DateTime(start))
	})

	newWake := func(rows []AgentRow, live map[string]struct{}) *ParkWake {
		return &ParkWake{
			Sender:   sender,
			Roster:   &staticRoster{rows: rows},
			Liveness: &staticLiveness{live: live},
			Clock:    clock,
			Recorder: recorder,
		}
	}

	parent := func() *string {
		id := "manager-1"
		return &id
	}

	ginkgo.It("wakes the expected tier instead of the spawner", func() {
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1", ParentSession: parent()}},
			map[string]struct{}{"manager-1": {}},
		)
		wake.ExpectedTier = stubAnswerTier{expected: "goal-mgr"}

		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-1")).To(gomega.Succeed())

		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].ManagerID).To(gomega.Equal("goal-mgr"))
		gomega.Expect(recorder.records[0].Result).To(gomega.Equal(ParkWakeDelivered))
	})

	ginkgo.It("falls back to the spawner when the tier cannot be resolved", func() {
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1", ParentSession: parent()}},
			map[string]struct{}{"manager-1": {}},
		)
		wake.ExpectedTier = stubAnswerTier{readFailure: "the registry could not be read"}

		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-1")).To(gomega.Succeed())

		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].ManagerID).To(gomega.Equal("manager-1"))
	})

	ginkgo.It("prefers a live parent over the resolver's fleet fallback", func() {
		// The measured shape (2026-12-04, worker `bd67ad5c`): its task row carried no
		// `claude_session_id` at spawn — the spawn named a vault and a label, never a task —
		// so the resolver answered `fleet`. The roster nevertheless records the goal manager
		// that spawned it. Returning the resolver's answer before consulting the roster sent
		// the park to the fleet tier, which is the defect this row exists to fix.
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1", ParentSession: parent()}},
			map[string]struct{}{"manager-1": {}},
		)
		wake.ExpectedTier = stubAnswerTier{expected: "fleet-mgr", tier: "fleet"}

		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-1")).To(gomega.Succeed())

		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].ManagerID).To(gomega.Equal("manager-1"))
	})

	ginkgo.It("keeps the fleet answer when the roster records no parent", func() {
		// The other half of the contract: a worker with genuinely no spawner recorded must
		// still reach the fleet tier. Without this, "always prefer the parent" would pass the
		// test above while breaking the correct fallback.
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1", ParentSession: nil}},
			map[string]struct{}{"manager-1": {}},
		)
		wake.ExpectedTier = stubAnswerTier{expected: "fleet-mgr", tier: "fleet"}

		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-1")).To(gomega.Succeed())

		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].ManagerID).To(gomega.Equal("fleet-mgr"))
	})

	ginkgo.It("wakes a live manager and records the delivery", func() {
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1", ParentSession: parent()}},
			map[string]struct{}{"manager-1": {}},
		)

		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-1")).To(gomega.Succeed())

		gomega.Expect(sender.sentIDs()).To(gomega.Equal([]string{"manager-1"}))
		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].Result).To(gomega.Equal(ParkWakeDelivered))
		gomega.Expect(recorder.records[0].GateID).To(gomega.Equal("gate-1"))
		gomega.Expect(recorder.records[0].ManagerID).To(gomega.Equal("manager-1"))
		gomega.Expect(recorder.records[0].Coalesced).To(gomega.Equal(0))
	})

	ginkgo.It("coalesces a second park inside the window and counts it", func() {
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1", ParentSession: parent()}},
			map[string]struct{}{"manager-1": {}},
		)
		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-1")).To(gomega.Succeed())
		clock.SetNow(libtime.DateTime(start.Add(10 * time.Second)))

		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-2")).To(gomega.Succeed())

		gomega.Expect(sender.sentIDs()).To(gomega.Equal([]string{"manager-1"}))
		gomega.Expect(recorder.records).To(gomega.HaveLen(2))
		gomega.Expect(recorder.records[1].Result).To(gomega.Equal(ParkWakeCoalesced))
		gomega.Expect(recorder.records[1].GateID).To(gomega.Equal("gate-2"))
		gomega.Expect(recorder.records[1].Coalesced).To(gomega.Equal(1))
	})

	ginkgo.It("wakes again once the window has passed", func() {
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1", ParentSession: parent()}},
			map[string]struct{}{"manager-1": {}},
		)
		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-1")).To(gomega.Succeed())
		clock.SetNow(libtime.DateTime(start.Add(ParkWakeWindow + time.Second)))

		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-2")).To(gomega.Succeed())

		gomega.Expect(sender.sentIDs()).To(gomega.Equal([]string{"manager-1", "manager-1"}))
		gomega.Expect(recorder.records).To(gomega.HaveLen(2))
		gomega.Expect(recorder.records[1].Result).To(gomega.Equal(ParkWakeDelivered))
	})

	ginkgo.It("records no-manager and writes nothing when the row names no spawner", func() {
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1"}},
			map[string]struct{}{},
		)

		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-1")).To(gomega.Succeed())

		gomega.Expect(sender.sentIDs()).To(gomega.BeEmpty())
		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].Result).To(gomega.Equal(ParkWakeNoManager))
	})

	// SC3's three-branch pin. The pre-fix resolver read `ParentSession == nil`
	// and nothing else, so the middle case reported no-manager and this table's
	// second row failed against it.
	ginkgo.It("wakes the recorded parent and records its session id", func() {
		manager := "manager-1"
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1", ParentSession: &manager}},
			map[string]struct{}{"manager-1": {}},
		)

		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-1")).To(gomega.Succeed())

		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].Result).To(gomega.Equal(ParkWakeDelivered))
		gomega.Expect(recorder.records[0].ManagerID).To(gomega.Equal("manager-1"))
		gomega.Expect(recorder.records[0].SessionID).To(gomega.Equal("worker-1"))
	})

	ginkgo.It("reports the unrecorded state, not no-manager, when the parent was never recorded", func() {
		unrecorded := ParentSessionUnrecorded
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1", ParentSession: &unrecorded}},
			map[string]struct{}{"manager-1": {}},
		)

		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-1")).To(gomega.Succeed())

		gomega.Expect(sender.sentIDs()).To(gomega.BeEmpty())
		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].Result).To(gomega.Equal(ParkWakeUnrecorded))
		gomega.Expect(recorder.records[0].Result).NotTo(gomega.Equal(ParkWakeNoManager))
		gomega.Expect(recorder.records[0].SessionID).To(gomega.Equal("worker-1"))
	})

	ginkgo.It("reports unrecorded, not no-manager, when the roster has no row for the session", func() {
		wake := newWake([]AgentRow{}, map[string]struct{}{})

		gomega.Expect(wake.Wake(ctx, "missing-worker", "gate-1")).To(gomega.Succeed())

		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].Result).To(gomega.Equal(ParkWakeUnrecorded))
	})

	ginkgo.It("keeps a genuinely parentless row at no-manager", func() {
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1", ParentSession: nil}},
			map[string]struct{}{},
		)

		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-1")).To(gomega.Succeed())

		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].Result).To(gomega.Equal(ParkWakeNoManager))
	})

	ginkgo.It("records dead-manager and writes nothing when the manager is not live", func() {
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1", ParentSession: parent()}},
			map[string]struct{}{},
		)

		gomega.Expect(wake.Wake(ctx, "worker-1", "gate-1")).To(gomega.Succeed())

		gomega.Expect(sender.sentIDs()).To(gomega.BeEmpty())
		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].Result).To(gomega.Equal(ParkWakeDeadManager))
	})

	ginkgo.It("does not wake a manager on its own park", func() {
		self := "manager-1"
		wake := newWake(
			[]AgentRow{{SessionID: "manager-1", ParentSession: &self}},
			map[string]struct{}{"manager-1": {}},
		)

		gomega.Expect(wake.Wake(ctx, "manager-1", "gate-1")).To(gomega.Succeed())

		gomega.Expect(sender.sentIDs()).To(gomega.BeEmpty())
		gomega.Expect(recorder.records).To(gomega.HaveLen(1))
		gomega.Expect(recorder.records[0].Result).To(gomega.Equal(ParkWakeSelfManager))
	})

	ginkgo.It("sends at most one wake when two parks arrive together", func() {
		wake := newWake(
			[]AgentRow{{SessionID: "worker-1", ParentSession: parent()}},
			map[string]struct{}{"manager-1": {}},
		)
		var group sync.WaitGroup
		for index := 0; index < 2; index++ {
			group.Add(1)
			go func() {
				defer ginkgo.GinkgoRecover()
				defer group.Done()
				gomega.Expect(wake.Wake(ctx, "worker-1", "gate")).To(gomega.Succeed())
			}()
		}
		group.Wait()

		gomega.Expect(sender.sentIDs()).To(gomega.HaveLen(1))
	})
})

var _ = ginkgo.Describe("ParkWakeRecordPath", func() {
	ginkgo.It("resolves an absolute path under the default state dir when stateDir is empty", func() {
		path := ParkWakeRecordPath("")

		gomega.Expect(filepath.IsAbs(path)).To(gomega.BeTrue())
		gomega.Expect(path).To(gomega.HaveSuffix(filepath.Join(".claude", "state", "claude-wrapper", "park-wake", "wakes.jsonl")))
	})

	ginkgo.It("uses the given state dir when it is set", func() {
		path := ParkWakeRecordPath("/var/tmp/cw-state")

		gomega.Expect(path).To(gomega.Equal(filepath.Join("/var/tmp/cw-state", "park-wake", "wakes.jsonl")))
	})

	ginkgo.It("refuses a relative record path instead of dropping the record", func() {
		recorder := &FileWakeRecorder{Path: "park-wake/wakes.jsonl"}

		err := recorder.Record(context.Background(), WakeRecord{Result: ParkWakeDelivered})

		gomega.Expect(err).To(gomega.HaveOccurred())
	})
})

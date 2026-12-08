// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package managerfleet_test

import (
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/claude-wrapper/pkg"
	"github.com/bborbe/claude-wrapper/pkg/managerfleet"
)

// registryWith writes ONE harness-registry entry into a fresh directory and
// returns a SessionRegistry over it. A live entry carries this test process's
// own pid; deadPID produces an entry the registry reads but does not count as
// live — the shape of a session that has genuinely ended.
func registryWith(sessionID string, pid int) pkg.SessionRegistry {
	dir := GinkgoT().TempDir()
	entry := fmt.Sprintf(`{"pid":%d,"sessionId":%q,"status":"idle"}`, pid, sessionID)
	Expect(os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.json", pid)), []byte(entry), 0o600)).
		To(Succeed())
	return pkg.NewSessionRegistry(dir)
}

// fakeChildren is the daemon's own child table: it holds the sessions it was
// given and records every Stop.
type fakeChildren struct {
	sessions map[string]*pkg.Session
	stopErr  error
	stopped  []string
}

func (c *fakeChildren) Get(_ context.Context, id string) (*pkg.Session, error) {
	session, ok := c.sessions[id]
	if !ok {
		return nil, pkg.ErrSessionNotFound
	}
	return session, nil
}

func (c *fakeChildren) Stop(_ context.Context, id string) error {
	if c.stopErr != nil {
		return c.stopErr
	}
	c.stopped = append(c.stopped, id)
	return nil
}

var _ = Describe("Stopper on the daemon's own children", func() {
	var (
		ctx      context.Context
		vault    *stopVaultCLI
		closer   *fakeCloser
		children *fakeChildren
		lines    []string
		stopper  *managerfleet.Stopper
	)

	intPtr := func(v int) *int { return &v }

	BeforeEach(func() {
		ctx = context.Background()
		vault = &stopVaultCLI{sessionID: "sid-child"}
		closer = &fakeCloser{refusal: "unknown-session-id", detail: "no registry entry"}
		children = &fakeChildren{sessions: map[string]*pkg.Session{}}
		lines = nil
		stopper = &managerfleet.Stopper{
			Driver:     &managerfleet.Driver{},
			Scripts:    &stopScripts{results: map[string]pkg.ScriptResult{}},
			Python:     "python3",
			ScriptsDir: "/sup/scripts",
			VaultCLI:   vault,
			Closer:     closer,
			Children:   children,
			Logf:       func(line string) { lines = append(lines, line) },
		}
	})

	stop := func() managerfleet.StopResult {
		result, err := stopper.Stop(ctx, "v", "task", "My Task")
		Expect(err).NotTo(HaveOccurred())
		return result
	}

	closeStep := func(result managerfleet.StopResult) managerfleet.StopStep {
		last := result.Steps[len(result.Steps)-1]
		Expect(last.Step).To(Equal(managerfleet.StopStepClose))
		return last
	}

	It("answers closed for an exited child no live process carries, without stopping or close-worker", func() {
		children.sessions["sid-child"] = &pkg.Session{
			ID: "sid-child", State: pkg.StateExited, ExitCode: intPtr(0),
		}
		stopper.Registry = registryWith("sid-child", deadPID)
		result := stop()
		Expect(result.Result).To(Equal(managerfleet.StopClosed))
		Expect(result.Detail).To(ContainSubstring("had already ended"))
		Expect(result.Detail).To(ContainSubstring("no live process carries this session id"))
		Expect(closeStep(result).OK).To(BeTrue())
		Expect(closeStep(result).Output).To(ContainSubstring("had already ended"))
		Expect(children.stopped).To(BeEmpty())
		Expect(closer.closed).To(BeEmpty())
	})

	It("falls through to close-worker.py for an exited child a live process still carries", func() {
		children.sessions["sid-child"] = &pkg.Session{
			ID: "sid-child", State: pkg.StateExited, ExitCode: intPtr(0),
		}
		stopper.Registry = registryWith("sid-child", os.Getpid())
		closer.refusal = ""
		result := stop()
		Expect(result.Result).To(Equal(managerfleet.StopClosed))
		// The child record said exited, but a live pid carries the id: the close
		// must reach close-worker.py, which resolves that pid and ends it. The
		// child table's own Stop is never called — it would refuse `exited`.
		Expect(closer.closed).To(Equal([]string{"sid-child"}))
		Expect(children.stopped).To(BeEmpty())
	})

	It("refuses liveness-unknown when the child reads exited and the registry cannot be read", func() {
		children.sessions["sid-child"] = &pkg.Session{
			ID: "sid-child", State: pkg.StateExited, ExitCode: intPtr(0),
		}
		gone := GinkgoT().TempDir()
		Expect(os.Remove(gone)).To(Succeed())
		stopper.Registry = pkg.NewSessionRegistry(gone)
		result := stop()
		Expect(result.Result).To(Equal(managerfleet.StopRefusedLivenessUnknown))
		Expect(result.Detail).To(ContainSubstring("could not be read"))
		Expect(children.stopped).To(BeEmpty())
		Expect(closer.closed).To(BeEmpty())
	})

	It("stops an idle live child and answers closed", func() {
		children.sessions["sid-child"] = &pkg.Session{
			ID: "sid-child", State: pkg.StateIdle, LastEventAgeSeconds: intPtr(30),
		}
		result := stop()
		Expect(result.Result).To(Equal(managerfleet.StopClosed))
		Expect(children.stopped).To(Equal([]string{"sid-child"}))
		Expect(closer.closed).To(BeEmpty())
	})

	It("answers closed when the child exits between the read and the stop", func() {
		children.sessions["sid-child"] = &pkg.Session{ID: "sid-child", State: pkg.StateIdle}
		children.stopErr = pkg.ErrSessionExited
		result := stop()
		Expect(result.Result).To(Equal(managerfleet.StopClosed))
		Expect(result.Detail).To(ContainSubstring("already ended"))
	})

	It("answers close-worker-unrunnable when the stop fails", func() {
		children.sessions["sid-child"] = &pkg.Session{ID: "sid-child", State: pkg.StateIdle}
		children.stopErr = stderrors.New("kill failed")
		result := stop()
		Expect(result.Result).To(Equal(managerfleet.StopRefusedCloseUnrunnable))
		Expect(result.Detail).To(ContainSubstring("kill failed"))
	})

	It("refuses gate-held for a child parked on a permission request", func() {
		children.sessions["sid-child"] = &pkg.Session{
			ID: "sid-child", State: pkg.StateGenerating, PendingTurns: 1,
			Question: &pkg.Question{
				RequestID: "req-1", Kind: pkg.AnswerKindPermission, ToolName: "Bash",
			},
		}
		result := stop()
		Expect(result.Result).To(Equal(managerfleet.StopRefusedGateHeld))
		Expect(result.Detail).To(ContainSubstring("permission request"))
		Expect(result.Detail).To(ContainSubstring("Bash"))
		Expect(result.Detail).To(ContainSubstring("req-1"))
		Expect(closeStep(result).OK).To(BeFalse())
		Expect(children.stopped).To(BeEmpty())
		Expect(closer.closed).To(BeEmpty())
	})

	It("refuses gate-held for a child parked on a question", func() {
		children.sessions["sid-child"] = &pkg.Session{
			ID: "sid-child", State: pkg.StateIdle,
			Question: &pkg.Question{RequestID: "req-2", Kind: pkg.AnswerKindQuestion},
		}
		result := stop()
		Expect(result.Result).To(Equal(managerfleet.StopRefusedGateHeld))
		Expect(result.Detail).To(ContainSubstring("question"))
		Expect(children.stopped).To(BeEmpty())
	})

	It("refuses busy-target for a generating child", func() {
		children.sessions["sid-child"] = &pkg.Session{
			ID: "sid-child", State: pkg.StateGenerating, PendingTurns: 1,
		}
		result := stop()
		Expect(result.Result).To(Equal(managerfleet.StopRefusedBusyTarget))
		Expect(result.Detail).To(ContainSubstring("generating"))
		Expect(children.stopped).To(BeEmpty())
		Expect(closer.closed).To(BeEmpty())
	})

	It("refuses busy-target for an idle child with a turn on its way", func() {
		children.sessions["sid-child"] = &pkg.Session{
			ID: "sid-child", State: pkg.StateIdle, PendingTurns: 1, LastEventAgeSeconds: intPtr(5),
		}
		Expect(stop().Result).To(Equal(managerfleet.StopRefusedBusyTarget))
		Expect(children.stopped).To(BeEmpty())
	})

	It("stops an idle child whose pending turn is lost past the stale bound", func() {
		stale := int(pkg.DefaultPendingTurnStaleAfter.Seconds())
		children.sessions["sid-child"] = &pkg.Session{
			ID: "sid-child", State: pkg.StateIdle, PendingTurns: 1, LastEventAgeSeconds: &stale,
		}
		Expect(stop().Result).To(Equal(managerfleet.StopClosed))
		Expect(children.stopped).To(Equal([]string{"sid-child"}))
	})

	It("sends a session the table does not hold to close-worker.py unchanged", func() {
		closer.refusal = ""
		result := stop()
		Expect(result.Result).To(Equal(managerfleet.StopClosed))
		Expect(closer.closed).To(Equal([]string{"sid-child"}))
		Expect(children.stopped).To(BeEmpty())
	})

	It("passes close-worker.py's refusal through for a session the table does not hold", func() {
		result := stop()
		Expect(result.Result).To(Equal("refused:unknown-session-id"))
		Expect(result.Detail).To(Equal("no registry entry"))
	})

	Describe("a manager child", func() {
		var asked []string

		BeforeEach(func() {
			asked = nil
			children.sessions["sid-child"] = &pkg.Session{
				ID: "sid-child", State: pkg.StateIdle, Role: "manager",
			}
		})

		workers := func(ids []string, err error) {
			stopper.LiveWorkers = func(_ context.Context, managerID string) ([]string, error) {
				asked = append(asked, managerID)
				return ids, err
			}
		}

		It("refuses live-workers while it has live workers", func() {
			workers([]string{"aaaaaaaa-1111", "bbbbbbbb-2222"}, nil)
			result := stop()
			Expect(result.Result).To(Equal(managerfleet.StopRefusedLiveWorkers))
			Expect(result.Detail).To(ContainSubstring("still has 2 live worker(s) (aaaaaaaa, bbbbbbbb)"))
			Expect(asked).To(Equal([]string{"sid-child"}))
			Expect(children.stopped).To(BeEmpty())
			Expect(closer.closed).To(BeEmpty())
		})

		It("stops it when it has no live workers", func() {
			workers([]string{}, nil)
			result := stop()
			Expect(result.Result).To(Equal(managerfleet.StopClosed))
			Expect(asked).To(Equal([]string{"sid-child"}))
			Expect(children.stopped).To(Equal([]string{"sid-child"}))
		})

		It("refuses liveness-unknown when its workers cannot be counted", func() {
			workers(nil, stderrors.New("ledger down"))
			result := stop()
			Expect(result.Result).To(Equal(managerfleet.StopRefusedLivenessUnknown))
			Expect(result.Detail).To(ContainSubstring("ledger down"))
			Expect(children.stopped).To(BeEmpty())
		})

		It("checks the recorded session of a goal page even without the manager role", func() {
			children.sessions["sid-child"].Role = "agent"
			workers([]string{"cccccccc-3333"}, nil)
			result, err := stopper.Stop(ctx, "v", "goal", "My Goal")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Result).To(Equal(managerfleet.StopRefusedLiveWorkers))
		})

		It("does not ask for the workers of a task's agent child", func() {
			children.sessions["sid-child"].Role = "agent"
			workers([]string{"cccccccc-3333"}, nil)
			Expect(stop().Result).To(Equal(managerfleet.StopClosed))
			Expect(asked).To(BeEmpty())
		})
	})

	Describe("the log line", func() {
		It("logs one line per stop naming the result and no failed step", func() {
			children.sessions["sid-child"] = &pkg.Session{ID: "sid-child", State: pkg.StateIdle}
			stop()
			Expect(lines).To(HaveLen(1))
			Expect(lines[0]).To(HavePrefix("job=stop "))
			Expect(lines[0]).To(ContainSubstring(` vault=v kind=task name="My Task" session=sid-child result=closed failed_step=- detail="wrapper child sid-child stopped`))
		})

		It("names the failing step and its output", func() {
			children.sessions["sid-child"] = &pkg.Session{ID: "sid-child", State: pkg.StateGenerating}
			stop()
			Expect(lines).To(HaveLen(1))
			Expect(lines[0]).To(ContainSubstring("result=refused:busy-target failed_step=close detail="))
		})

		It("names read-session for an unreadable page, with no session", func() {
			vault.getErr = stderrors.New("vault-cli failed")
			stop()
			Expect(lines).To(HaveLen(1))
			Expect(lines[0]).To(ContainSubstring(
				`session=- result=refused:page-unreadable failed_step=read-session detail="vault-cli failed"`))
		})

		It("caps the detail at 200 characters and keeps the line on one line", func() {
			vault.getErr = stderrors.New(strings.Repeat("x", 300) + "\nsecond line")
			stop()
			Expect(lines).To(HaveLen(1))
			Expect(lines[0]).NotTo(ContainSubstring("\n"))
			Expect(lines[0]).To(HaveSuffix(`detail="` + strings.Repeat("x", 200) + `"`))
		})

		It("logs a stop whose request ends while queued", func() {
			release := make(chan struct{})
			entered := make(chan struct{})
			holder := &managerfleet.Stopper{
				Driver: stopper.Driver, Scripts: &stopScripts{results: map[string]pkg.ScriptResult{}},
				Python: "python3", ScriptsDir: "/sup/scripts",
				VaultCLI: &stopVaultCLI{sessionID: "sid-holder"},
				Closer: &ctxCloser{hook: func(context.Context) {
					close(entered)
					<-release
				}},
				Logf: func(string) {},
			}
			done := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(done)
				_, err := holder.Stop(ctx, "v", "task", "Holder")
				Expect(err).NotTo(HaveOccurred())
			}()
			Eventually(entered).Should(BeClosed())

			queued, cancel := context.WithCancel(ctx)
			cancel()
			_, err := stopper.Stop(queued, "v", "task", "My Task")
			Expect(err).To(HaveOccurred())
			Expect(lines).To(HaveLen(1))
			Expect(lines[0]).To(ContainSubstring(
				`name="My Task" session=- result=error failed_step=queue`))

			close(release)
			Eventually(done).Should(BeClosed())
		})
	})
})

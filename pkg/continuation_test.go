// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"os"
	"path/filepath"
	"sync"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("bounded continuation", func() {
	ginkgo.Describe("closerWantsContinuation", func() {
		ginkgo.It("continues a closer whose next step is the session's own", func() {
			closer := "🟢 ACTIVE · nothing running · nothing needed\n" +
				"👤 You: nothing\n" +
				"⏰ Next: subtask 3 — implement the cap"
			gomega.Expect(closerWantsContinuation(closer)).To(gomega.BeTrue())
		})

		ginkgo.It("continues a closer with no 👤 You line at all", func() {
			closer := "⏰ Next: finish the worktree extraction"
			gomega.Expect(closerWantsContinuation(closer)).To(gomega.BeTrue())
		})

		for _, verb := range []string{
			"👤 You: `pick — 1. X · 2. Y`",
			"👤 You: `approve: gh pr merge 12`",
			"👤 You: `you run: gh pr merge --admin`",
			"👤 You: `review: the diff — reply ok`",
			"👤 You: `later (on the manager's reply): continue`",
		} {
			verb := verb
			ginkgo.It("never continues a waiting verb: "+verb, func() {
				closer := verb + "\n⏰ Next: the operator answers"
				gomega.Expect(closerWantsContinuation(closer)).To(gomega.BeFalse())
			})
		}

		for _, next := range []string{
			"⏰ Next: the operator answers the card",
			"⏰ Next: a reply from the goal manager",
			"⏰ Next: the PR #303 review lands",
			"⏰ Next: CI turns green",
			"⏰ Next: the clock reaches 20:15",
		} {
			next := next
			ginkgo.It("never continues a step that belongs to someone else: "+next, func() {
				gomega.Expect(closerWantsContinuation("👤 You: nothing\n" + next)).To(gomega.BeFalse())
			})
		}

		// The waiting tokens are matched word-anchored, not as substrings. Each word
		// below contains one of them — decide/ci, discard/card, preview/review,
		// awaiting/wait — and is an ordinary own-step word, so it must NOT suppress
		// the continuation.
		for _, next := range []string{
			"⏰ Next: decide between the two options",
			"⏰ Next: discard the temp file",
			"⏰ Next: preview the rendered page",
			"⏰ Next: clear the awaiting queue",
		} {
			next := next
			ginkgo.It("still continues on an own-step word that contains a waiting token: "+next, func() {
				gomega.Expect(closerWantsContinuation("👤 You: nothing\n" + next)).To(gomega.BeTrue())
			})
		}

		ginkgo.It("never continues a closer with no ⏰ Next line", func() {
			gomega.Expect(closerWantsContinuation("👤 You: nothing")).To(gomega.BeFalse())
		})

		ginkgo.It("never continues an empty closer", func() {
			gomega.Expect(closerWantsContinuation("")).To(gomega.BeFalse())
		})
	})

	ginkgo.Describe("continuationStep", func() {
		ginkgo.It("counts 1, 2, 3 and stops before a fourth", func() {
			count, over := continuationStep("", 0, "h1")
			gomega.Expect(count).To(gomega.Equal(1))
			gomega.Expect(over).To(gomega.BeFalse())

			count, over = continuationStep("h1", 1, "h1")
			gomega.Expect(count).To(gomega.Equal(2))
			gomega.Expect(over).To(gomega.BeFalse())

			count, over = continuationStep("h1", 2, "h1")
			gomega.Expect(count).To(gomega.Equal(3))
			gomega.Expect(over).To(gomega.BeFalse())

			// The fourth non-moving turn is the stop, so no continuation=4 is sent.
			count, over = continuationStep("h1", 3, "h1")
			gomega.Expect(count).To(gomega.Equal(4))
			gomega.Expect(over).To(gomega.BeTrue())
		})

		ginkgo.It("restarts the count when the fingerprint moves", func() {
			count, over := continuationStep("h1", 3, "h2")
			gomega.Expect(count).To(gomega.Equal(1))
			gomega.Expect(over).To(gomega.BeFalse())
		})

		ginkgo.It("keeps the bound when the fingerprint cannot be read", func() {
			count, over := continuationStep("h1", 3, "")
			gomega.Expect(count).To(gomega.Equal(4))
			gomega.Expect(over).To(gomega.BeTrue())
		})

		ginkgo.It("counts an unreadable fingerprint as unchanged from the start", func() {
			count, over := continuationStep("", 0, "")
			gomega.Expect(count).To(gomega.Equal(1))
			gomega.Expect(over).To(gomega.BeFalse())
		})
	})

	// The single-flight reservation is what stops a duplicate turn-end in the same
	// window from injecting a second continuation turn. Two evaluations racing must
	// produce exactly one claim — the old code had no claim at all, so both would
	// have sent.
	ginkgo.Describe("claimContinuation", func() {
		ginkgo.It("lets exactly one of two racing turn ends claim the slot", func() {
			worker := &child{id: "race", session: Session{State: StateIdle}}
			start := make(chan struct{})
			var wg sync.WaitGroup
			claims := make([]continuationClaim, 2)
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					_, _, claims[i] = worker.claimContinuation("h1")
				}(i)
			}
			close(start)
			wg.Wait()

			claimed := 0
			for _, claim := range claims {
				if claim == continuationClaimed {
					claimed++
				}
			}
			gomega.Expect(claimed).To(gomega.Equal(1))
		})

		ginkgo.It("refuses a second claim while the first is in flight", func() {
			worker := &child{id: "seq", session: Session{State: StateIdle}}
			_, _, first := worker.claimContinuation("h1")
			gomega.Expect(first).To(gomega.Equal(continuationClaimed))

			_, _, second := worker.claimContinuation("h1")
			gomega.Expect(second).To(gomega.Equal(continuationInFlight))

			worker.releaseContinuation()
			_, _, third := worker.claimContinuation("h1")
			gomega.Expect(third).To(gomega.Equal(continuationClaimed))
		})

		ginkgo.It("does not claim when a turn is already open", func() {
			worker := &child{id: "open", session: Session{State: StateGenerating}}
			_, _, claim := worker.claimContinuation("h1")
			gomega.Expect(claim).To(gomega.Equal(continuationNotDue))
		})
	})

	ginkgo.Describe("progressReadingFor", func() {
		writePage := func(body string) string {
			dir := ginkgo.GinkgoT().TempDir()
			path := filepath.Join(dir, "task.md")
			gomega.Expect(os.WriteFile(
				path,
				[]byte("---\nstatus: in_progress\n---\n\n"+body),
				0o600,
			)).To(gomega.Succeed())
			return path
		}

		ginkgo.It("is stable across a frontmatter-only change", func() {
			first := progressReadingFor(writePage("# Progress\n\n- did a thing\n"))
			second := progressReadingFor(writePage("# Progress\n\n- did a thing\n"))
			gomega.Expect(first).To(gomega.Equal(second))
			gomega.Expect(first).ToNot(gomega.BeEmpty())
		})

		ginkgo.It("changes when the Progress section moves", func() {
			before := progressReadingFor(writePage("# Progress\n\n- did a thing\n"))
			after := progressReadingFor(writePage("# Progress\n\n- did a thing\n- did another\n"))
			gomega.Expect(before).ToNot(gomega.Equal(after))
		})

		ginkgo.It("changes when a checkbox is ticked", func() {
			before := progressReadingFor(writePage("# Tasks\n\n- [ ] one\n- [ ] two\n"))
			after := progressReadingFor(writePage("# Tasks\n\n- [x] one\n- [ ] two\n"))
			gomega.Expect(before).ToNot(gomega.Equal(after))
		})

		ginkgo.It("returns empty for a missing file", func() {
			gomega.Expect(progressReadingFor(filepath.Join(ginkgo.GinkgoT().TempDir(), "nope.md"))).
				To(gomega.BeEmpty())
		})
	})
})

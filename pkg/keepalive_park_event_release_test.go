// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"

	"github.com/bborbe/errors"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("NewParkEventRelease", func() {
	ctx := context.Background()

	dueJSON := func(watches ...ParkEventWatch) string {
		out, err := json.Marshal(ParkEventDue{Store: "readable", Due: watches})
		gomega.Expect(err).To(gomega.Not(gomega.HaveOccurred()))
		return string(out)
	}

	ginkgo.It("releases every session of the watch that carries the task", func() {
		var calls [][]string
		run := func(_ context.Context, args ...string) (string, int, error) {
			calls = append(calls, args)
			if len(args) == 2 && args[0] == "due" && args[1] == "--json" {
				return dueJSON(ParkEventWatch{
					Slug:     "watch-a",
					Tasks:    map[string]string{"s1": "task-a", "s2": "task-a"},
					Sessions: []string{"s1", "s2"},
				}), 0, nil
			}
			return "", 0, nil
		}

		err := NewParkEventRelease(run)(ctx, "task-a")

		gomega.Expect(err).To(gomega.Not(gomega.HaveOccurred()))
		gomega.Expect(calls).To(gomega.HaveLen(3)) // due + two releases
		gomega.Expect(calls[1]).To(gomega.Equal([]string{"release", "--event", "watch-a", "--session", "s1"}))
		gomega.Expect(calls[2]).To(gomega.Equal([]string{"release", "--event", "watch-a", "--session", "s2"}))
	})

	ginkgo.It("does nothing when no due watch carries the task", func() {
		var calls [][]string
		run := func(_ context.Context, args ...string) (string, int, error) {
			calls = append(calls, args)
			return dueJSON(ParkEventWatch{
				Slug:     "watch-b",
				Tasks:    map[string]string{"s3": "other"},
				Sessions: []string{"s3"},
			}), 0, nil
		}

		err := NewParkEventRelease(run)(ctx, "task-a")

		gomega.Expect(err).To(gomega.Not(gomega.HaveOccurred()))
		gomega.Expect(calls).To(gomega.HaveLen(1))
	})

	ginkgo.It("releases only the sessions that carry the terminal task", func() {
		var calls [][]string
		run := func(_ context.Context, args ...string) (string, int, error) {
			calls = append(calls, args)
			if len(args) == 2 && args[0] == "due" {
				return dueJSON(ParkEventWatch{
					Slug:     "watch-mixed",
					Tasks:    map[string]string{"s1": "terminal", "s2": "live"},
					Sessions: []string{"s1", "s2"},
				}), 0, nil
			}
			return "", 0, nil
		}

		err := NewParkEventRelease(run)(ctx, "terminal")

		gomega.Expect(err).To(gomega.Not(gomega.HaveOccurred()))
		gomega.Expect(calls).To(gomega.HaveLen(2)) // due + one release
		gomega.Expect(calls[1]).To(gomega.Equal([]string{"release", "--event", "watch-mixed", "--session", "s1"}))
	})

	ginkgo.It("surfaces an unreadable store", func() {
		run := func(_ context.Context, args ...string) (string, int, error) {
			return `{"store":"unreadable","reason":"boom","due":[]}`, 0, nil
		}

		err := NewParkEventRelease(run)(ctx, "t")

		gomega.Expect(err).To(gomega.HaveOccurred())
	})

	ginkgo.It("surfaces a release failure", func() {
		run := func(_ context.Context, args ...string) (string, int, error) {
			if len(args) == 2 && args[0] == "due" {
				return dueJSON(ParkEventWatch{
					Slug:     "w",
					Tasks:    map[string]string{"s": "t"},
					Sessions: []string{"s"},
				}), 0, nil
			}
			return "", 0, errors.New(ctx, "release refused")
		}

		err := NewParkEventRelease(run)(ctx, "t")

		gomega.Expect(err).To(gomega.HaveOccurred())
	})
})

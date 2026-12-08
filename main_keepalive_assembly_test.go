// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	stderrors "errors"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/bborbe/claude-wrapper/pkg"
)

var _ = ginkgo.Describe("keepaliveAssemblyAttempts", func() {
	var ctx context.Context

	ginkgo.BeforeEach(func() {
		ctx = context.Background()
	})

	ginkgo.It("returns the job on the first successful assembly without waiting", func() {
		want := &pkg.KeepaliveJob{}
		waited := 0
		got := keepaliveAssemblyAttempts(
			ctx,
			func() (*pkg.KeepaliveJob, error) { return want, nil },
			func(context.Context, time.Duration) bool { waited++; return true },
		)
		gomega.Expect(got).To(gomega.BeIdenticalTo(want))
		gomega.Expect(waited).To(gomega.Equal(0))
	})

	ginkgo.It("retries with doubling capped backoff until assembly succeeds", func() {
		want := &pkg.KeepaliveJob{}
		calls := 0
		assemble := func() (*pkg.KeepaliveJob, error) {
			calls++
			if calls < 3 {
				return nil, stderrors.New("vault-cli config list did not finish")
			}
			return want, nil
		}
		var delays []time.Duration
		wait := func(_ context.Context, d time.Duration) bool {
			delays = append(delays, d)
			return true
		}
		got := keepaliveAssemblyAttempts(ctx, assemble, wait)
		gomega.Expect(got).To(gomega.BeIdenticalTo(want))
		gomega.Expect(calls).To(gomega.Equal(3))
		gomega.Expect(delays).To(gomega.Equal([]time.Duration{
			keepaliveAssemblyRetryInitial,
			keepaliveAssemblyRetryInitial * 2,
		}))
	})

	ginkgo.It("returns nil when the context ends during a wait", func() {
		assemble := func() (*pkg.KeepaliveJob, error) {
			return nil, stderrors.New("still unreadable")
		}
		wait := func(context.Context, time.Duration) bool { return false }
		got := keepaliveAssemblyAttempts(ctx, assemble, wait)
		gomega.Expect(got).To(gomega.BeNil())
	})

	ginkgo.It("caps the backoff at keepaliveAssemblyRetryMax", func() {
		want := &pkg.KeepaliveJob{}
		calls := 0
		assemble := func() (*pkg.KeepaliveJob, error) {
			calls++
			if calls < 6 {
				return nil, stderrors.New("still unreadable")
			}
			return want, nil
		}
		var last time.Duration
		wait := func(_ context.Context, d time.Duration) bool {
			last = d
			return true
		}
		got := keepaliveAssemblyAttempts(ctx, assemble, wait)
		gomega.Expect(got).To(gomega.BeIdenticalTo(want))
		gomega.Expect(last).To(gomega.Equal(keepaliveAssemblyRetryMax))
	})
})

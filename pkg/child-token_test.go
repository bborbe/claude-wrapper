// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// A spawned child is stripped of CLAUDE_CODE_SESSION_ID, so it has no resolved_by
// to answer with. The token minted for it at spawn is what makes its answer
// verifiable, and the registration is what lets the controller check the pair.
var _ = ginkgo.Describe("child token", func() {
	ginkgo.It("mints a 256-bit hex token", func() {
		token, err := mintChildToken()
		gomega.Expect(err).To(gomega.BeNil())
		gomega.Expect(token).To(gomega.HaveLen(64))
	})

	ginkgo.It("mints a different token each call", func() {
		first, err := mintChildToken()
		gomega.Expect(err).To(gomega.BeNil())
		second, err := mintChildToken()
		gomega.Expect(err).To(gomega.BeNil())
		gomega.Expect(first).NotTo(gomega.Equal(second))
	})

	ginkgo.It("registers the session and token pair with the controller", func() {
		var got map[string]string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gomega.Expect(r.URL.Path).To(gomega.Equal("/api/1.0/attention-child-token"))
			gomega.Expect(r.Method).To(gomega.Equal(http.MethodPost))
			gomega.Expect(json.NewDecoder(r.Body).Decode(&got)).To(gomega.Succeed())
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		gomega.Expect(registerChildToken(context.Background(), server.URL, "child-1", "tok-a")).To(gomega.Succeed())
		gomega.Expect(got).To(gomega.Equal(map[string]string{"session_id": "child-1", "token": "tok-a"}))
	})

	// A refused registration is logged, never returned as a spawn failure: the
	// child is already running and an unregistered token only degrades its audit.
	ginkgo.It("does not fail when the controller rejects the registration", func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		}))
		defer server.Close()

		gomega.Expect(registerChildToken(context.Background(), server.URL, "child-1", "tok-a")).To(gomega.Succeed())
	})
})

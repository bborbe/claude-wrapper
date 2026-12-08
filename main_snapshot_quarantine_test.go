// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/bborbe/claude-wrapper/pkg/managerfleet"
)

type recordingCardPoster struct {
	cards []managerfleet.ParkCard
}

func (p *recordingCardPoster) Post(_ context.Context, card managerfleet.ParkCard) error {
	p.cards = append(p.cards, card)
	return nil
}

var _ = ginkgo.Describe("snapshotQuarantinedCard", func() {
	ctx := context.Background()

	ginkgo.It("posts exactly one card naming the quarantined file", func() {
		// A quarantine restarts every stall counter. Named only on a tick's
		// stderr, that would be as silent as the corruption it repairs.
		poster := &recordingCardPoster{}
		const quarantined = "/state/fleet-snapshot.json.corrupt-20261208T084700.000000000Z"

		err := snapshotQuarantinedCard(poster)(ctx, quarantined)

		gomega.Expect(err).To(gomega.BeNil())
		gomega.Expect(poster.cards).To(gomega.HaveLen(1))
		card := poster.cards[0]
		gomega.Expect(card.Payload).To(gomega.ContainSubstring(quarantined))
		gomega.Expect(card.SessionID).To(gomega.Equal(snapshotQuarantineProducer))
		gomega.Expect(card.DedupKey).To(gomega.Equal(
			"fleet-snapshot-corrupt:fleet-snapshot.json.corrupt-20261208T084700.000000000Z"))
	})

	ginkgo.It("keys two quarantines apart, so a second corruption is a second card", func() {
		poster := &recordingCardPoster{}
		report := snapshotQuarantinedCard(poster)

		gomega.Expect(report(ctx, "/state/fleet-snapshot.json.corrupt-a")).To(gomega.Succeed())
		gomega.Expect(report(ctx, "/state/fleet-snapshot.json.corrupt-b")).To(gomega.Succeed())

		gomega.Expect(poster.cards).To(gomega.HaveLen(2))
		gomega.Expect(poster.cards[0].DedupKey).ToNot(gomega.Equal(poster.cards[1].DedupKey))
	})
})

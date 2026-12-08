// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"sync"

	"github.com/bborbe/errors"
)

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

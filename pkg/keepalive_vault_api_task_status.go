// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
)

// NewVaultAPITaskStatus answers a task's status from vault-api, using the same
// index the blockers read.
//
// ⚠️ **A row the index does not carry answers an empty status.** It cannot be
// proven terminal, so the tick attempts the resume and the open surface reports
// `missing-row` — the same fail-safe the blocker read applies.
func NewVaultAPITaskStatus(
	client VaultAPIClient,
) func(ctx context.Context, task string) (string, error) {
	return func(ctx context.Context, task string) (string, error) {
		if client == nil {
			return "", errors.New(ctx, "task status read has no vault-api client")
		}
		items, err := client.ListAll(ctx, "task")
		if err != nil {
			return "", errors.Wrap(ctx, err, "list tasks failed")
		}
		want := strings.ToLower(strings.TrimSpace(task))
		var terminal string
		matched := false
		for _, item := range items {
			if strings.ToLower(item.Title) != want {
				continue
			}
			matched = true
			if !isTerminalTaskStatus(item.Status) {
				// A same-titled row in another vault is not terminal: releasing on
				// this one's behalf would drop a live watch. Answer the non-terminal
				// status so no release happens.
				return item.Status, nil
			}
			terminal = item.Status
		}
		if !matched {
			return "", nil
		}
		return terminal, nil
	}
}

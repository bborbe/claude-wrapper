// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"io"
	"os"

	"github.com/bborbe/errors"
)

// ProbeVaults answers the one question a per-row read cannot: can this daemon
// read its vaults at all?
//
// A daemon that has lost macOS Full-Disk-Access fails every page read with the
// same EPERM. Reporting that as one `row-unreadable` per row turns a single
// broken process into a fleet of broken pages, and makes the diagnosis cost
// proportional to the number of rows. The probe reads each configured vault's
// root once, so a caller can name the daemon-wide fault once instead of N times.
//
// It returns the first failure, naming the vault and the OS error, or nil when
// every vault root is readable. A vault with no configured path is skipped: that
// is a configuration fault the per-row read already reports by name.
func ProbeVaults(ctx context.Context, vaults []Vault) error {
	for _, vault := range vaults {
		if vault.Path == "" {
			continue
		}
		if err := probeVaultRoot(ctx, vault); err != nil {
			return err
		}
	}
	return nil
}

// probeVaultRoot opens one vault root and reads a single directory entry.
//
// The directory read is load-bearing: `os.Stat` on a TCC-denied path can succeed
// while every read below it fails, so a stat-only probe would report a healthy
// vault on exactly the daemon this exists to catch.
func probeVaultRoot(ctx context.Context, vault Vault) error {
	dir, err := os.Open(vault.Path)
	if err != nil {
		return errors.Wrapf(ctx, err, "read vault %q at %s", vault.Name, vault.Path)
	}
	defer func() {
		_ = dir.Close()
	}()
	if _, err := dir.Readdirnames(1); err != nil && !stderrors.Is(err, io.EOF) {
		return errors.Wrapf(ctx, err, "read vault %q at %s", vault.Name, vault.Path)
	}
	return nil
}

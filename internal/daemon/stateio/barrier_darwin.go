// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stateio

import (
	"os"

	"golang.org/x/sys/unix"
)

// orderBeforeRename makes the drive keep f's bytes ahead of anything written
// after it, so a rename that survives a power loss names a whole file. It does
// not wait for the drive's cache to empty, which costs about as much as the
// commit itself; the directory sync that must follow the rename empties it once
// for both. A volume without write barriers gets the full sync.
func orderBeforeRename(f *os.File) error {
	if _, err := unix.FcntlInt(f.Fd(), unix.F_BARRIERFSYNC, 0); err == nil {
		return nil
	}
	return f.Sync()
}

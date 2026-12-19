// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"os"
	"testing"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
)

func TestMain(m *testing.M) {
	// Daemon unit tests create thousands of throwaway SQLite databases under
	// t.TempDir(). Relaxing F_FULLFSYNC inside the daemon test binary avoids
	// physical SSD barrier serialization across shards while preserving all
	// SQL, triggers, foreign keys, SHA-256 digests, exclusive WAL locking, and
	// schema manifest checks. corestore's own durability suite and production
	// binaries never call SetTestFastSync and always enforce fullfsync(ON).
	corestore.SetTestFastSync(true)
	os.Exit(m.Run())
}

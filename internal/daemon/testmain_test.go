// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
)

// testHome is the empty home every test in this package starts from.
var testHome string

func TestMain(m *testing.M) {
	// Daemon unit tests create thousands of throwaway SQLite databases under
	// t.TempDir(). Relaxing F_FULLFSYNC inside the daemon test binary avoids
	// physical SSD barrier serialization across shards while preserving all
	// SQL, triggers, foreign keys, SHA-256 digests, exclusive WAL locking, and
	// schema manifest checks. corestore's own durability suite and production
	// binaries never call SetTestFastSync and always enforce fullfsync(ON).
	corestore.SetTestFastSync(true)
	os.Exit(runInEmptyHome(m))
}

// runInEmptyHome points every default state, cache, config and data path at an
// empty home. A test that starts a daemon and names only some of its roots would
// otherwise read the developer's own: retained broker statements are projected
// before the socket opens, so a long history makes such a test slow on that machine
// and quick on a clean one. The root is short because a socket path has a length
// limit.
func runInEmptyHome(m *testing.M) int {
	home, err := os.MkdirTemp("/tmp", "daemon-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create the tests' home:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(home) }()
	testHome = home
	if err := os.Setenv("HOME", home); err != nil {
		fmt.Fprintln(os.Stderr, "set the tests' home:", err)
		return 1
	}
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR"} {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintln(os.Stderr, "clear", name+":", err)
			return 1
		}
	}
	return m.Run()
}

func TestDefaultStatePathsStayInTheTestHome(t *testing.T) {
	path, err := stateio.DefaultTradingStatePath("daemon.db")
	if err != nil {
		t.Fatal(err)
	}
	if testHome == "" || !strings.HasPrefix(path, testHome+"/") {
		t.Fatalf("a daemon started with default roots would read %s, outside the tests' home", path)
	}
}

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
)

// The option that keeps a daemon off public sites covers the earnings release list,
// which otherwise downloads into the cache directory behind the caller's back. The
// refusal it logs names the address it asked.
func TestOfflineDaemonAsksNoPublicSiteForEarningsReleases(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	log := &lockedBuffer{}
	srv := New(Options{
		Config: &config.Resolved{}, SocketPath: filepath.Join(shortTempDir(t), "ibkrd.sock"), Version: "test",
		Logger: NewLogger(log, "warn"), StateDatabasePath: filepath.Join(privateTestDir(t), "daemon.db"),
		DisableMacroSources: true,
	})
	srv.earningsState.releases.Kick(t.Context())
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if line := log.String(); strings.Contains(line, "earnings release list: not refreshed") {
			if !strings.Contains(line, simulatorOfflineURL) {
				t.Fatalf("an offline daemon asked another address for the release list: %s", line)
			}
			return
		}
	}
	t.Fatalf("no refusal at the offline address: %s", log.String())
}

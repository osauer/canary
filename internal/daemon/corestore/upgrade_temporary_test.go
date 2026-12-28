// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// unlinkedOpenBytes is what this process's open files without a name take on
// disk, which is what SQLite's temporary files are while it uses them.
func unlinkedOpenBytes() uint64 {
	var total uint64
	for fd := range 256 {
		var st syscall.Stat_t
		if syscall.Fstat(fd, &st) == nil && st.Mode&syscall.S_IFMT == syscall.S_IFREG && st.Nlink == 0 {
			total += uint64(st.Blocks) * 512
		}
	}
	return total
}

// The space the upgrade asks for before it starts covers the temporary files it
// then takes, for one order that waited long and for many, and is not far more.
func TestUpgradeTemporaryBytesCoversWhatTheUpgradeTakes(t *testing.T) {
	const answers = 1500
	for _, orders := range []int{1, 30} {
		t.Run(fmt.Sprintf("%d orders", orders), func(t *testing.T) {
			path, _ := createStatementAuthority(t, storedRepeatPruneMigrationVersion-1, false)
			store, err := openWithPlan(t.Context(), Options{Path: path}, currentMigrationPlan()[:storedRepeatPruneMigrationVersion-1])
			if err != nil {
				t.Fatal(err)
			}
			terms := map[string]any{"status": "PreSubmitted", "message": strings.Repeat("x", 600)}
			var events []OrderEventRecord
			for i := range answers {
				ref, at := fmt.Sprintf("o%d", i%orders), time.Duration(i/orders)*time.Minute
				events = append(events, orderMessage(t, ref, 2*i, at, "broker-acknowledged", terms),
					orderMessage(t, ref, 2*i+1, at+500*time.Millisecond, "status-updated", terms))
			}
			for len(events) > 0 {
				n := min(400, len(events))
				if _, err := store.AppendOrderEvents(t.Context(), events[:n]); err != nil {
					t.Fatal(err)
				}
				events = events[n:]
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			estimate, err := UpgradeTemporaryBytes(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			if left, err := filepath.Glob(path + "-*"); err != nil || len(left) != 0 {
				t.Fatalf("sizing left %q beside the database: %v", left, err)
			}
			stop, peak := make(chan struct{}), make(chan uint64)
			go func() {
				var top uint64
				for {
					top = max(top, unlinkedOpenBytes())
					select {
					case <-stop:
						peak <- top
						return
					case <-time.After(time.Millisecond):
					}
				}
			}()
			result := prepareStatementDedupCandidate(t, path)
			close(stop)
			taken := <-peak
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("database %d KB, temporary files %d KB, estimate %d KB", info.Size()>>10, taken>>10, estimate>>10)
			if taken < uint64(info.Size()) {
				t.Fatalf("the temporary files took %d KB: the watch saw too little", taken>>10)
			}
			if estimate < taken || estimate > 2*taken {
				t.Fatalf("estimate %d KB for temporary files of %d KB", estimate>>10, taken>>10)
			}
			if after, err := UpgradeTemporaryBytes(t.Context(), result.Candidate.Path); err != nil || after != 0 {
				t.Fatalf("an upgraded database still asks for %d bytes: %v", after, err)
			}
		})
	}
}

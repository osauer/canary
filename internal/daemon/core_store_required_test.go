// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

// The daemon keeps its state in daemon.db alone. Without it Start refuses, no
// socket is opened, and no state or cache is kept in files instead.
func TestDaemonDoesNotStartWithoutItsStore(t *testing.T) {
	for name, breakStore := range map[string]func(t *testing.T, db string){
		"deleted": func(t *testing.T, db string) {
			// The head that daemon.db had reached is still on disk.
			store := openTestCoreStore(t, db)
			head, err := store.AuthorityHead(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if err := stateio.WriteAuthorityWatermark(db+".head", head); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(db); err != nil {
				t.Fatal(err)
			}
		},
		"cannot be created": func(t *testing.T, db string) {
			if err := os.WriteFile(filepath.Dir(db), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := shortTempDir(t)
			for _, env := range []string{"XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
				t.Setenv(env, filepath.Join(dir, env))
			}
			db := filepath.Join(dir, "store", "daemon.db")
			breakStore(t, db)
			socket := filepath.Join(dir, "ibkrd.sock")
			srv := New(Options{
				Config:     &config.Resolved{Gateway: config.Gateway{Host: "127.0.0.1", Port: new(4002), ClientID: new(99)}},
				SocketPath: socket, Version: "test", Logger: NewLogger(&bytes.Buffer{}, "error"), StateDatabasePath: db,
			})
			defer srv.Stop()
			if err := srv.Start(t.Context()); err == nil || !strings.Contains(err.Error(), storageRecoveryDoc) {
				t.Fatalf("Start = %v, want a refusal that names %s", err, storageRecoveryDoc)
			}
			if _, err := os.Lstat(socket); !os.IsNotExist(err) {
				t.Fatalf("the refused daemon left a socket: %v", err)
			}
			if err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
				if ext := filepath.Ext(path); ext == ".json" || ext == ".jsonl" {
					t.Errorf("the refused daemon kept %s", path)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

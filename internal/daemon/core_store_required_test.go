// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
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
		"both watermark records unreadable": func(t *testing.T, db string) {
			store := openTestCoreStore(t, db)
			head, err := store.AuthorityHead(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(store.Close(), stateio.WriteAuthorityWatermark(db+".head", head)); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(db + ".head")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(db+".head", make([]byte, info.Size()), 0o600); err != nil {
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

// A power loss while the watermark is written damages one of its two records.
// The daemon starts on the other one and both are whole again; a database
// older than that one is still refused.
func TestDaemonStartsWithOneWatermarkRecordDamaged(t *testing.T) {
	const second = 16 << 10
	for name, damaged := range map[string]int64{"the first": 0, "the second": second} {
		t.Run(name, func(t *testing.T) {
			dir := shortTempDir(t)
			for _, env := range []string{"XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
				t.Setenv(env, filepath.Join(dir, env))
			}
			db := filepath.Join(dir, "store", "daemon.db")
			var log bytes.Buffer
			open := func() (*Server, error) {
				log.Reset()
				srv := New(Options{
					Config:     &config.Resolved{Gateway: config.Gateway{Host: "127.0.0.1", Port: new(4002), ClientID: new(99)}},
					SocketPath: filepath.Join(dir, "ibkrd.sock"), Version: "test", Logger: NewLogger(&log, "warn"),
					StateDatabasePath: db, DisableMacroSources: true,
				})
				return srv, srv.openCoreStore(t.Context())
			}
			srv, err := open()
			if err != nil {
				t.Fatal(err)
			}
			if err := srv.closeCoreStore(); err != nil {
				t.Fatal(err)
			}
			head, err := stateio.LoadAuthorityWatermark(db + ".head")
			if err != nil {
				t.Fatal(err)
			}
			damage := func() {
				t.Helper()
				f, err := os.OpenFile(db+".head", os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.WriteAt(make([]byte, 100), damaged)
				if err := errors.Join(err, f.Close()); err != nil {
					t.Fatal(err)
				}
			}
			const warned = "one of the two records of daemon.db.head was damaged"
			if strings.Contains(log.String(), warned) {
				t.Fatalf("a whole file is reported as damaged: %s", log.String())
			}
			damage()
			if srv, err = open(); err != nil {
				t.Fatalf("one damaged record stopped the start: %v", err)
			}
			if err := srv.closeCoreStore(); err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(log.String(), warned); n != 1 {
				t.Fatalf("the start on the other record is logged %d times, want once: %s", n, log.String())
			}
			raw, err := os.ReadFile(db + ".head")
			if err != nil || bytes.IndexByte(raw, 0) >= 0 {
				t.Fatalf("the damaged record is still there (%v)", err)
			}

			head.HeadGeneration += 100
			if err := stateio.WriteAuthorityWatermark(db+".head", *head); err != nil {
				t.Fatal(err)
			}
			head.HeadGeneration++
			if err := stateio.WriteAuthorityWatermark(db+".head", *head); err != nil {
				t.Fatal(err)
			}
			damage()
			srv, err = open()
			if !errors.Is(err, corestore.ErrRollback) {
				_ = srv.closeCoreStore()
				t.Fatalf("a database older than the whole record: %v, want ErrRollback", err)
			}
		})
	}
}

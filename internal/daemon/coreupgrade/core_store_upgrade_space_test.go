// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package coreupgrade

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

const testGiB = uint64(1 << 30)

// The upgrade starts only when every file system it writes to has room: for the
// copies beside the database, and for SQLite's temporary files, which may lie on
// another one. A refusal leaves the database as it is and records no upgrade.
func TestCoreSchemaUpgradeChecksRoomForTemporaryFiles(t *testing.T) {
	temporaryDir := t.TempDir()
	t.Setenv("SQLITE_TMPDIR", temporaryDir)
	for _, tc := range []struct {
		name                string
		temporary           uint64
		database, elsewhere uint64 // free bytes; elsewhere 0: one file system
		short               string // the file system named, empty when it starts
		needs               uint64
	}{
		{name: "nothing to sort", database: 2 * testGiB},
		{name: "one file system with room for both", temporary: 5 * testGiB, database: 7 * testGiB},
		{name: "one file system with room for the copies only", temporary: 5 * testGiB, database: 5 * testGiB, short: "database", needs: 6 * testGiB},
		{name: "a small temporary file system", temporary: 5 * testGiB, database: 100 * testGiB, elsewhere: 4 * testGiB, short: "temporary", needs: 5 * testGiB},
		{name: "a temporary file system with room", temporary: 5 * testGiB, database: 2 * testGiB, elsewhere: 6 * testGiB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, source := newFakeAdvancingSchemaAuthority(t)
			before := mustTestValue(t, func() ([]byte, error) { return os.ReadFile(path) })
			ops := fakeCoreSchemaUpgradeOps()
			ops.temporaryBytes = func(context.Context, string) (uint64, error) { return tc.temporary, nil }
			ops.disk = func(dir string) (coreSchemaUpgradeDisk, error) {
				if dir == temporaryDir && tc.elsewhere != 0 {
					return coreSchemaUpgradeDisk{device: 2, available: tc.elsewhere}, nil
				}
				return coreSchemaUpgradeDisk{device: 1, available: tc.database}, nil
			}
			_, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), path, &source.Head, time.Now(), ops)
			if tc.short == "" {
				if err != nil {
					t.Fatalf("the upgrade did not run: %v", err)
				}
				return
			}
			dir := map[string]string{"database": filepath.Dir(path), "temporary": temporaryDir}[tc.short]
			space, ok := errors.AsType[*coreSchemaUpgradeSpaceError](err)
			if !ok || space.Dir != dir || space.RequiredBytes < tc.needs || space.RequiredBytes > tc.needs+1<<20 {
				t.Fatalf("err = %v, want %s needed in %s", err, FormatStorageBytes(tc.needs), dir)
			}
			if after := mustTestValue(t, func() ([]byte, error) { return os.ReadFile(path) }); !bytes.Equal(after, before) {
				t.Fatal("a refused upgrade changed the database")
			}
			if pending, err := Pending(path); err != nil || pending {
				t.Fatalf("a refused upgrade is recorded: %v, %v", pending, err)
			}
		})
	}
}

// driverDiskFull is the SQLite driver's own error for a database that cannot
// grow, brought about by a page limit instead of a full disk.
func driverDiskFull(t *testing.T) error {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "full.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{`CREATE TABLE t(b BLOB)`, `PRAGMA max_page_count=4`} {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	_, err = db.ExecContext(t.Context(), `INSERT INTO t VALUES (zeroblob(1000000))`)
	if err == nil {
		t.Fatal("the page limit did not hold")
	}
	return fmt.Errorf("apply migration: %w", err)
}

// A disk that fills up while the upgrade runs is reported as that, with what
// the upgrade needs and what is free, and the next start with room runs it.
func TestCoreSchemaUpgradeNamesADiskThatFilledUp(t *testing.T) {
	path, source := newFakeAdvancingSchemaAuthority(t)
	before := mustTestValue(t, func() ([]byte, error) { return os.ReadFile(path) })
	full := driverDiskFull(t)
	ops := fakeCoreSchemaUpgradeOps()
	ops.prepare = func(context.Context, corestore.UpgradeOptions) (corestore.UpgradeResult, error) {
		return corestore.UpgradeResult{}, full
	}
	_, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), path, &source.Head, time.Now(), ops)
	space, ok := errors.AsType[*coreSchemaUpgradeSpaceError](err)
	if !ok || space.Dir != filepath.Dir(path) || space.RequiredBytes < testGiB || !errors.Is(err, full) {
		t.Fatalf("err = %v, want the space message around the driver's error", err)
	}
	if !strings.Contains(err.Error(), "the disk filled up") {
		t.Fatalf("the message does not say so: %v", err)
	}
	if after := mustTestValue(t, func() ([]byte, error) { return os.ReadFile(path) }); !bytes.Equal(after, before) {
		t.Fatal("the failed upgrade changed the database")
	}
	if _, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), path, &source.Head, time.Now(), fakeCoreSchemaUpgradeOps()); err != nil {
		t.Fatalf("the next start with room: %v", err)
	}
}

// After the upgraded database is in place a full disk stops only the checks and
// the copy that follow. The message says so, and the next start finishes them.
func TestCoreSchemaUpgradeNamesADiskThatFilledUpAfterPublication(t *testing.T) {
	path, source := newFakeMaintenanceSchemaAuthority(t, 3)
	full := driverDiskFull(t)
	ops := fakeCoreSchemaUpgradeOps()
	ops.targetBackup = func(context.Context, corestore.UpgradeTargetBackupOptions) (corestore.BackupInfo, error) {
		return corestore.BackupInfo{}, full
	}
	_, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), path, &source.Head, time.Now(), ops)
	if err == nil || !errors.Is(err, full) || !strings.Contains(err.Error(), "after the upgraded database was put in place") {
		t.Fatalf("err = %v", err)
	}
	if got := readFakeSchemaFile(t, path); got.Version != source.TargetVersion {
		t.Fatalf("the database is at version %d, want the upgraded one", got.Version)
	}
	if _, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), path, &source.Head, time.Now(), fakeCoreSchemaUpgradeOps()); err != nil {
		t.Fatalf("the next start with room: %v", err)
	}
	if pending, err := Pending(path); err != nil || pending {
		t.Fatalf("the upgrade is still pending: %v, %v", pending, err)
	}
}

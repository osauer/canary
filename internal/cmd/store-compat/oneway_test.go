// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// upgradedStack is a stopped stack whose store went from schema 11 to 14. Its
// previous build is stood in for by previousBuild.
func upgradedStack(t *testing.T) upgradeLeft {
	t.Helper()
	root := t.TempDir()
	u := upgradeLeft{t: t, db: filepath.Join(root, "daemon.db"), dir: filepath.Join(root, "backups")}
	if err := os.Mkdir(u.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fixtureStore(t, u.db, 14, 9)
	for name, content := range map[string]string{
		"daemon.db.head": `{"version":1,"head":{"AuthorityEpoch":"fixture","HeadGeneration":9,"LastEventSeq":9,"SignerGeneration":1}}`,
		"daemon.db-wal":  "", "daemon.db-shm": "",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return u
}

func fixtureStore(t *testing.T, path string, schema, head int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf(`
		CREATE TABLE store_meta(singleton INTEGER, authority_epoch TEXT, head_generation INTEGER, last_event_seq INTEGER, signer_generation INTEGER);
		INSERT INTO store_meta VALUES(1, 'fixture', %d, %d, 1);
		CREATE TABLE state_documents(kind TEXT);
		PRAGMA user_version=%d`, head, head, schema)); err != nil {
		t.Fatal(err)
	}
}

// previousBuild starts on the store as a schema 11 daemon does: it refuses a
// newer schema, and a store whose head is older than the one recorded beside it.
func previousBuild(dbPath string) func(string) error {
	return func(string) error {
		db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
		if err != nil {
			return err
		}
		defer db.Close()
		var schema, head int
		if err := db.QueryRow(`PRAGMA user_version`).Scan(&schema); err != nil {
			return err
		}
		if schema > 11 {
			return fmt.Errorf("the daemon exited: future schema version %d exceeds supported 11", schema)
		}
		if err := db.QueryRow(`SELECT head_generation FROM store_meta WHERE (SELECT count(*) FROM state_documents) = 0`).Scan(&head); err != nil {
			return fmt.Errorf("the daemon exited: %w", err)
		}
		raw, err := os.ReadFile(dbPath + ".head")
		if err != nil {
			return err
		}
		var recorded struct {
			Head struct{ HeadGeneration int }
		}
		if err := json.Unmarshal(raw, &recorded); err != nil {
			return err
		}
		if head < recorded.Head.HeadGeneration {
			return errors.New("the daemon exited: write head is older than required")
		}
		return nil
	}
}

// A schema bump passes only on the way back that exists: the previous build
// must run on the backup the upgrade took. What the migrations in between
// remove is said in the same line, and an upgrade that removed rows nobody
// declared fails.
func TestAOneWayUpgradeProvesItsWayBack(t *testing.T) {
	declared := []corestore.RowRemoval{{Version: 12, Removes: "repeated results", DeletesBackup: true}, {Version: 14, Removes: "unchanged answers", DeletesBackup: true}}
	for _, tc := range []struct {
		name     string
		left     func(upgradeLeft)
		removals []corestore.RowRemoval
		wants    string
		fails    string
	}{
		{
			name:  "the previous build serves on the backup",
			left:  func(u upgradeLeft) { fixtureStore(t, u.path(".db"), 11, 4) },
			wants: "no in-place rollback; v1 serves on the upgrade's backup; removed: nothing",
		},
		{
			name:     "a migration removes rows this store did not hold",
			left:     func(u upgradeLeft) { fixtureStore(t, u.path(".db"), 11, 4) },
			removals: declared,
			wants:    "no in-place rollback; v1 serves on the upgrade's backup of a store that held no such rows; removed: repeated results; unchanged answers",
		},
		{
			name: "the previous build cannot start on the backup",
			left: func(u upgradeLeft) {
				fixtureStore(t, u.path(".db"), 11, 4)
				db, err := sql.Open("sqlite", u.path(".db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err := db.Exec(`DROP TABLE state_documents`); err != nil {
					t.Fatal(err)
				}
			},
			fails: "v1 does not run on the backup that the upgrade from schema v11 to v14 took, so users would have no way back",
		},
		{
			name:  "the backup is no store",
			left:  func(u upgradeLeft) { u.store(".db", 11) },
			fails: "users would have no way back",
		},
		{
			name:  "the upgrade left no backup",
			left:  func(upgradeLeft) {},
			fails: "users would have no way back",
		},
		{
			name:     "the upgrade removed rows",
			left:     func(u upgradeLeft) { u.store(".target.db", 14); u.receipt(11, 14) },
			removals: declared,
			wants:    "removed: repeated results; unchanged answers",
		},
		{
			name:  "the upgrade removed rows nobody declared",
			left:  func(u upgradeLeft) { u.store(".target.db", 14); u.receipt(11, 14) },
			fails: "no migration in between declares a removal",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := upgradedStack(t)
			tc.left(u)
			got, err := verifyOneWaySchemaUpgrade(previousBuild(u.db), u.db, "v1", "v2", 11, 14, tc.removals)
			t.Logf("said %q, error %v", got, err)
			if tc.fails != "" {
				if err == nil || !strings.Contains(err.Error(), tc.fails) {
					t.Fatalf("passed with %q, error %v; want an error with %q", got, err, tc.fails)
				}
				return
			}
			if err != nil || !strings.Contains(got, tc.wants) {
				t.Fatalf("got %q, %v; want %q", got, err, tc.wants)
			}
		})
	}
}

// The way back is no excuse for a previous build that misreads the new store.
func TestAOneWayUpgradeNeedsACleanRefusal(t *testing.T) {
	for name, start := range map[string]func(string) error{
		"it opened the store":      func(string) error { return nil },
		"it failed on other terms": func(string) error { return errors.New("content mismatch") },
	} {
		t.Run(name, func(t *testing.T) {
			u := upgradedStack(t)
			fixtureStore(t, u.path(".db"), 11, 4)
			if got, err := verifyOneWaySchemaUpgrade(start, u.db, "v1", "v2", 11, 14, nil); err == nil {
				t.Fatalf("passed with %q", got)
			}
		})
	}
}

// The notice carries the real migrations' own words, and is silent for a bump
// that removes nothing.
func TestTheRemovalNoticeQuotesTheMigrations(t *testing.T) {
	removals, err := corestore.RowRemovals(11, 14)
	if err != nil {
		t.Fatal(err)
	}
	notice := removalNotice("v5.0.0", removals)
	t.Log("\n" + notice)
	for _, want := range []string{"schema v12: portfolio stress results", "schema v14: IBKR's unchanged answers", "no way back to them or to v5.0.0"} {
		if !strings.Contains(notice, want) {
			t.Errorf("the notice lacks %q", want)
		}
	}
	if removals, err = corestore.RowRemovals(12, 13); err != nil || removalNotice("v5.0.0", removals) != "" {
		t.Errorf("a bump that removes nothing says %q, %v", removalNotice("v5.0.0", removals), err)
	}
}

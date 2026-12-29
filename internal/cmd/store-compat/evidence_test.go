// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// upgradeLeft is a store's backups directory as an upgrade from schema 11 to 14
// leaves it, with the names the daemon gives its files.
type upgradeLeft struct {
	t   *testing.T
	db  string
	dir string
}

const leftID = "00112233445566778899aabb"

func (u upgradeLeft) path(end string) string {
	return filepath.Join(u.dir, "daemon.db-schema-v11-to-v14-"+leftID+end)
}

func (u upgradeLeft) store(end string, schema int) {
	u.t.Helper()
	db, err := sql.Open("sqlite", u.path(end))
	if err != nil {
		u.t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf(`CREATE TABLE kept(v); PRAGMA user_version=%d`, schema)); err != nil {
		u.t.Fatal(err)
	}
}

func (u upgradeLeft) receipt(source, target int) {
	u.t.Helper()
	content, err := os.ReadFile(u.path(".target.db"))
	if err != nil && !os.IsNotExist(err) {
		u.t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"version":6,"upgrade_id":%q,"stored_repeat_prune":{"removed_event_rows":4},"source":{"schema_version":%d},"target":{"schema_version":%d,"sha256":"%x","bytes":%d}}`,
		leftID, source, target, sha256.Sum256(content), len(content))
	if err := os.WriteFile(u.path(".maintenance.json"), []byte(raw), 0o600); err != nil {
		u.t.Fatal(err)
	}
}

// An upgrade that removed rows must leave its receipt and the copy the receipt
// names, one that removed none the old store's backup, and neither passes with
// the other's files or with half of its own.
func TestUpgradeEvidenceIsTheOneItsReceiptAsksFor(t *testing.T) {
	for _, tc := range []struct {
		name  string
		left  func(upgradeLeft)
		wants string // what the check reports when it passes
		fails string // part of the error when it does not
	}{
		{name: "nothing removed", left: func(u upgradeLeft) { u.store(".db", 11) }, wants: "the pre-upgrade backup"},
		{name: "rows removed", left: func(u upgradeLeft) { u.store(".target.db", 14); u.receipt(11, 14) }, wants: "a checked copy of the upgraded store"},
		{name: "nothing left", left: func(upgradeLeft) {}, fails: "found 0"},
		{name: "a backup already upgraded", left: func(u upgradeLeft) { u.store(".db", 14) }, fails: "is at schema v14, want v11"},
		{name: "a copy without a receipt", left: func(u upgradeLeft) { u.store(".target.db", 14) }, fails: "without a receipt"},
		{name: "a copy beside the backup without a receipt", left: func(u upgradeLeft) { u.store(".target.db", 14); u.store(".db", 11) }, fails: "without a receipt"},
		{name: "a receipt without its copy", left: func(u upgradeLeft) { u.receipt(11, 14) }, fails: "is not there alone"},
		{name: "a receipt with the backup only", left: func(u upgradeLeft) { u.receipt(11, 14); u.store(".db", 11) }, fails: "still there"},
		{name: "a backup that was not retired", left: func(u upgradeLeft) { u.store(".target.db", 14); u.receipt(11, 14); u.store(".db", 11) }, fails: "still there"},
		{name: "a copy at the old schema", left: func(u upgradeLeft) { u.store(".target.db", 11); u.receipt(11, 14) }, fails: "is at schema v11, want v14"},
		{name: "a copy its receipt does not name", left: func(u upgradeLeft) { u.receipt(11, 14); u.store(".target.db", 14) }, fails: "not the one its receipt names"},
		{name: "a receipt for another upgrade", left: func(u upgradeLeft) { u.store(".target.db", 14); u.receipt(9, 14) }, fails: "from v9 to v14"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			u := upgradeLeft{t: t, db: filepath.Join(root, "daemon.db"), dir: filepath.Join(root, "backups")}
			if err := os.Mkdir(u.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			tc.left(u)
			got, err := verifyUpgradeEvidence(u.db, 11, 14)
			if tc.fails != "" {
				if err == nil || !strings.Contains(err.Error(), tc.fails) {
					t.Fatalf("passed with %+v, err %v; want an error with %q", got, err, tc.fails)
				}
				return
			}
			if err != nil || !strings.HasPrefix(got.left, tc.wants) || (got.backup != "") != (tc.name == "nothing removed") {
				t.Fatalf("got %+v, %v; want %q", got, err, tc.wants)
			}
		})
	}
}

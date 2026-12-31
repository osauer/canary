// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"slices"
	"strings"
	"testing"
)

// A migration cannot take rows away unnoticed: however the statement is
// written, the plan is refused, and with it every start and upgrade, until the
// migration says what it removes.
func TestAMigrationThatRemovesRowsMustSayWhat(t *testing.T) {
	t.Parallel()
	plan := func(statement string, approval *destructiveApproval) []migration {
		return append(currentMigrationPlan(), migration{
			version: len(migrations) + 1, name: "fixture", statements: []string{statement}, destructive: approval,
		})
	}
	for _, statement := range []string{
		`DELETE FROM observations`,
		"\n  delete from observations WHERE kind = 'x'",
		"-- tidy up\nDELETE FROM observations",
		`/* tidy up */ DELETE FROM observations`,
		`WITH old AS (SELECT 1 AS id) DELETE FROM observations WHERE observation_id IN (SELECT id FROM old)`,
		`REPLACE INTO state_documents SELECT * FROM state_documents`,
		`INSERT OR REPLACE INTO state_documents SELECT * FROM state_documents`,
		`DROP TABLE observations`,
		`ALTER TABLE observations DROP COLUMN kind`,
		`ALTER TABLE observations DROP kind`,
	} {
		t.Run(statement, func(t *testing.T) {
			if err := validateMigrationPlan(plan(statement, nil)); err == nil {
				t.Fatal("a plan that removes rows without any approval is valid")
			}
			approval := &destructiveApproval{reason: "fixture", statements: []string{statement}}
			if err := validateMigrationPlan(plan(statement, approval)); err == nil || !strings.Contains(err.Error(), "does not say what") {
				t.Fatalf("an approval that does not say what leaves gave %v", err)
			}
			approval.removes = "old fixture rows"
			if err := validateMigrationPlan(plan(statement, approval)); err != nil {
				t.Fatalf("a declared removal is refused: %v", err)
			}
			got, err := rowRemovals(plan(statement, approval), len(migrations), len(migrations)+1)
			if err != nil || len(got) != 1 || got[0].Removes != "old fixture rows" {
				t.Fatalf("the upgrade reports %+v, %v", got, err)
			}
		})
	}
}

// What removes nothing needs no declaration and may not carry one, or the
// declaration would stop meaning anything.
func TestAMigrationThatRemovesNothingDeclaresNothing(t *testing.T) {
	t.Parallel()
	for statement, destructive := range map[string]bool{
		`CREATE TABLE fixture (note TEXT DEFAULT 'DELETE FROM x; DROP TABLE y')`:             false,
		`CREATE TRIGGER fixture BEFORE DELETE ON observations BEGIN SELECT 1; SELECT 2; END`: false,
		`UPDATE observations SET kind = replace(kind, 'a', 'b')`:                             false,
		`DROP INDEX fixture`:   true,
		`DROP TRIGGER fixture`: true,
	} {
		if got := isDestructiveStatement(statement); got != destructive {
			t.Errorf("%s: destructive %v, want %v", statement, got, destructive)
		}
		m := migration{version: 1, name: "fixture", statements: []string{statement}}
		if destructive {
			m.destructive = &destructiveApproval{reason: "fixture", statements: m.statements}
		}
		if err := validateMigrationPlan([]migration{m}); err != nil {
			t.Errorf("%s: %v", statement, err)
		}
		if destructive {
			m.destructive.removes = "nothing, really"
			if err := validateMigrationPlan([]migration{m}); err == nil {
				t.Errorf("%s: a removal is declared where nothing leaves", statement)
			}
		}
	}
}

func TestAMigrationStatementIsOneStatement(t *testing.T) {
	t.Parallel()
	for _, statement := range []string{
		`CREATE TABLE fixture (id INTEGER); DELETE FROM observations`,
		`CREATE TRIGGER fixture BEFORE UPDATE ON observations BEGIN SELECT 1; END; DELETE FROM observations`,
	} {
		m := migration{version: 1, name: "fixture", statements: []string{statement}}
		if err := validateMigrationPlan([]migration{m}); err == nil || !strings.Contains(err.Error(), "more than one statement") {
			t.Fatalf("a delete behind another statement gave %v", err)
		}
	}
}

func TestRowRemovalsOfTheReleasedMigrations(t *testing.T) {
	t.Parallel()
	removals, err := RowRemovals(1, len(migrations))
	if err != nil {
		t.Fatal(err)
	}
	var versions []int
	for _, removal := range removals {
		versions = append(versions, removal.Version)
		t.Logf("v%d: %s", removal.Version, removal.Removes)
		if !removal.DeletesBackup {
			t.Errorf("v%d deletes the old backup and does not say so", removal.Version)
		}
	}
	if want := []int{4, 5, 6, 9, 12, 14}; !slices.Equal(versions, want) {
		t.Fatalf("versions %v remove rows, want %v", versions, want)
	}
	// The bump that only adds an index, and versions this build does not know.
	if removals, err := RowRemovals(12, 13); err != nil || len(removals) != 0 {
		t.Fatalf("v12 to v13 removes %v, %v; want nothing", removals, err)
	}
	if _, err := RowRemovals(len(migrations), len(migrations)+1); err == nil {
		t.Fatal("a schema this build does not know has an answer")
	}
}

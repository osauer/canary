// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"fmt"
	"slices"
	"strings"
)

// RowRemoval is what one migration removes from a store, as the migration
// declares it.
type RowRemoval struct {
	Version int
	// Removes names what leaves, in words a changelog can quote.
	Removes string
	// DeletesBackup says that an upgrade which found such rows also deletes the
	// old store's backup, so that nobody can go back to them.
	DeletesBackup bool
}

// RowRemovals lists what an upgrade from one schema version to a later one
// removes. A migration that is released never changes, so this build answers
// for every version it knows, whichever build runs the upgrade.
func RowRemovals(from, to int) ([]RowRemoval, error) {
	return rowRemovals(currentMigrationPlan(), from, to)
}

func rowRemovals(plan []migration, from, to int) ([]RowRemoval, error) {
	if err := validateMigrationPlan(plan); err != nil {
		return nil, err
	}
	if from < 1 || to < from || to > len(plan) {
		return nil, fmt.Errorf("corestore: this build knows schema v1 to v%d and cannot say what an upgrade from v%d to v%d removes", len(plan), from, to)
	}
	var removals []RowRemoval
	for _, m := range plan[from:to] {
		if m.destructive != nil && m.destructive.removes != "" {
			removals = append(removals, RowRemoval{
				Version:       m.version,
				Removes:       m.destructive.removes,
				DeletesBackup: m.maintenance != nil && m.maintenance.RetireSourceBackup,
			})
		}
	}
	return removals, nil
}

// statementEffect is what the guard on migrations reads off one statement.
type statementEffect int

const (
	effectAdds        statementEffect = iota // creates, inserts, relabels
	effectDestructive                        // drops a guard, an index or a view, or compacts
	effectRemovesRows                        // deletes rows, a column or a table
)

// migrationStatementEffect reads the statement's own words, so a delete is
// seen behind a comment, a WITH clause or an INSERT OR REPLACE. It refuses text
// that holds a second statement, which would run unread. A CREATE only defines:
// what a trigger's body does is not run by the migration itself.
func migrationStatementEffect(stmt string) (statementEffect, error) {
	words, err := sqlWords(stmt)
	if err != nil {
		return effectRemovesRows, err
	}
	if len(words) == 0 {
		return effectAdds, nil
	}
	defines := words[0] == "CREATE"
	// Semicolons belong inside a trigger's body, up to its END.
	body := 0
	if defines && slices.Contains(words[:min(3, len(words))], "TRIGGER") {
		body = max(0, slices.Index(words, "END"))
	}
	if end := slices.Index(words[body:], ";"); end >= 0 && end != len(words[body:])-1 {
		return effectRemovesRows, errorsf("a migration statement holds more than one statement")
	}
	if defines {
		return effectAdds, nil
	}
	effect := effectAdds
	if words[0] == "VACUUM" {
		effect = effectDestructive
	}
	for i, word := range words {
		switch word {
		case "DELETE", "REPLACE":
			return effectRemovesRows, nil
		case "DROP":
			if i+1 == len(words) || !strings.Contains(" TRIGGER INDEX VIEW ", " "+words[i+1]+" ") {
				return effectRemovesRows, nil
			}
			effect = effectDestructive
		}
	}
	return effect, nil
}

func isDestructiveStatement(stmt string) bool {
	effect, _ := migrationStatementEffect(stmt)
	return effect != effectAdds
}

// sqlWords returns a statement's bare words in upper case and its semicolons,
// without comments, quoted text and function names: replace(x, y, z) changes a
// text, REPLACE INTO removes a row.
func sqlWords(stmt string) ([]string, error) {
	var words []string
	for i := 0; i < len(stmt); {
		rest := stmt[i:]
		c := stmt[i]
		switch {
		case strings.HasPrefix(rest, "--"):
			line, _, _ := strings.Cut(rest, "\n")
			i += len(line)
		case strings.HasPrefix(rest, "/*"):
			comment, _, _ := strings.Cut(rest[2:], "*/")
			i += min(len(rest), len(comment)+4)
		case strings.ContainsRune("'\"`[", rune(c)):
			end := c
			if c == '[' {
				end = ']'
			}
			// A doubled quote ends one quoted text and starts the next.
			n := strings.IndexByte(rest[1:], end)
			if n < 0 {
				return nil, errorsf("a migration statement holds an unterminated quote")
			}
			i += n + 2
		case c == ';':
			words = append(words, ";")
			i++
		case isSQLWordByte(c):
			n := 1
			for n < len(rest) && isSQLWordByte(rest[n]) {
				n++
			}
			i += n
			if !strings.HasPrefix(strings.TrimLeft(rest[n:], " \t\r\n"), "(") {
				words = append(words, strings.ToUpper(rest[:n]))
			}
		default:
			i++
		}
	}
	return words, nil
}

func isSQLWordByte(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

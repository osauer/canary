// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/flexstmt"
)

const statementsDir = "statements"

// Dir is the directory the reports are kept in.
func Dir() (string, error) {
	return stateio.DefaultTradingStatePath(statementsDir)
}

// findReport returns the retained file of the selection that holds exactly raw.
func findReport(dir string, raw []byte, selection Selection) (string, bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".xml") {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return "", false, fmt.Errorf("retained report is a symlink")
		}
		included, err := selection.Includes(entry.Name())
		if err != nil {
			return "", false, err
		}
		if !included {
			continue
		}
		// A report of another length cannot be this one; reading it whole
		// only to compare cost the size of the store on every fetch.
		if info, err := entry.Info(); err != nil {
			return "", false, err
		} else if info.Size() != int64(len(raw)) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return "", false, err
		}
		if bytes.Equal(data, raw) {
			return path, true, nil
		}
	}
	return "", false, nil
}

// hasReportSince reports whether a readable report was retained at or after at.
func hasReportSince(ctx context.Context, at time.Time) bool {
	if at.IsZero() {
		return false
	}
	dir, err := Dir()
	if err != nil {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".xml") || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.ModTime().Before(at.Add(-time.Second)) {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if statements, err := flexstmt.ParseContext(ctx, data); err == nil && len(statements) > 0 {
			return true
		}
	}
	return false
}

// Latest is the last day statements cover and when the newest was generated,
// from what Cache.Load returned; valid is false on any problem.
func Latest(statements []flexstmt.Statement, problems []string, err error) (coverage, generated time.Time, valid bool) {
	if err != nil || len(problems) > 0 || len(statements) == 0 {
		return time.Time{}, time.Time{}, false
	}
	for _, statement := range statements {
		if statement.ToDate.After(coverage) {
			coverage = statement.ToDate
		}
		if statement.WhenGenerated.After(generated) {
			generated = statement.WhenGenerated
		}
	}
	coverage, generated = coverage.UTC(), generated.UTC()
	return coverage, generated, !coverage.IsZero() && !generated.IsZero()
}

func loadStatements(ctx context.Context, checkpoint func(string) error, selection Selection, prepare func([]string), read func(context.Context, string) ([]flexstmt.Statement, error)) ([]flexstmt.Statement, []string, error) {
	check := func(stage string) error {
		if checkpoint != nil {
			return checkpoint(stage)
		}
		return ctx.Err()
	}
	if err := check("retained_statements_start"); err != nil {
		return nil, nil, err
	}
	dir, err := Dir()
	if err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			if prepare != nil {
				prepare(nil)
			}
			return nil, nil, nil
		}
		return nil, nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if err := check("retained_statements_entries"); err != nil {
			return nil, nil, err
		}
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".xml") {
			continue
		}
		if e.Type()&os.ModeSymlink != 0 {
			return nil, nil, fmt.Errorf("retained statement %q is not a regular non-symlink file", e.Name())
		}
		included, err := selection.Includes(e.Name())
		if err != nil {
			return nil, nil, err
		}
		if included {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names))) // timestamped names: newest first
	if prepare != nil {
		prepare(names)
	}
	var out []flexstmt.Statement
	var problems []string
	for _, name := range names {
		if err := check("retained_statement_file"); err != nil {
			return nil, nil, err
		}
		sts, err := read(ctx, filepath.Join(dir, name))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		out = append(out, sts...)
	}
	if err := check("retained_statements_complete"); err != nil {
		return nil, nil, err
	}
	return out, problems, nil
}

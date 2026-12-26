// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// refreshStatementProjection brings the store's view of the statements up to
// the retained files (flexstatements.Cache.Refresh).
func (s *Server) refreshStatementProjection(ctx context.Context) error {
	if s == nil || s.coreStore == nil {
		return fmt.Errorf("statement SQLite authority is unavailable")
	}
	before := s.flex.retainedFlex.SetAside()
	if err := s.flex.retainedFlex.Refresh(ctx, s.coreStore, s.flexEvidenceSelection(), s.statementProjectionNow); err != nil {
		return err
	}
	for _, name := range s.flex.retainedFlex.SetAside() {
		if !slices.Contains(before, name) {
			s.warnf("statements: saved report %s cannot be read and is left out", name)
		}
	}
	return nil
}

// statementsSubsystemHealth names the saved broker reports that cannot be
// read. The daemon runs without them, and every figure read from the
// statements may miss what they stated. Absent while all of them parse.
func (s *Server) statementsSubsystemHealth() (rpc.SubsystemHealth, bool) {
	setAside := s.flex.retainedFlex.SetAside()
	if len(setAside) == 0 {
		return rpc.SubsystemHealth{}, false
	}
	where := "the statements folder"
	if dir, err := flexstatements.Dir(); err == nil {
		where = dir
	}
	return rpc.SubsystemHealth{Name: "statements", Status: "degraded",
		Message: fmt.Sprintf("%d saved IBKR report(s) cannot be read and are left out, so reconciliation, reporting and Edge may be incomplete: %s. Restore the file from a backup, or move it out of %s.", len(setAside), strings.Join(setAside, ", "), where)}, true
}

func (s *Server) statementProjectionNow() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// sqliteStatementEquityDays is the SQLite replacement for history.db's
// statement-equity query. Until is exclusive; returned rows are newest first.
func (s *Server) sqliteStatementEquityDays(ctx context.Context, since, until time.Time, limit int) ([]rpc.EquityDayEntry, int, error) {
	if s == nil || s.coreStore == nil {
		return nil, 0, fmt.Errorf("statement SQLite authority is unavailable")
	}
	if limit <= 0 || limit > reconEquityMaxLimit {
		return nil, 0, fmt.Errorf("statement equity limit is invalid")
	}
	fromDay := since.UTC().Format("2006-01-02")
	toDay := until.UTC().Add(-time.Nanosecond).Format("2006-01-02")
	projectionScope := s.activeStatementProjectionScope()
	rows, err := s.coreStore.LoadStatementEquityDays(ctx, projectionScope, fromDay, toDay, flexstatements.MaxRows)
	if err != nil {
		return nil, 0, fmt.Errorf("load statement equity projection: %w", err)
	}
	if len(rows) == flexstatements.MaxRows {
		return nil, 0, fmt.Errorf("statement equity projection exceeds supported query size")
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Day != rows[j].Day {
			return rows[i].Day > rows[j].Day
		}
		return rows[i].AccountKey < rows[j].AccountKey
	})
	total := len(rows)
	if len(rows) > limit {
		rows = rows[:limit]
	}
	entries := make([]rpc.EquityDayEntry, 0, len(rows))
	for _, row := range rows {
		equity, err := strconv.ParseFloat(row.EquityBaseText, 64)
		if err != nil {
			return nil, 0, fmt.Errorf("decode statement equity for %s: %w", row.Day, err)
		}
		entries = append(entries, rpc.EquityDayEntry{
			Day: row.Day, AccountID: row.AccountKey, EquityBase: equity,
			SourceStmt: row.StatementFileKey, WhenGenerated: row.GeneratedAt,
		})
	}
	return entries, total, nil
}

// sqliteStatementsHealth keeps the existing RPC health shape during the
// authority migration: projected bytes versus the current retained XML set.
func (s *Server) sqliteStatementsHealth(ctx context.Context) (rpc.HistoryIndexHealth, error) {
	var health rpc.HistoryIndexHealth
	if s == nil || s.coreStore == nil {
		return health, fmt.Errorf("statement SQLite authority is unavailable")
	}
	selection := s.flexEvidenceSelection()
	files, err := s.coreStore.LoadStatementFiles(ctx, flexstatements.ScopeFor(selection))
	if err != nil {
		return health, fmt.Errorf("load statement projection health: %w", err)
	}
	for _, file := range files {
		health.IngestedBytes += file.SizeBytes
		if file.IngestedAt != nil && file.IngestedAt.After(health.LastIngestAt) {
			health.LastIngestAt = *file.IngestedAt
		}
	}
	dir, err := flexstatements.Dir()
	if err != nil {
		return health, err
	}
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return health, nil
		}
		return health, fmt.Errorf("inspect statement health directory: %w", err)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return health, fmt.Errorf("statement health path is not a regular directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return health, nil
		}
		return health, fmt.Errorf("read statement health sources: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".xml") {
			continue
		}
		included, err := selection.Includes(entry.Name())
		if err != nil {
			return health, err
		}
		if !included {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return health, fmt.Errorf("inspect statement health source %q: %w", entry.Name(), err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return health, fmt.Errorf("statement health source %q is not a regular non-symlink file", entry.Name())
		}
		health.JournalBytes += info.Size()
	}
	return health, nil
}

func (s *Server) configuredFlexQueryFingerprint() string {
	if s == nil || s.cfg == nil {
		return ""
	}
	return flexstatements.QueryFingerprint(s.cfg.Flex.QueryID)
}

// flexEvidenceSelection derives authority directly from the configured Query
// ID. Untagged pre-generation XML remains immutable broker evidence, but a
// configured query must refetch it under its opaque tag before it can certify
// Reporting, Recon, or Edge.
func (s *Server) flexEvidenceSelection() flexstatements.Selection {
	return flexstatements.Selection{ActiveQueryFingerprint: s.configuredFlexQueryFingerprint()}
}

func (s *Server) activeStatementProjectionScope() string {
	return flexstatements.ScopeFor(s.flexEvidenceSelection())
}

// loadActiveRetainedFlexStatementsContext returns the retained statements of
// the configured query (flexstatements.Cache.Load).
func (s *Server) loadActiveRetainedFlexStatementsContext(ctx context.Context, checkpoint func(string) error) ([]flexstmt.Statement, []string, error) {
	return s.flex.retainedFlex.Load(ctx, checkpoint, s.flexEvidenceSelection())
}

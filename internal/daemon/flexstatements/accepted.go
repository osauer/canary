// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/flexstmt"
)

// The accepted inventory could not be read, or the retained XML no longer
// matches it. Readers tell the second apart from other failures: the
// projection may still be catching up with a report another lane has just
// saved.
var (
	ErrInventoryUnavailable = errors.New("accepted_inventory_unavailable")
	ErrInventoryChanged     = errors.New("accepted_inventory_changed")
)

// AcceptedReports is the retained files of one selection whose bytes the
// store's projection has accepted. The cache stays locked until close, so a
// reader can check current again after it has read them.
type AcceptedReports struct {
	cache    *Cache
	core     *corestore.Store
	scope    string
	recorded []corestore.StatementFileRecord
	files    []reportFile
}

// AcceptedReport is one accepted file. AcceptedAt is the store's receipt,
// nil when it recorded none.
type AcceptedReport struct {
	Digest     [sha256.Size]byte
	AcceptedAt *time.Time
	Statements []flexstmt.Statement
}

// Accepted locks the cache and opens the files the projection of selection
// has accepted. A file that is new, changed or missing since then fails the
// whole read: neither uploaded files nor unaccepted disk bytes are evidence.
// The caller closes the result.
func (c *Cache) Accepted(ctx context.Context, core *corestore.Store, selection Selection) (*AcceptedReports, error) {
	a := &AcceptedReports{cache: c, core: core, scope: ScopeFor(selection)}
	var err error
	if a.recorded, err = core.LoadStatementFiles(ctx, a.scope); err != nil {
		return nil, ErrInventoryUnavailable
	}
	if err := c.lock(ctx); err != nil {
		return nil, err
	}
	a.files, err = c.readFiles(ctx, selection, time.Time{})
	if err != nil || !inventoryMatches(a.recorded, a.files) {
		a.Close()
		return nil, ErrInventoryChanged
	}
	return a, nil
}

func (a *AcceptedReports) Close() { <-a.cache.gate }

// Parse returns the accepted statements, newest file first.
func (a *AcceptedReports) Parse(ctx context.Context) ([]flexstmt.Statement, error) {
	return a.cache.parseLocked(ctx, a.files)
}

// Reports lists the files parse has read, each with its receipt.
func (a *AcceptedReports) Reports() []AcceptedReport {
	byName := map[string]corestore.StatementFileRecord{}
	for _, record := range a.recorded {
		byName[record.FileKey] = record
	}
	out := make([]AcceptedReport, 0, len(a.files))
	for _, file := range a.files {
		out = append(out, AcceptedReport{Digest: file.digest, AcceptedAt: byName[file.name].IngestedAt, Statements: file.statements})
	}
	return out
}

// Current reports whether the store still accepts exactly these files.
func (a *AcceptedReports) Current(ctx context.Context) bool {
	final, err := a.core.LoadStatementFiles(ctx, a.scope)
	return err == nil && inventoryMatches(final, a.files)
}

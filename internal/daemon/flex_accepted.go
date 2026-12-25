// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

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
	errFlexInventoryUnavailable = errors.New("accepted_inventory_unavailable")
	errFlexInventoryChanged     = errors.New("accepted_inventory_changed")
)

// acceptedFlexReports is the retained files of one selection whose bytes the
// store's projection has accepted. The cache stays locked until close, so a
// reader can check current again after it has read them.
type acceptedFlexReports struct {
	cache    *retainedFlexCache
	core     *corestore.Store
	scope    string
	recorded []corestore.StatementFileRecord
	files    []statementProjectionFile
}

// acceptedFlexReport is one accepted file. AcceptedAt is the store's receipt,
// nil when it recorded none.
type acceptedFlexReport struct {
	Digest     [sha256.Size]byte
	AcceptedAt *time.Time
	Statements []flexstmt.Statement
}

// accepted locks the cache and opens the files the projection of selection
// has accepted. A file that is new, changed or missing since then fails the
// whole read: neither uploaded files nor unaccepted disk bytes are evidence.
// The caller closes the result.
func (c *retainedFlexCache) accepted(ctx context.Context, core *corestore.Store, selection flexEvidenceSelection) (*acceptedFlexReports, error) {
	a := &acceptedFlexReports{cache: c, core: core, scope: statementProjectionScopeForSelection(selection)}
	var err error
	if a.recorded, err = core.LoadStatementFiles(ctx, a.scope); err != nil {
		return nil, errFlexInventoryUnavailable
	}
	if err := c.lock(ctx); err != nil {
		return nil, err
	}
	a.files, err = readStatementProjectionFiles(ctx, selection)
	if err != nil || !statementProjectionInventoryMatches(a.recorded, a.files) {
		a.close()
		return nil, errFlexInventoryChanged
	}
	return a, nil
}

func (a *acceptedFlexReports) close() { <-a.cache.gate }

// parse returns the accepted statements, newest file first.
func (a *acceptedFlexReports) parse(ctx context.Context) ([]flexstmt.Statement, error) {
	return a.cache.parseLocked(ctx, a.files)
}

// reports lists the files parse has read, each with its receipt.
func (a *acceptedFlexReports) reports() []acceptedFlexReport {
	byName := map[string]corestore.StatementFileRecord{}
	for _, record := range a.recorded {
		byName[record.FileKey] = record
	}
	out := make([]acceptedFlexReport, 0, len(a.files))
	for _, file := range a.files {
		out = append(out, acceptedFlexReport{Digest: file.digest, AcceptedAt: byName[file.name].IngestedAt, Statements: file.statements})
	}
	return out
}

// current reports whether the store still accepts exactly these files.
func (a *acceptedFlexReports) current(ctx context.Context) bool {
	final, err := a.core.LoadStatementFiles(ctx, a.scope)
	return err == nil && statementProjectionInventoryMatches(final, a.files)
}

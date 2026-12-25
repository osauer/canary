// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// acceptedFlexFixture retains one synthetic report and brings the store's
// view up to it.
func acceptedFlexFixture(t *testing.T) (*retainedFlexCache, *corestore.Store, string) {
	t.Helper()
	state := t.TempDir()
	if err := os.Chmod(state, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	core, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(state, "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	dir, err := flexStatementsDirPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "flex-a.xml")
	raw := `<FlexQueryResponse><FlexStatements><FlexStatement accountId="U1234567" fromDate="20260101" toDate="20260102" whenGenerated="20260103;120000"></FlexStatement></FlexStatements></FlexQueryResponse>`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cache := &retainedFlexCache{}
	if err := cache.refresh(t.Context(), core, flexEvidenceSelection{}, time.Now); err != nil {
		t.Fatal(err)
	}
	return cache, core, path
}

// Nothing else may read, parse or project the retained files between the
// opening check of an accepted read and its closing one.
func TestAcceptedReportsKeepEveryOtherReaderOutUntilClosed(t *testing.T) {
	cache, core, _ := acceptedFlexFixture(t)
	accepted, err := cache.accepted(t.Context(), core, flexEvidenceSelection{})
	if err != nil {
		t.Fatal(err)
	}
	if statements, err := accepted.parse(t.Context()); err != nil || len(statements) != 1 {
		t.Fatalf("statements=%d err=%v", len(statements), err)
	}
	if reports := accepted.reports(); len(reports) != 1 || reports[0].AcceptedAt == nil || len(reports[0].Statements) != 1 {
		t.Fatalf("reports=%+v", reports)
	}
	others := map[string]func(context.Context) error{
		"load": func(ctx context.Context) error {
			_, _, err := cache.load(ctx, nil, flexEvidenceSelection{})
			return err
		},
		"refresh": func(ctx context.Context) error {
			return cache.refresh(ctx, core, flexEvidenceSelection{}, time.Now)
		},
		"accepted": func(ctx context.Context) error {
			other, err := cache.accepted(ctx, core, flexEvidenceSelection{})
			if err == nil {
				other.close()
			}
			return err
		},
	}
	for name, read := range others {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		if err := read(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s ran beside an open accepted read: %v", name, err)
		}
		cancel()
	}
	if !accepted.current(t.Context()) {
		t.Fatal("the unchanged inventory is no longer accepted")
	}
	accepted.close()
	for name, read := range others {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		if err := read(ctx); err != nil {
			t.Errorf("%s after close: %v", name, err)
		}
		cancel()
	}
}

// A refused read leaves the cache open for the next one.
func TestRefusedAcceptedReadReleasesTheCache(t *testing.T) {
	cache, core, path := acceptedFlexFixture(t)
	if err := os.WriteFile(path, []byte("not the accepted bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for range 2 {
		if _, err := cache.accepted(ctx, core, flexEvidenceSelection{}); !errors.Is(err, errFlexInventoryChanged) {
			t.Fatalf("changed bytes: %v", err)
		}
	}
	if err := cache.lock(ctx); err != nil {
		t.Fatalf("the refused read kept the cache: %v", err)
	}
}

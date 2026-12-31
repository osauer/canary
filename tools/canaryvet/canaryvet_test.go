// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osauer/vetrules"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
)

func runFixture(t *testing.T, a *analysis.Analyzer, files map[string]string, pkgs ...string) {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	analysistest.Run(t, dir, a, pkgs...)
}

func TestCanaryLayersAndTypedRPC(t *testing.T) {
	runFixture(t, vetrules.Layers(canaryConfig, canaryLayers()), map[string]string{
		"src/canary.test/internal/risk/pure_bad.go": `package risk

import (
	"net/http" // want "pure package internal/risk must not import I/O or OS package"
	"os"       // want "pure package internal/risk must not import I/O or OS package"
)

var _ = http.MethodGet
var _ = os.Args

const Limit = 1
`,
		"src/canary.test/internal/stress/eval.go": `package stress

func ComputeStress() int { return 42 }
`,
		"src/canary.test/internal/cli/adapter_bad.go": `package cli

import (
	"database/sql" // want "adapter internal/cli must not import \"database/sql\"; state belongs to the daemon"

	"canary.test/internal/stress"
)

var _ *sql.DB

func BadAdapter() {
	_ = stress.ComputeStress() // want "internal/cli references stress.ComputeStress; readers must fetch"
}
`,
		"src/canary.test/internal/macrosource/input_bad.go": `package macrosource

import "canary.test/internal/risk" // want "input package internal/macrosource must not import \"internal/risk\""

var _ = risk.Limit
`,
		"src/canary.test/internal/mystery/mystery.go": `package mystery // want "unclassified package \"internal/mystery\"; declare its layer in tools/canaryvet/main.go"
`,
	},
		"canary.test/internal/risk",
		"canary.test/internal/stress",
		"canary.test/internal/cli",
		"canary.test/internal/macrosource",
		"canary.test/internal/mystery",
	)

	runFixture(t, TypedRPCSendsAnalyzer, map[string]string{
		"src/canary.test/internal/rpc/rpc.go": `package rpc

import "context"

const MethodAccountSummary = "account.summary"

type Client struct{}

func (c *Client) Call(ctx context.Context, method string, req, out any) error { return nil }
`,
		"src/canary.test/internal/cli/rpc_bad.go": `package cli

import (
	"context"

	"canary.test/internal/rpc"
)

func BadCalls(ctx context.Context, c *rpc.Client) {
	_ = c.Call(ctx, rpc.MethodAccountSummary, nil, nil) // want "sends rpc.MethodAccountSummary directly; use rpc.Call"
	_ = c.Call(ctx, "account.summary", nil, nil) // want "sends RPC method \"account.summary\" by raw string"
}
`,
	},
		"canary.test/internal/rpc",
		"canary.test/internal/cli",
	)
}

// A stored document is written through the save function. Only the listed
// files still make the raw call, through the store or an interface of it.
func TestARawSaveIsRefused(t *testing.T) {
	runFixture(t, vetrules.Layers(canaryConfig, canaryLayers()), map[string]string{
		"src/canary.test/internal/daemon/corestore/state.go": `package corestore

type Store struct{}

func (s *Store) CompareAndSwapStateDocument(doc string) error { return nil }

func (s *Store) CompareAndSwapStateDocumentWithEvents(doc string, events []string) error { return nil }

func (s *Store) SaveStateDocument(doc string) error { return s.CompareAndSwapStateDocument(doc) }
`,
		"src/canary.test/internal/daemon/newpart/store.go": `package newpart

import "canary.test/internal/daemon/corestore"

type states interface {
	CompareAndSwapStateDocument(doc string) error
}

func Good(s *corestore.Store) error { return s.SaveStateDocument("{}") }

func Raw(s *corestore.Store) error {
	return s.CompareAndSwapStateDocument("{}") // want "internal/daemon/newpart references method CompareAndSwapStateDocument; it writes whether or not anything changed; call corestore.Store.SaveStateDocument"
}

func ThroughAnInterface(s states) error {
	return s.CompareAndSwapStateDocument("{}") // want "call corestore.Store.SaveStateDocument"
}

func Passed(s *corestore.Store) func(string) error {
	return s.CompareAndSwapStateDocument // want "call corestore.Store.SaveStateDocument"
}

func WithEvents(s *corestore.Store) error {
	return s.CompareAndSwapStateDocumentWithEvents("{}", nil) // want "for an event or observation that must land with the document"
}
`,
		"src/canary.test/internal/daemon/newpart/store_test.go": `package newpart

import "canary.test/internal/daemon/corestore"

func plant(s *corestore.Store) error { return s.CompareAndSwapStateDocument("{}") }
`,
		"src/canary.test/internal/daemon/watchlist.go": `package daemon

import "canary.test/internal/daemon/corestore"

func listed(s *corestore.Store) error { return s.CompareAndSwapStateDocument("{}") }
`,
	},
		"canary.test/internal/daemon/corestore",
		"canary.test/internal/daemon/newpart",
		"canary.test/internal/daemon",
	)
}

func TestCanaryBoundVetrules(t *testing.T) {
	runFixture(t, vetrules.CheckLocks(canaryConfig, "internal/daemon/"), map[string]string{
		"src/canary.test/internal/daemon/autopart/store.go": `package autopart

import "sync"

type Store struct {
	mu    sync.RWMutex
	count int
}

func (s *Store) Inc() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count++
}

func (s *Store) BadRead() int {
	return s.count // want "reading field count without holding mu"
}
`,
	}, "canary.test/internal/daemon/autopart")

	runFixture(t, vetrules.NoAmbientClock(canaryConfig, canaryClockRules()), map[string]string{
		"src/canary.test/internal/risk/clock.go": `package risk

import "time"

func BadClock() time.Time {
	return time.Now() // want "ambient wall-clock read time.Now in internal/risk"
}
`,
		"src/canary.test/internal/daemon/cleanpart/clock.go": `package cleanpart

import "time"

func Elapsed(t time.Time) time.Duration {
	return time.Since(t) // want "ambient wall-clock read time.Since in internal/daemon/cleanpart"
}
`,
	},
		"canary.test/internal/risk",
		"canary.test/internal/daemon/cleanpart",
	)

	runFixture(t, vetrules.NoJunkDrawer(canaryConfig), map[string]string{
		"src/canary.test/internal/daemon/part/utils.go": `package part // want "catch-all file name \"utils.go\""
`,
	}, "canary.test/internal/daemon/part")

	runFixture(t, vetrules.NoContextTODO(canaryConfig), map[string]string{
		"src/canary.test/internal/cli/safety.go": `package cli

import "context"

func Todo() {
	_ = context.TODO() // want "context.TODO in shipped code"
}
`,
	}, "canary.test/internal/cli")
}

func TestTransactionsAreListedOnRequest(t *testing.T) {
	listTransactions = true
	t.Cleanup(func() { listTransactions = false })
	runFixture(t, DomainSafetyAnalyzer, map[string]string{
		"src/canary.test/internal/cli/tx.go": `package cli

import (
	"context"
	"database/sql"
)

type unit struct{ tx *sql.Tx }

func Leaks(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil) // want "SQL transaction tx is never rolled back"
	if err != nil {
		return err
	}
	if err := fill(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func Discards(db *sql.DB) {
	_, _ = db.Begin() // want "started and thrown away"
}

func Defers(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return tx.Commit()
}

func Returns(db *sql.DB) (*sql.Tx, error) {
	tx, err := db.Begin()
	return tx, err
}

func Stores(db *sql.DB) (*unit, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	return &unit{tx: tx}, nil
}

func (u *unit) Opens(db *sql.DB) (err error) {
	u.tx, err = db.Begin()
	return err
}

func HandsOn(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	return finish(tx, nil)
}

func fill(tx *sql.Tx) error { return nil }

func finish(tx *sql.Tx, err error) error {
	if err != nil {
		return tx.Rollback()
	}
	return tx.Commit()
}
`,
	}, "canary.test/internal/cli")
}

// Allowlists stay locked to existing files and shape-debt.txt so retired debt
// cannot silently re-enter through stale entries.
func TestAllowlistsMatchCurrentDebt(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	debtPath := filepath.Join(repoRoot, "internal", "daemon", "testdata", "shape-debt.txt")
	raw, err := os.ReadFile(debtPath)
	if err != nil {
		t.Fatalf("read shape-debt.txt: %v", err)
	}
	shapeClockFiles, shapeSaveFiles := map[string]bool{}, map[string]bool{}
	section := ""
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			continue
		}
		in := section
		if section == "accepted" {
			in, line, _ = strings.Cut(line, ": ")
		}
		file, _, _ := strings.Cut(line, " ")
		switch {
		case section == "clock" && strings.Contains(file, "/"):
			shapeClockFiles[file] = true
		case in == "save":
			shapeSaveFiles[file] = true
		}
	}
	if !maps.Equal(legacyRawSaveFiles, shapeSaveFiles) {
		for f := range legacyRawSaveFiles {
			if !shapeSaveFiles[f] {
				t.Errorf("legacyRawSaveFiles contains %q, which is no longer in shape-debt.txt [save]", f)
			}
		}
		for f := range shapeSaveFiles {
			if !legacyRawSaveFiles[f] {
				t.Errorf("shape-debt.txt [save] contains %q missing from legacyRawSaveFiles", f)
			}
		}
	}
	if !maps.Equal(legacyDaemonPartClockFiles, shapeClockFiles) {
		for f := range legacyDaemonPartClockFiles {
			if !shapeClockFiles[f] {
				t.Errorf("legacyDaemonPartClockFiles contains %q, which is no longer in shape-debt.txt [clock]", f)
			}
		}
		for f := range shapeClockFiles {
			if !legacyDaemonPartClockFiles[f] {
				t.Errorf("shape-debt.txt [clock] contains daemon part file %q missing from legacyDaemonPartClockFiles", f)
			}
		}
	}
	for file := range legacyDaemonPartClockFiles {
		if _, err := os.Stat(filepath.Join(repoRoot, "internal", "daemon", filepath.FromSlash(file))); err != nil {
			t.Errorf("legacyDaemonPartClockFiles: %v", err)
		}
	}
	for file, capCount := range legacyPureCoreClockCaps {
		if capCount <= 0 {
			t.Errorf("legacyPureCoreClockCaps[%q] = %d, want > 0", file, capCount)
		}
		if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(file))); err != nil {
			t.Errorf("legacyPureCoreClockCaps: %v", err)
		}
	}
	for pkg := range nonRacePackages {
		if info, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(pkg))); err != nil || !info.IsDir() {
			t.Errorf("non_race_packages.txt contains missing package %q", pkg)
		}
	}
	for file, capCount := range testSleepCaps {
		if capCount <= 0 {
			t.Errorf("test_sleep_debt.txt[%q] = %d, want > 0", file, capCount)
		}
		if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(file))); err != nil {
			t.Errorf("test_sleep_debt.txt contains missing file %q: %v", file, err)
		}
	}
}

func TestRaceCoverageAndTestQuality(t *testing.T) {
	runFixture(t, RaceCoverageAnalyzer, map[string]string{
		"src/canary.test/internal/risk/bad_conc.go": `package risk

import "sync" // want "package internal/risk is tested without -race .* imports \"sync\""

var mu sync.Mutex

func Spawn() {
	go func() { mu.Lock(); mu.Unlock() }() // want "package internal/risk is tested without -race .* starts a goroutine"
}
`,
	}, "canary.test/internal/risk")

	runFixture(t, TestQualityAnalyzer, map[string]string{
		"src/canary.test/internal/risk/quality_test.go": `package risk

import (
	"os"
	"testing"
	"time"
)

func TestHollow(t *testing.T) { // want "TestHollow has no assertions or failure paths"
	_ = 1 + 1
}

func TestUnconditionalSkip(t *testing.T) {
	t.Skip("flaky") // want "unconditional Skip disables this test"
}

func TestGuardedSkipOK(t *testing.T) {
	if os.Getenv("RUN_OPTIONAL") == "" {
		t.Skip("optional")
	}
	if 1 != 1 {
		t.Fatal("impossible")
	}
}

func TestSleepRegression(t *testing.T) {
	time.Sleep(time.Millisecond) // want "wall-clock time.Sleep in internal/risk/quality_test.go"
	if 1 != 1 {
		t.Fatal("impossible")
	}
}

func TestNolintEscape(t *testing.T) {
	//nolint:errcheck // want "test disables checks via \"nolint:errcheck\""
	if 1 != 1 {
		t.Fatal("impossible")
	}
}
`,
	}, "canary.test/internal/risk")
}

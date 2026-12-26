// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
)

func writeFixture(t *testing.T, files map[string]string) string {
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
	return dir
}

func runFixture(t *testing.T, a *analysis.Analyzer, files map[string]string, pkgs ...string) {
	t.Helper()
	dir := writeFixture(t, files)
	analysistest.Run(t, dir, a, pkgs...)
}

func TestArchLayerAnalyzer(t *testing.T) {
	runFixture(t, ArchLayerAnalyzer, map[string]string{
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
		"src/canary.test/internal/rpc/rpc.go": `package rpc

import "context"

const MethodAccountSummary = "account.summary"

type Client struct{}

func (c *Client) Call(ctx context.Context, method string, req, out any) error { return nil }
`,
		"src/canary.test/internal/cli/adapter_bad.go": `package cli

import (
	"context"
	"database/sql" // want "adapter internal/cli must not open SQL databases directly"

	"canary.test/internal/rpc"
	"canary.test/internal/stress"
)

var _ *sql.DB

func BadAdapter(ctx context.Context, c *rpc.Client) {
	_ = stress.ComputeStress() // want "internal/cli calls stress.ComputeStress; readers must fetch"
	_ = c.Call(ctx, rpc.MethodAccountSummary, nil, nil) // want "sends rpc.MethodAccountSummary directly; use rpc.Call"
	_ = c.Call(ctx, "account.summary", nil, nil) // want "sends RPC method \"account.summary\" by raw string"
}
`,
		"src/canary.test/internal/macrosource/input_bad.go": `package macrosource

import "canary.test/internal/risk" // want "input package internal/macrosource must not decide policy or import \"internal/risk\""

var _ = risk.Limit
`,
		"src/canary.test/internal/mystery/mystery.go": `package mystery // want "unclassified internal package \"internal/mystery\""
`,
	},
		"canary.test/internal/risk",
		"canary.test/internal/stress",
		"canary.test/internal/rpc",
		"canary.test/internal/cli",
		"canary.test/internal/macrosource",
		"canary.test/internal/mystery",
	)
}

func TestCheckLocksAnalyzer(t *testing.T) {
	runFixture(t, CheckLocksAnalyzer, map[string]string{
		"src/canary.test/internal/daemon/autopart/store.go": `package autopart

import (
	"sync"
	"sync/atomic"
)

// Store has zero +checklocks comments: mutable fields and helper preconditions
// are inferred automatically from its post-construction write set.
type Store struct {
	mu    sync.RWMutex
	name  string
	count int
	ready uint32
}

func NewStore(name string) *Store {
	return &Store{name: name, count: 1}
}

func NewStoreWithCount(name string, n int) *Store {
	s := NewStore(name)
	s.count = n
	return s
}

func (s *Store) SetName(name string) {
	s.name = name
}

func (s *Store) Name() string {
	return s.name
}

func (s *Store) MarkReady() {
	atomic.StoreUint32(&s.ready, 1)
}

func (s *Store) Ready() bool {
	return atomic.LoadUint32(&s.ready) == 1
}

func (s *Store) Inc() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpLocked()
}

func (s *Store) bumpLocked() {
	s.count++
}

func (s *Store) ExportedStepLocked() { // want ExportedStepLocked:"checklocks:mu"
	s.count++
}

func (s *Store) GoodRead() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out int
	withSyncCallback(func() {
		out = s.count
	})
	return out
}

func withSyncCallback(fn func()) {
	if fn != nil {
		fn()
	}
}

func (s *Store) BadUnlockedRead() int {
	return s.count // want "reading field count without holding mu"
}

func (s *Store) BadWriteUnderRLock() {
	s.mu.RLock()
	defer s.mu.RUnlock()
	s.count = 2 // want "mutating field count \\(guarded by mu\\) requires exclusive Lock, but only RLock is held"
}

func (s *Store) BadBranchUnlock(cond bool) int {
	s.mu.RLock()
	if cond {
		s.mu.RUnlock()
	}
	return s.count // want "reading field count without holding mu"
}

func (s *Store) BadHelperCall() {
	s.bumpLocked() // want "calling bumpLocked without holding mu"
}

func (s *Store) BadGoroutineCapture() {
	s.mu.RLock()
	defer s.mu.RUnlock()
	go func() {
		_ = s.count // want "reading field count without holding mu"
	}()
}
`,
		"src/canary.test/internal/daemon/callerpart/caller.go": `package callerpart

import "canary.test/internal/daemon/autopart"

func BadCrossPkgLockedCall(s *autopart.Store) {
	s.ExportedStepLocked() // want "calling ExportedStepLocked without holding mu"
}
`,
		"src/canary.test/internal/cli/grouped.go": `package cli

import "sync"

type GroupedCache struct {
	mu struct {
		sync.Mutex
		items []string
	}
}

func (c *GroupedCache) Add(v string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mu.items = append(c.mu.items, v)
}

func (c *GroupedCache) BadLen() int {
	return len(c.mu.items) // want "reading field items without holding mu"
}
`,
		"src/canary.test/internal/daemon/multipart/dual.go": `package multipart

import "sync"

type Dual struct {
	muA       sync.Mutex
	muB       sync.Mutex
	onlyA     int
	ambiguous int // want "field ambiguous on multi-mutex struct Dual \\(muA, muB\\) is mutated without an unambiguous lock"
	tagged    int // +checklocks:muB
}

func (d *Dual) WriteA(v int) {
	d.muA.Lock()
	defer d.muA.Unlock()
	d.onlyA = v
}

func (d *Dual) WriteBoth(v int) {
	d.muA.Lock()
	d.muB.Lock()
	d.ambiguous = v
	d.tagged = v
	d.muB.Unlock()
	d.muA.Unlock()
}

func (d *Dual) BadReadA() int {
	return d.onlyA // want "reading field onlyA without holding muA"
}

func (d *Dual) BadReadTagged() int {
	d.muA.Lock()
	defer d.muA.Unlock()
	return d.tagged // want "reading field tagged without holding muB"
}
`,
	},
		"canary.test/internal/daemon/autopart",
		"canary.test/internal/daemon/callerpart",
		"canary.test/internal/cli",
		"canary.test/internal/daemon/multipart",
	)
}

func TestWallClockAnalyzer(t *testing.T) {
	runFixture(t, WallClockAnalyzer, map[string]string{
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
}

func TestJunkDrawerAnalyzer(t *testing.T) {
	runFixture(t, JunkDrawerAnalyzer, map[string]string{
		"src/canary.test/internal/daemon/part/utils.go": `package part // want "generic dumping-ground filename \"utils.go\""
`,
		"src/canary.test/internal/common/stuff.go": `package common // want "generic dumping-ground package name \"common\""
`,
	},
		"canary.test/internal/daemon/part",
		"canary.test/internal/common",
	)
}

func TestDomainSafetyAnalyzer(t *testing.T) {
	runFixture(t, DomainSafetyAnalyzer, map[string]string{
		"src/canary.test/internal/cli/safety.go": `package cli

import (
	"context"
	"database/sql"
)

func Todo() {
	_ = context.TODO() // want "context.TODO\\(\\) in production code"
}

// Detached work and an unlisted transaction are left to review.
func Quiet(ctx context.Context, db *sql.DB) error {
	_ = context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	return tx.Commit()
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
	shapeClockFiles := map[string]bool{}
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
		if section == "clock" {
			fields := strings.Fields(line)
			if len(fields) >= 1 && strings.Contains(fields[0], "/") {
				shapeClockFiles[fields[0]] = true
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
	for file := range legacyJunkFiles {
		if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(file))); err != nil {
			t.Errorf("legacyJunkFiles: %v", err)
		}
	}
}

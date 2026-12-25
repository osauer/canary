// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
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
	},
		"canary.test/internal/risk",
		"canary.test/internal/stress",
		"canary.test/internal/rpc",
		"canary.test/internal/cli",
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

func TestCheckLocksAnalyzer(t *testing.T) {
	runFixture(t, CheckLocksAnalyzer, map[string]string{
		"src/canary.test/internal/daemon/part/box.go": `package part

import "sync"

type Box[V any] struct {
	mu    sync.RWMutex
	items map[string]V // +checklocks:mu
	fixed string
}

func NewBox[V any]() *Box[V] {
	b := &Box[V]{fixed: "ok"}
	b.items = map[string]V{}
	return b
}

func (b *Box[V]) GoodRead(k string) (V, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	v, ok := b.items[k]
	return v, ok
}

func (b *Box[V]) BranchSafeWrite(k string, v V, abort bool) {
	b.mu.Lock()
	if abort {
		b.mu.Unlock()
		return
	}
	b.items[k] = v
	b.saveLocked()
	b.mu.Unlock()
}

func (b *Box[V]) BadUnlockedRead(k string) V {
	return b.items[k] // want "reading field items without holding mu"
}

func (b *Box[V]) BadWriteUnderRLock(k string, v V) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	b.items[k] = v // want "mutating field items \\(guarded by mu\\) requires exclusive Lock, but only RLock is held"
}

func (b *Box[V]) BadBranchUnlock(k string, v V, drop bool) {
	b.mu.Lock()
	if drop {
		b.mu.Unlock()
	}
	b.items[k] = v // want "mutating field items without holding mu.Lock\\(\\)"
}

func (b *Box[V]) BadLockedCall() {
	b.saveLocked() // want "calling saveLocked without holding mu"
}

// +checklocks:mu
func (b *Box[V]) saveLocked() {
	_ = len(b.items)
}
`,
	},
		"canary.test/internal/daemon/part",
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

func BadContext(ctx context.Context) {
	_ = context.TODO()       // want "context.TODO\\(\\) in production code"
	_ = context.Background() // want "calls context.Background\\(\\) while ctx context.Context is already in scope"
}

func GoodContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		_ = context.Background()
	}()
	_ = ctx
}

func BadFloat(a, b, c float64) bool {
	return a*b+0.1 == c // want "exact == comparison on floating-point arithmetic"
}

func BadTx(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil) // want "SQL transaction tx has no tx.Rollback\\(\\) cleanup path"
	if err != nil {
		return err
	}
	return tx.Commit()
}

func GoodTx(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return tx.Commit()
}
`,
	},
		"canary.test/internal/cli",
	)
}

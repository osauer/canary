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

// A file that moved or went leaves the list with it.
func TestClockListNamesExistingFiles(t *testing.T) {
	for file := range legacyDaemonPartClockFiles {
		if _, err := os.Stat(filepath.Join("..", "..", "internal", "daemon", filepath.FromSlash(file))); err != nil {
			t.Errorf("legacyDaemonPartClockFiles: %v", err)
		}
	}
}

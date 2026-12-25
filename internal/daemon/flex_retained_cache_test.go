// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/flexstmt"
)

func TestRetainedFlexWarmReadsDoNotReparseUnchangedXML(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var body strings.Builder
	body.WriteString("<CashTransactions>")
	for i := range 1000 {
		fmt.Fprintf(&body, `<CashTransaction transactionID="fixture-%d" type="Dividends" currency="EUR" fxRateToBase="1" amount="1" dateTime="20260102;120000"/>`, i)
	}
	body.WriteString("</CashTransactions>")
	writeReport(t, "flex-fixture.xml", "U1234567", "20260103;120000", "20260101", "20260102", body.String())
	cache := &retainedFlexCache{}
	read := func() []flexstmt.Statement {
		t.Helper()
		statements, problems, err := cache.load(t.Context(), nil, flexEvidenceSelection{})
		if err != nil || len(problems) != 0 || len(statements) != 1 || len(statements[0].Cash) != 1000 {
			t.Fatalf("retained statements=%d problems=%v err=%v", len(statements), problems, err)
		}
		return statements
	}
	want := read()
	cold := testing.AllocsPerRun(1, func() {
		got, problems, err := parseEveryFile(t.Context(), flexEvidenceSelection{})
		if err != nil || len(problems) != 0 || !reflect.DeepEqual(got, want) {
			t.Fatalf("uncached evidence differs: problems=%v err=%v", problems, err)
		}
	})
	warm := testing.AllocsPerRun(3, func() {
		if got := read(); !reflect.DeepEqual(got, want) {
			t.Fatal("warm read changed statement evidence")
		}
	})
	// Repeated health/reconciliation reads must not allocate a new XML object
	// graph. Relative to a real parse, this leaves ample room for file checks
	// while catching the original five-pass XML decode on every heartbeat.
	if warm >= cold/10 {
		t.Fatalf("unchanged statements still allocate like a full parse: warm %.0f, uncached %.0f allocations", warm, cold)
	}
	t.Logf("unchanged statements: warm %.0f, uncached %.0f allocations", warm, cold)
}

func TestRetainedFlexCacheChecksContentAndCurrentFileSet(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cache := &retainedFlexCache{}
	write := func(name string, amount float64) {
		t.Helper()
		writeReport(t, name, "U1234567", "20260103;120000", "20260101", "20260102", dividendSection("fixture", amount, "20260102"))
	}
	read := func(want int, amount float64) {
		t.Helper()
		got, problems, err := cache.load(t.Context(), nil, flexEvidenceSelection{})
		if err != nil || len(problems) != 0 || len(got) != want {
			t.Fatalf("read: statements=%d problems=%v err=%v", len(got), problems, err)
		}
		if want > 0 && (len(got[0].Cash) != 1 || got[0].Cash[0].AmountBase == nil || *got[0].Cash[0].AmountBase != amount) {
			t.Fatalf("statement correction not observed: %+v", got[0].Cash)
		}
		// Filtering/sorting the returned outer slice cannot edit retained input.
		if want > 0 {
			got[0] = flexstmt.Statement{}
		}
	}
	write("flex-a.xml", 10)
	read(1, 10)
	read(1, 10)
	dir, _ := flexStatementsDirPath()
	path := filepath.Join(dir, "flex-a.xml")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	write("flex-a.xml", 20)
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("fixture must preserve size and modification time: %v", err)
	}
	read(1, 20)
	write("flex-b.xml", 30)
	read(2, 30)
	if err := os.Remove(filepath.Join(dir, "flex-b.xml")); err != nil {
		t.Fatal(err)
	}
	read(1, 20)
	if len(cache.rows) != 1 {
		t.Fatal("removed statement retained in memory")
	}
	if err := os.WriteFile(path, []byte("malformed XML"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, problems, err := cache.load(t.Context(), nil, flexEvidenceSelection{})
	if err != nil || len(got) != 0 || len(problems) != 1 || len(cache.rows) != 0 {
		t.Fatalf("corrupt replacement reused healthy evidence: statements=%d problems=%v err=%v", len(got), problems, err)
	}
	write("flex-a.xml", 40)
	read(1, 40)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing.xml"), path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.load(t.Context(), nil, flexEvidenceSelection{}); err == nil {
		t.Fatal("symlink replacement reused healthy evidence")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	read(0, 0)
}

func TestRetainedFlexCacheQueryRotationAndConcurrentReads(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cache := &retainedFlexCache{}
	for _, query := range []string{"fixture-one", "fixture-two"} {
		writeReport(t, "flex-"+flexQueryFingerprint(query)+"-fixture.xml", query, "20260103;120000", "20260101", "20260102", "")
	}
	for _, query := range []string{"fixture-one", "fixture-two"} {
		selection := flexEvidenceSelection{ActiveQueryFingerprint: flexQueryFingerprint(query)}
		var wg sync.WaitGroup
		for range 12 {
			wg.Go(func() {
				got, problems, err := cache.load(t.Context(), nil, selection)
				if err != nil || len(problems) != 0 || len(got) != 1 || got[0].AccountID != query {
					t.Errorf("wrong query evidence: statements=%v problems=%v err=%v", got, problems, err)
				}
			})
		}
		wg.Wait()
		if len(cache.rows) != 1 {
			t.Fatal("query rotation retained the retired parsed view")
		}
	}
}

func TestRetainedFlexCacheWaitCanBeCancelled(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	writeReport(t, "flex-fixture.xml", "U1234567", "20260103;120000", "20260101", "20260102", "")
	cache := &retainedFlexCache{}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	go func() {
		defer close(done)
		_, _, _ = cache.load(t.Context(), func(stage string) error {
			if stage == "retained_statements_start" {
				close(entered)
				<-release
			}
			return nil
		}, flexEvidenceSelection{})
	}()
	<-entered
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result := make(chan error, 1)
	go func() { _, _, err := cache.load(ctx, nil, flexEvidenceSelection{}); result <- err }()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled waiter blocked behind statement parsing")
	}
	unblock()
	<-done
	if got, _, err := cache.load(t.Context(), nil, flexEvidenceSelection{}); err != nil || len(got) != 1 {
		t.Fatalf("cancelled waiter poisoned the next read: %v", err)
	}
}

func TestRetainedFlexCancelledScanKeepsVerifiedParses(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for i := range 2 {
		writeReport(t, fmt.Sprintf("flex-%d.xml", i), "U1234567", "20260103;120000", "20260101", "20260102", dividendSection(fmt.Sprint(i), float64(i), "20260102"))
	}
	cache := &retainedFlexCache{}
	if _, _, err := cache.load(t.Context(), nil, flexEvidenceSelection{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	visited := 0
	_, _, err := cache.load(ctx, func(stage string) error {
		if stage == "retained_statement_file" {
			visited++
			if visited == 2 {
				cancel()
			}
		}
		return ctx.Err()
	}, flexEvidenceSelection{})
	if !errors.Is(err, context.Canceled) || len(cache.rows) != 2 {
		t.Fatalf("cancelled partial scan discarded verified parses: rows=%d err=%v", len(cache.rows), err)
	}
}

func TestRetainedFlexColdCancelledScanPreservesCompletedFiles(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for i := range 2 {
		writeReport(t, fmt.Sprintf("flex-%d.xml", i), "U1234567", "20260103;120000", "20260101", "20260102", dividendSection(fmt.Sprint(i), float64(i), "20260102"))
	}
	cache := &retainedFlexCache{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	visited := 0
	_, _, err := cache.load(ctx, func(stage string) error {
		if stage == "retained_statement_file" {
			visited++
			if visited == 2 {
				cancel()
			}
		}
		return ctx.Err()
	}, flexEvidenceSelection{})
	if !errors.Is(err, context.Canceled) || len(cache.rows) != 1 {
		t.Fatalf("cold cancellation discarded a completed parse: rows=%d err=%v", len(cache.rows), err)
	}
	if got, problems, err := cache.load(t.Context(), nil, flexEvidenceSelection{}); err != nil || len(problems) != 0 || len(got) != 2 || len(cache.rows) != 2 {
		t.Fatalf("next scan could not finish: rows=%d problems=%v err=%v", len(got), problems, err)
	}
}

func TestFXEvidenceCacheRestatementAndRetraction(t *testing.T) {
	file := func(raw []byte) statementProjectionFile {
		return statementProjectionFile{name: "flex-fixture.xml", data: raw, digest: sha256.Sum256(raw)}
	}
	raw := fxReport()
	cache := &retainedFlexCache{}
	rows, err := cache.parse(t.Context(), []statementProjectionFile{file(raw)})
	if err != nil || len(rows) != 1 || len(cache.rows) != 1 {
		t.Fatal("initial evidence", err)
	}
	repeated, err := cache.parse(t.Context(), []statementProjectionFile{file(raw)})
	if err != nil || repeated[0].FX != rows[0].FX {
		t.Fatal("exact bytes were reparsed", err)
	}
	// An equal-length source restatement must replace the parsed book.
	restated := []byte(strings.Replace(string(raw), `total="100"`, `total="101"`, 1))
	if string(restated) == string(raw) {
		t.Fatal("fixture did not change")
	}
	updated, err := cache.parse(t.Context(), []statementProjectionFile{file(restated)})
	if err != nil || updated[0].Equity[0].TotalBase == rows[0].Equity[0].TotalBase || len(cache.rows) != 1 {
		t.Fatal("restatement reused old evidence", err)
	}
	empty, err := cache.parse(t.Context(), nil)
	if err != nil || len(empty) != 0 || len(cache.rows) != 0 {
		t.Fatal("removed evidence retained", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := cache.parse(ctx, []statementProjectionFile{file(raw)}); err != context.Canceled {
		t.Fatal("cancelled read parsed evidence", err)
	}
}

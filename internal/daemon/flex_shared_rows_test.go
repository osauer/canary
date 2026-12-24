// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// yearToDateBody is one statement's trades and conversion rates for the first
// days of the year. Each daily year-to-date report repeats the rows of the
// one before it.
func yearToDateBody(days int, price string) string {
	var body strings.Builder
	body.WriteString("<Trades>")
	for i := range days * 5 {
		date := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i/5).Format("20060102")
		fmt.Fprintf(&body, `<Trade accountId="U1234567" conid="123" symbol="ACME" assetCategory="STK" currency="USD" fxRateToBase="0.9" tradeID="t%d" ibExecID="e%d" dateTime="%s;100000" reportDate="%s" buySell="BUY" quantity="1" tradePrice="%s" ibCommission="-1" ibCommissionCurrency="USD" levelOfDetail="EXECUTION"/>`, i, i, date, date, price)
	}
	body.WriteString("</Trades><ConversionRates>")
	for i := range days * 20 {
		date := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i/20).Format("20060102")
		fmt.Fprintf(&body, `<ConversionRate dateTime="%s;000000" fromCurrency="C%02d" toCurrency="EUR" rate="1.%d"/>`, date, i%20, i)
	}
	body.WriteString("</ConversionRates>")
	return body.String()
}

func writeYearToDateReport(t *testing.T, name string, day, days int, price string) {
	t.Helper()
	generated := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).AddDate(0, 0, day)
	writeFlexFixture(t, name, generated.Format("20060102;150405"), "20260101", generated.AddDate(0, 0, -1).Format("20060102"), yearToDateBody(days, price))
}

func retainedHeap() uint64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}

// Every daily report repeats the year's rows, so memory once grew with the
// number of retained files times the length of the year.
func TestRetainedFlexKeepsRepeatedRowsOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{}
	load := func(want int) {
		t.Helper()
		got, problems, err := s.loadActiveRetainedFlexStatementsContext(t.Context(), nil)
		if err != nil || len(problems) != 0 || len(got) != want {
			t.Fatalf("statements=%d problems=%v err=%v", len(got), problems, err)
		}
	}
	const files, days = 20, 60
	empty := retainedHeap()
	writeYearToDateReport(t, "flex-000.xml", 0, days, "10")
	load(1)
	one := retainedHeap() - empty
	for i := 1; i < files; i++ {
		writeYearToDateReport(t, fmt.Sprintf("flex-%03d.xml", i), i, days, "10")
	}
	load(files)
	all := retainedHeap() - empty
	if all > 4*one {
		t.Fatalf("%d reports with the same rows keep %d KB, one keeps %d KB", files, all>>10, one>>10)
	}
	runtime.KeepAlive(s)
}

// Sharing rows changes no evidence: the cached statements equal a plain parse
// of the same files, and a row a later report corrects keeps both versions.
func TestRetainedFlexSharingKeepsEveryFilesOwnEvidence(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{}
	writeYearToDateReport(t, "flex-a.xml", 0, 3, "10")
	writeYearToDateReport(t, "flex-b.xml", 1, 4, "10")
	writeYearToDateReport(t, "flex-c.xml", 2, 4, "11")
	check := func(want int) {
		t.Helper()
		got, problems, err := s.loadActiveRetainedFlexStatementsContext(t.Context(), nil)
		if err != nil || len(problems) != 0 || len(got) != want {
			t.Fatalf("statements=%d problems=%v err=%v", len(got), problems, err)
		}
		plain, _, err := loadRetainedFlexStatementsContextSelected(t.Context(), nil, s.flexEvidenceSelection())
		if err != nil || !reflect.DeepEqual(got, plain) {
			t.Fatalf("cached evidence differs from the files: err=%v", err)
		}
	}
	check(3)
	shared := s.flex.retainedFlex.shared
	if versions := shared.trades[s.flex.retainedFlex.rows["flex-a.xml"].statements[0].Trades[0].RecordID]; len(versions) != 2 {
		t.Fatalf("a corrected trade keeps %d versions, want the original and the correction", len(versions))
	}

	// The corrected prices go with the only file that stated them.
	dir, err := flexStatementsDirPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "flex-c.xml")); err != nil {
		t.Fatal(err)
	}
	check(2)
	writeYearToDateReport(t, "flex-d.xml", 3, 4, "10")
	check(3)
	for id, versions := range s.flex.retainedFlex.shared.trades {
		if len(versions) != 1 {
			t.Fatalf("trade %s still keeps %d versions after its corrected file left", id, len(versions))
		}
	}
}

// A reader keeps using the statements it was given while a later read drops a
// file and parses another (run with -race).
func TestRetainedFlexSharingLeavesServedStatementsAlone(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{}
	writeYearToDateReport(t, "flex-a.xml", 0, 4, "10")
	writeYearToDateReport(t, "flex-b.xml", 1, 4, "10")
	served, _, err := s.loadActiveRetainedFlexStatementsContext(t.Context(), nil)
	if err != nil || len(served) != 2 {
		t.Fatalf("statements=%d err=%v", len(served), err)
	}
	dir, err := flexStatementsDirPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "flex-b.xml")); err != nil {
		t.Fatal(err)
	}
	writeYearToDateReport(t, "flex-c.xml", 2, 4, "10")
	done := make(chan float64)
	go func() {
		var total float64
		for _, statement := range served {
			for _, trade := range statement.Trades {
				total += *trade.Price
			}
		}
		done <- total
	}()
	if _, _, err := s.loadActiveRetainedFlexStatementsContext(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if total := <-done; total != 2*4*5*10 {
		t.Fatalf("served trades sum to %v", total)
	}
}

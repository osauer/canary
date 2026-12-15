// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"path/filepath"
	"testing"
	"time"

	ibkrlib "github.com/osauer/canary/v3/pkg/ibkr"
)

// One root can run either broker. A series the IBKR daemon saved must not
// answer on the OpenD daemon, or the reverse: on 2026-11-14 an IBKR USD/JPY
// series read as current on OpenD, under IBKR's label.
func TestRegimeHistoryOfOneBrokerDoesNotAnswerForTheOther(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	bars := []ibkrlib.HistoricalBar{{Date: now.Format("20060102"), Close: 150}}

	ibkr := newRegimeHistoryCache(dir, nil)
	ibkr.put("USD.JPY", 14, bars, now)

	opend := newRegimeHistoryCache(dir, nil)
	opend.opend = true
	if e, ok := opend.get("USD.JPY", 14); ok {
		t.Fatalf("OpenD read IBKR's series: %+v", e)
	}
	opend.put("USD.JPY", 14, []ibkrlib.HistoricalBar{{Date: now.Format("20060102"), Close: 151}}, now)

	again := newRegimeHistoryCache(dir, nil)
	e, ok := again.get("USD.JPY", 14)
	if !ok || len(e.Bars) != 1 || e.Bars[0].Close != 150 {
		t.Fatalf("IBKR's series = %+v, %v; want its own close of 150", e, ok)
	}
}

// The same on the core store, where a production daemon keeps the series: the
// OpenD scope is accepted and read back, and IBKR's entry is untouched.
func TestRegimeHistoryBrokersStayApartOnTheCoreStore(t *testing.T) {
	store := openTestCoreStore(t, filepath.Join(privateTestDir(t), "daemon.db"))
	now := time.Now()
	day := now.Format("20060102")
	viaIB := newRegimeHistoryCache(t.TempDir(), nil)
	viaOpenD := newRegimeHistoryCache(t.TempDir(), nil)
	viaOpenD.opend = true
	for _, c := range []*regimeHistoryCache{viaIB, viaOpenD} {
		if err := c.UseCoreStore(store); err != nil {
			t.Fatal(err)
		}
	}
	viaIB.put("USD.JPY", 14, []ibkrlib.HistoricalBar{{Date: day, Close: 150}}, now)
	viaOpenD.put("USD.JPY", 14, []ibkrlib.HistoricalBar{{Date: day, Close: 151}}, now)

	for _, tc := range []struct {
		opend bool
		close float64
	}{{false, 150}, {true, 151}} {
		fresh := newRegimeHistoryCache(t.TempDir(), nil)
		fresh.opend = tc.opend
		if err := fresh.UseCoreStore(store); err != nil {
			t.Fatal(err)
		}
		e, ok := fresh.get("USD.JPY", 14)
		if !ok || len(e.Bars) != 1 || e.Bars[0].Close != tc.close {
			t.Fatalf("opend=%v: %+v, %v; want its own close %v", tc.opend, e, ok, tc.close)
		}
	}
}

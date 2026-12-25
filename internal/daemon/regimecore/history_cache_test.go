// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func privateTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod temp dir: %v", err)
	}
	return dir
}

func openTestCoreStore(t *testing.T, path string) *corestore.Store {
	t.Helper()
	store, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatalf("open core store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// One root can run either broker. A series the IBKR daemon saved must not
// answer on the OpenD daemon, or the reverse: an IBKR USD/JPY series once
// read as current on OpenD, under IBKR's label.
func TestRegimeHistoryOfOneBrokerDoesNotAnswerForTheOther(t *testing.T) {
	store := openTestCoreStore(t, filepath.Join(privateTestDir(t), "daemon.db"))
	open := func(opend bool) *HistoryCache {
		c := NewHistoryCache(nil)
		c.opend = opend
		if err := c.UseCoreStore(store); err != nil {
			t.Fatal(err)
		}
		return c
	}
	now := time.Now()
	bars := []ibkrlib.HistoricalBar{{Date: now.Format("20060102"), Close: 150}}

	ibkr := open(false)
	ibkr.Put("USD.JPY", 14, bars, now)

	opend := open(true)
	if e, ok := opend.Get("USD.JPY", 14); ok {
		t.Fatalf("OpenD read IBKR's series: %+v", e)
	}
	opend.Put("USD.JPY", 14, []ibkrlib.HistoricalBar{{Date: now.Format("20060102"), Close: 151}}, now)

	again := open(false)
	e, ok := again.Get("USD.JPY", 14)
	if !ok || len(e.Bars) != 1 || e.Bars[0].Close != 150 {
		t.Fatalf("IBKR's series = %+v, %v; want its own close of 150", e, ok)
	}
}

// The OpenD scope is accepted by the store and read back after a restart, and
// IBKR's entry is untouched.
func TestRegimeHistoryBrokersStayApartOnTheCoreStore(t *testing.T) {
	store := openTestCoreStore(t, filepath.Join(privateTestDir(t), "daemon.db"))
	now := time.Now()
	day := now.Format("20060102")
	viaIB := NewHistoryCache(nil)
	viaOpenD := NewHistoryCache(nil)
	viaOpenD.opend = true
	for _, c := range []*HistoryCache{viaIB, viaOpenD} {
		if err := c.UseCoreStore(store); err != nil {
			t.Fatal(err)
		}
	}
	viaIB.Put("USD.JPY", 14, []ibkrlib.HistoricalBar{{Date: day, Close: 150}}, now)
	viaOpenD.Put("USD.JPY", 14, []ibkrlib.HistoricalBar{{Date: day, Close: 151}}, now)

	for _, tc := range []struct {
		opend bool
		close float64
	}{{false, 150}, {true, 151}} {
		fresh := NewHistoryCache(nil)
		fresh.opend = tc.opend
		if err := fresh.UseCoreStore(store); err != nil {
			t.Fatal(err)
		}
		e, ok := fresh.Get("USD.JPY", 14)
		if !ok || len(e.Bars) != 1 || e.Bars[0].Close != tc.close {
			t.Fatalf("opend=%v: %+v, %v; want its own close %v", tc.opend, e, ok, tc.close)
		}
	}
}

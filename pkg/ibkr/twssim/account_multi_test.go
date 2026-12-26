// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"encoding/binary"
	"slices"
	"testing"
	"time"
)

// reqAccountUpdatesMulti is answered in the layout IBKR's EDecoder reads: a
// row per value, then the end; the lightweight feed carries the ledger only.
func TestServerAnswersAccountUpdatesMulti(t *testing.T) {
	s := Start(t, Options{Book: EuropeanBook()})
	cl := readyClient(t, s)
	read := func(id, model, ledger string) [][]string {
		t.Helper()
		cl.send(textMessage(reqAcctUpdatesMulti, "1", id, DefaultAccount, model, ledger))
		var rows [][]string
		for {
			body := cl.read()
			f := splitFields(body[4:])
			switch int(binary.BigEndian.Uint32(body[:4])) {
			case msgAccountUpdateMulti:
				if len(f) == 6 { // a value without a currency ends in an empty field
					f = append(f, "")
				}
				if len(f) != 7 || f[0] != "1" || f[1] != id || f[2] != DefaultAccount || f[3] != model {
					t.Fatalf("row %q", f)
				}
				rows = append(rows, f)
			case msgAccountUpdateMultiEnd:
				if !slices.Equal(f, []string{"1", id}) {
					t.Fatalf("end %q", f)
				}
				return rows
			}
		}
	}
	has := func(rows [][]string, key, value, currency string) bool {
		return slices.ContainsFunc(rows, func(f []string) bool { return f[4] == key && f[5] == value && f[6] == currency })
	}
	all, ledger := read("1", "", "0"), read("2", "", "1")
	for _, rows := range [][][]string{all, ledger} {
		if !has(rows, "CashBalance", "20000.00", "EUR") || !has(rows, "CashBalance", "100000.00", "USD") || !has(rows, "ExchangeRate", "1.27", "GBP") {
			t.Fatalf("ledger rows missing in %q", rows)
		}
	}
	if !has(all, "AccountType", "INDIVIDUAL", "") || has(ledger, "AccountType", "INDIVIDUAL", "") || len(ledger) >= len(all) {
		t.Fatalf("%d rows in full, %d of the ledger", len(all), len(ledger))
	}
	if rows := read("3", "SYNMODEL", "1"); len(rows) != 0 {
		t.Fatalf("an unknown model got %q", rows)
	}
	cl.send(textMessage(reqAcctUpdatesMulti, "1", "4", "U7654321", "", "1"))
	if code, _ := cl.errorCode(4); code != 321 {
		t.Fatalf("another account: %d", code)
	}
	cl.send(textMessage(cancelAcctUpdsMulti, "1", "2"))
	cl.sync()
	if got := s.Recorder().Unsimulated(); len(got) != 0 {
		t.Fatalf("unsimulated %v", got)
	}
}

func TestServerPushesASettledCashSchedule(t *testing.T) {
	s := Start(t, Options{})
	cl := readyClient(t, s)
	cl.send(textMessage(reqAccountUpdates, "2", "1", DefaultAccount))
	cl.until(msgAccountDownloadEnd)
	day := time.Date(2030, 1, 7, 0, 0, 0, 0, time.UTC)
	s.PushSettledCash("USD", SettledCash{day, 1000}, SettledCash{day.AddDate(0, 0, 1), 2500.5})
	_, body := cl.until(msgAccountValue)
	if f := splitFields(body); !slices.Equal(f, []string{"2", "SettledCashByDate", "20300107:1000.00;20300108:2500.50", "USD", DefaultAccount}) {
		t.Fatalf("schedule row %q", f)
	}
}

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondline

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// canary market --type BOND: identifier and currency, then one line and
// one quote; every gap is data, not an error.
func TestMarketBondCheck(t *testing.T) {
	for _, tc := range []struct{ in, ccy, idType, wantCcy, err string }{
		{synthCUSIP35, "", "CUSIP", "USD", ""},
		{strings.ToLower(synthDEBill), "", "ISIN", "EUR", ""},
		{synthGBBill, "", "ISIN", "GBP", ""},
		{"XS0000000009", "", "", "", "give --currency"},
		{"XS0000000009", "eur", "ISIN", "EUR", ""},
		{"DE000BU0ZZ18", "", "", "", "neither an ISIN"},
	} {
		idType, _, ccy, err := IdentifierFor(tc.in, tc.ccy)
		if (tc.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.err)) || idType != tc.idType || ccy != tc.wantCcy {
			t.Fatalf("%s/%s = %s %s %v", tc.in, tc.ccy, idType, ccy, err)
		}
	}
	now := testNow()
	day := marketcal.UTCDay(now)
	dir := &Directory{
		fetch: FetchForTest(func(_ context.Context, r ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, error) {
			switch r.ID {
			case synthDEBill:
				return []ibkrlib.BondContractDetails{LineForTest(7501, synthDEBill, "EUR", day.AddDate(0, 0, 100))}, nil
			case synthFRBill:
				return []ibkrlib.BondContractDetails{LineForTest(7502, synthFRBill, "EUR", day.AddDate(0, 0, 50)), LineForTest(7503, synthFRBill, "EUR", day.AddDate(0, 0, 50))}, nil
			}
			return nil, &ibkrlib.BondLookupError{Request: "BOND ISIN " + r.ID + " on SMART in EUR", Attempts: []ibkrlib.BondLookupAttempt{
				{Form: "by symbol", Code: 200, Message: "No security definition has been found for the request"},
				{Form: "by secIdType ISIN", Code: 200, Message: "No security definition has been found for the request"}}}
		}),
		quote: func(context.Context, ibkrlib.BondContractDetails) (rpc.BondQuote, error) {
			return QuoteForTest(99.4), nil
		},
	}
	bond := []string{"BOND"}
	res := MarketCheck(context.Background(), dir, "ISIN", synthDEBill, "EUR", bond, time.Second, now)
	if !res.Resolved || !res.Quoted || res.Contract.ConID != 7501 || res.Contract.Class != rpc.BondClassBill || res.Contract.QuantityUnit != rpc.BondQuantityUnitFace1000 ||
		*res.Contract.DaysToMaturity != 100 || *res.Quote.Ask != 99.4 || res.Reason != "" {
		t.Fatalf("resolved = %+v / %+v", res, res.Contract)
	}
	if res := MarketCheck(context.Background(), dir, "ISIN", synthFRBill, "EUR", bond, time.Second, now); res.Resolved || res.Lines != 2 || !strings.Contains(res.Reason, "ambiguous") {
		t.Fatalf("ambiguous = %+v", res)
	}
	// A line IBKR does not list names the request and each form's answer
	// with IBKR's own code and text.
	res = MarketCheck(context.Background(), dir, "ISIN", synthDEBill2, "EUR", bond, time.Second, now)
	if want := `contract details: IBKR lists no such bond line (BOND ISIN ` + synthDEBill2 + ` on SMART in EUR; by symbol: IBKR 200 "No security definition has been found for the request"; by secIdType ISIN: IBKR 200 "No security definition has been found for the request")`; res.Resolved || res.Reason != want {
		t.Fatalf("unknown = %q", res.Reason)
	}
	refused := &ibkrlib.BondLookupError{Request: "BOND contract id 7509 in EUR", Attempts: []ibkrlib.BondLookupAttempt{{Form: "by contract id", Code: 321, Message: "Error validating request"}}}
	if got := LookupReason(refused); got != `IBKR refused the request (BOND contract id 7509 in EUR; by contract id: IBKR 321 "Error validating request")` {
		t.Fatalf("refusal = %q", got)
	}
}

// Commissioning can inspect the readiness session without a sweep row, a
// usable quote, or any order preview. Broker CLOSED and unknown are distinct.
func TestMarketBondCheckSessionEvidence(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, zone, liquid, trading, source string
		windows                             int
		coupon                              float64
	}{
		{name: "liquid", zone: "America/New_York", liquid: "20261001:0800-1700", source: rpc.BondSessionSourceLiquidHours, windows: 1},
		{name: "trading", zone: "America/New_York", trading: "20261001:0700-1900", source: rpc.BondSessionSourceTradingHours, windows: 1},
		{name: "closed", zone: "America/New_York", liquid: "20261001:CLOSED", source: rpc.BondSessionSourceLiquidHours},
		{name: "unknown missing hours"},
		{name: "unknown malformed hours", zone: "America/New_York", liquid: "unusable"},
		{name: "unknown non-bill", coupon: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := LineForTest(7501, synthCUSIP35, "USD", now.AddDate(0, 0, 35))
			line.TimeZoneID, line.LiquidHours, line.TradingHours, line.Coupon = tc.zone, tc.liquid, tc.trading, tc.coupon
			dir := &Directory{
				fetch: FetchForTest(func(context.Context, ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, error) {
					return []ibkrlib.BondContractDetails{line}, nil
				}),
				quote: func(context.Context, ibkrlib.BondContractDetails) (rpc.BondQuote, error) {
					return rpc.BondQuote{}, errors.New("quote unavailable")
				},
			}
			res := MarketCheck(t.Context(), dir, "CUSIP", synthCUSIP35, "USD", []string{"BILL"}, time.Second, now)
			if !res.Resolved || res.Quoted || !strings.Contains(res.Reason, "quote unavailable") {
				t.Fatalf("contract/quote evidence = %+v", res)
			}
			if tc.source == "" {
				if res.Session != nil {
					t.Fatalf("unknown line received assumed hours: %+v", res.Session)
				}
				return
			}
			if res.Session == nil || res.Session.Source != tc.source || len(res.Session.Windows) != tc.windows {
				t.Fatalf("session evidence = %+v", res.Session)
			}
			if tc.name == "liquid" && (res.Session.TimeZone != tc.zone || !res.Session.Windows[0].Open.Equal(now) || !res.Session.Windows[0].Close.Equal(now.Add(9*time.Hour))) {
				t.Fatalf("contract time zone/UTC windows changed: %+v", res.Session)
			}
		})
	}
}

// The vocabulary carries each instrument's IBKR security types (A10): a US
// bill is asked as BILL, the other bills as BILL then BOND; a held line is
// asked as its position's type first; the market check asks the requested
// type first and a vocabulary bill's own types after it, saying so.
func TestCashSweepBillSecTypes(t *testing.T) {
	for instrument, want := range map[string][]string{
		policyfiles.SweepUSTBill: {"BILL"}, policyfiles.SweepDEBubill: {"BILL", "BOND"}, policyfiles.SweepFRBTF: {"BILL", "BOND"},
		policyfiles.SweepUKTBill: {"BILL", "BOND"}, policyfiles.SweepCATBill: {"BILL", "BOND"}, policyfiles.SweepETF: {"BOND"}, "": {"BOND"},
	} {
		if got := InstrumentSecTypes(instrument); !slices.Equal(got, want) {
			t.Errorf("%q asks %v, want %v", instrument, got, want)
		}
	}
	InstrumentSecTypes(policyfiles.SweepUSTBill)[0] = "BOND"
	if got := InstrumentSecTypes(policyfiles.SweepUSTBill); !slices.Equal(got, []string{"BILL"}) {
		t.Fatalf("the vocabulary was changed through a returned slice: %v", got)
	}
	for _, tc := range []struct {
		position, instrument string
		want                 []string
	}{
		{"BILL", policyfiles.SweepDEBubill, []string{"BILL", "BOND"}},
		{"bond", policyfiles.SweepUSTBill, []string{"BOND", "BILL"}},
		{"BOND", "", []string{"BOND"}},
		{"BILL", "", []string{"BILL", "BOND"}},
	} {
		if got := HeldSecTypes(tc.position, tc.instrument); !slices.Equal(got, tc.want) {
			t.Errorf("held %s/%s asks %v, want %v", tc.position, tc.instrument, got, tc.want)
		}
	}
	for _, tc := range []struct{ idType, id, want string }{
		{"CUSIP", synthCUSIP35, policyfiles.SweepUSTBill},
		{"CUSIP", "912828ZZ6", ""},
		{"ISIN", "US912797ZZ37", policyfiles.SweepUSTBill},
		{"ISIN", synthDEBill, policyfiles.SweepDEBubill},
		{"ISIN", synthGBBill, policyfiles.SweepUKTBill},
		{"ISIN", "XS0000000009", ""},
	} {
		if got := IdentifierInstrument(tc.idType, tc.id); got != tc.want {
			t.Errorf("%s %s reads as %q, want %q", tc.idType, tc.id, got, tc.want)
		}
	}
	for _, tc := range []struct {
		requested, idType, id string
		want                  []string
		note                  string
	}{
		{"BOND", "CUSIP", "912797SK4", []string{"BOND", "BILL"}, "asked as BOND, then as BILL: CUSIP 912797SK4 reads as a us_tbill bill, which Canary asks as BILL"},
		{"", "CUSIP", "912797SK4", []string{"BOND", "BILL"}, "asked as BOND, then as BILL"},
		{"bill", "CUSIP", "912797SK4", []string{"BILL"}, ""},
		{"BILL", "ISIN", synthDEBill, []string{"BILL", "BOND"}, "then as BOND: ISIN " + synthDEBill + " reads as a de_bubill bill, which Canary asks as BILL then BOND"},
		{"BOND", "ISIN", synthDEBill, []string{"BOND", "BILL"}, "asked as BOND, then as BILL"},
		{"BOND", "CUSIP", "912828ZZ6", []string{"BOND"}, ""},
	} {
		got, note, err := MarketSecTypes(tc.requested, tc.idType, tc.id)
		if err != nil || !slices.Equal(got, tc.want) || (tc.note == "") != (note == "") || !strings.Contains(note, tc.note) {
			t.Errorf("%q %s %s = %v %q %v", tc.requested, tc.idType, tc.id, got, note, err)
		}
	}
	if _, _, err := MarketSecTypes("STK", "CUSIP", "912797SK4"); err == nil {
		t.Fatal("a STK market bond check was accepted")
	}
}

// A US bill IBKR lists only as BILL resolves when the check asks BOND then
// BILL; the result names the types asked and the type the line resolved as,
// and the lookup is keyed by the types it asked.
func TestMarketBondCheckFindsABillAskedAsBond(t *testing.T) {
	now := testNow()
	var asked [][]string
	dir := &Directory{
		fetch: FetchForTest(func(_ context.Context, r ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, error) {
			asked = append(asked, r.SecTypes)
			if slices.Contains(r.SecTypes, "BILL") {
				return []ibkrlib.BondContractDetails{LineForTest(7101, "912797SK4", "USD", marketcal.UTCDay(now).AddDate(0, 0, 60))}, nil
			}
			return nil, &ibkrlib.BondLookupError{Request: "BOND CUSIP 912797SK4 on SMART in USD", Attempts: []ibkrlib.BondLookupAttempt{
				{Form: "BOND by symbol", Message: "the search ended without a line"},
				{Form: "BOND by secIdType CUSIP", Code: 200, Message: "No security definition has been found for the request"}}}
		}),
		quote: func(_ context.Context, line ibkrlib.BondContractDetails) (rpc.BondQuote, error) {
			return QuoteForTest(99.4), nil
		},
	}
	secTypes, note, err := MarketSecTypes("BOND", "CUSIP", "912797SK4")
	if err != nil {
		t.Fatal(err)
	}
	res := MarketCheck(context.Background(), dir, "CUSIP", "912797SK4", "USD", secTypes, time.Second, now)
	if !res.Resolved || res.Contract == nil || res.Contract.SecType != "BILL" || res.Contract.Class != rpc.BondClassBill || !slices.Equal(res.SecTypes, []string{"BOND", "BILL"}) || note == "" {
		t.Fatalf("result = %+v / %+v (%q)", res, res.Contract, note)
	}
	if len(asked) != 1 || !slices.Equal(asked[0], []string{"BOND", "BILL"}) {
		t.Fatalf("asked = %v", asked)
	}
	// BOND alone is its own lookup: it does not reuse the BILL answer, and
	// its gap names each attempt with IBKR's code and text.
	res = MarketCheck(context.Background(), dir, "CUSIP", "912797SK4", "USD", []string{"BOND"}, time.Second, now)
	if want := `contract details: IBKR lists no such bond line (BOND CUSIP 912797SK4 on SMART in USD; BOND by symbol: the search ended without a line; BOND by secIdType CUSIP: IBKR 200 "No security definition has been found for the request")`; res.Resolved || res.Reason != want || len(asked) != 2 {
		t.Fatalf("BOND only = %q (asked %v)", res.Reason, asked)
	}
	if a, b := bondRequestKey(ibkrlib.BondContractRequest{IDType: "CUSIP", ID: "912797SK4", Currency: "USD"}),
		bondRequestKey(ibkrlib.BondContractRequest{IDType: "CUSIP", ID: "912797SK4", Currency: "USD", SecTypes: []string{"BILL"}}); a == b {
		t.Fatalf("BOND and BILL lookups share the key %q", a)
	}
}

// The market check carries the lookup's attempts: every form asked, the
// request as sent (an empty exchange stays empty on the wire view), IBKR's
// answer, and the frames that named each request, so a live run explains
// itself without the daemon log. A lookup whose source carries no trace
// still lists the attempts its error names.
func TestMarketBondCheckCarriesAttempts(t *testing.T) {
	now := testNow()
	line := LineForTest(7101, synthCUSIP35, "USD", marketcal.UTCDay(now).AddDate(0, 0, 60))
	trace := &ibkrlib.BondLookupTrace{Request: "BILL CUSIP " + synthCUSIP35 + " on SMART in USD", ServerVersion: 203, Attempts: []ibkrlib.BondLookupAttempt{
		{Form: "BILL by symbol", ReqID: 41, SecType: "BILL", Symbol: synthCUSIP35, Exchange: "SMART", Currency: "USD", Outcome: ibkrlib.BondAttemptNoLine,
			Message: "the search ended without a line: IBKR sent 1 contract frame that did not decode (bondContractData: the frame carries no positive contract id)",
			Frames: []ibkrlib.BondLookupFrame{{MessageID: 18, Kind: ibkrlib.BondFrameBondContractData, Fields: 44, Layout: "server 203", SecType: "BILL", Exchange: "SMART",
				Note: "the frame carries no positive contract id"}, {MessageID: 52, Kind: ibkrlib.BondFrameContractDataEnd, Fields: 4}}},
		{Form: "BILL by secIdType CUSIP", ReqID: 42, SecType: "BILL", SecIDType: "CUSIP", SecID: synthCUSIP35, Exchange: "SMART", Currency: "USD",
			Outcome: ibkrlib.BondAttemptRejected, Code: 200, Message: "No security definition has been found for the request",
			Frames: []ibkrlib.BondLookupFrame{{MessageID: 204, Kind: ibkrlib.BondFrameError, Fields: 2, Code: 200}}},
		{Form: "BILL by symbol, no exchange", ReqID: 43, SecType: "BILL", Symbol: synthCUSIP35, Currency: "USD", Outcome: ibkrlib.BondAttemptLine, Lines: 1,
			Frames: []ibkrlib.BondLookupFrame{{MessageID: 10, Kind: ibkrlib.BondFrameContractData, Fields: 47, ConID: "7101", Line: true, Complete: true}}},
	}}
	dir := &Directory{
		now: func() time.Time { return now },
		fetch: func(_ context.Context, r ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, *ibkrlib.BondLookupTrace, error) {
			if r.ID == synthCUSIP35 {
				return []ibkrlib.BondContractDetails{line}, trace, nil
			}
			return nil, nil, &ibkrlib.BondLookupError{Request: "BILL CUSIP " + r.ID + " on SMART in USD", Attempts: []ibkrlib.BondLookupAttempt{
				{Form: "BILL by symbol", Code: 200, Message: "No security definition has been found for the request"}}}
		},
		quote: func(context.Context, ibkrlib.BondContractDetails) (rpc.BondQuote, error) {
			return QuoteForTest(99.4), nil
		},
	}
	res := MarketCheck(context.Background(), dir, "CUSIP", synthCUSIP35, "USD", []string{"BILL"}, time.Second, now)
	if !res.Resolved || res.ServerVersion != 203 || !res.LookupAsOf.Equal(now) || len(res.Attempts) != 3 {
		t.Fatalf("result = %+v", res)
	}
	if a := res.Attempts[2]; a.Form != "BILL by symbol, no exchange" || a.Exchange != "" || a.Outcome != rpc.BondAttemptLine || a.Lines != 1 || a.ReqID != 43 ||
		len(a.Frames) != 1 || a.Frames[0].Kind != "contractData" || a.Frames[0].ConID != "7101" || !a.Frames[0].Complete {
		t.Fatalf("attempt 2 = %+v", a)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"attempts":[{"form":"BILL by symbol","req_id":41,"sec_type":"BILL","symbol":"` + synthCUSIP35 + `","exchange":"SMART","currency":"USD","outcome":"no_line"`,
		`"frames":[{"msg_id":18,"kind":"bondContractData","fields":44,"layout":"server 203","sec_type":"BILL","exchange":"SMART","line":false,"note":"the frame carries no positive contract id"}`,
		`{"form":"BILL by secIdType CUSIP","req_id":42,"sec_type":"BILL","sec_id_type":"CUSIP","sec_id":"` + synthCUSIP35 + `","exchange":"SMART","currency":"USD","outcome":"rejected","code":200`,
		`{"form":"BILL by symbol, no exchange","req_id":43,"sec_type":"BILL","symbol":"` + synthCUSIP35 + `","exchange":"","currency":"USD","outcome":"line"`,
		`"server_version":203`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("missing %s in %s", want, raw)
		}
	}
	res = MarketCheck(context.Background(), dir, "CUSIP", synthCUSIP60, "USD", []string{"BILL"}, time.Second, now)
	if res.Resolved || len(res.Attempts) != 1 || res.Attempts[0].Outcome != rpc.BondAttemptRejected || res.Attempts[0].Code != 200 || res.Attempts[0].Frames == nil || res.ServerVersion != 0 {
		t.Fatalf("untraced miss = %+v", res)
	}
}

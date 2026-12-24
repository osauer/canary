// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Every account amount the broker did not send is null in JSON and a real
// zero stays 0. The amounts are found by reflection, so a new one cannot be
// left out.
func TestAnAccountAmountTheBrokerDidNotSendIsNull(t *testing.T) {
	typ, fields := reflect.TypeFor[AccountResult](), reflect.TypeFor[AccountFieldAvailability]()
	amounts := 0
	for i := range typ.NumField() {
		f := typ.Field(i)
		if f.Type.Kind() != reflect.Float64 {
			continue
		}
		amounts++
		if _, ok := fields.FieldByName(f.Name); !ok {
			t.Errorf("%s has no availability", f.Name)
			continue
		}
		key, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		for _, sent := range []bool{false, true} {
			availability := &AccountFieldAvailability{}
			reflect.ValueOf(availability).Elem().FieldByName(f.Name).SetBool(sent)
			// Pointers and values, alone and inside another document.
			for _, doc := range []any{AccountResult{AccountID: "DU1234567", Authority: &AccountDataAuthority{Fields: availability}},
				&AccountResult{AccountID: "DU1234567", Authority: &AccountDataAuthority{Fields: availability}}} {
				raw, err := json.Marshal(map[string]any{"account": doc})
				if err != nil {
					t.Fatal(err)
				}
				var got struct {
					Account map[string]json.RawMessage `json:"account"`
				}
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				want := "null"
				if sent {
					want = "0"
				}
				if string(got.Account[key]) != want || string(got.Account["account_id"]) != `"DU1234567"` {
					t.Errorf("%s sent=%v: %s = %s, want %s", f.Name, sent, key, got.Account[key], want)
				}
			}
		}
	}
	if amounts != 15 {
		t.Errorf("%d amounts checked, want 15", amounts)
	}
}

// A document read back keeps its values and says the same again.
func TestAnAccountReadsBackAsItWasWritten(t *testing.T) {
	in := AccountResult{AccountID: "DU1234567", NetLiquidation: 200000, MaintenanceMargin: 1200,
		Authority: &AccountDataAuthority{Fields: &AccountFieldAvailability{NetLiquidation: true, MaintenanceMargin: true}}}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out AccountResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	again, err := json.Marshal(out)
	if err != nil || string(again) != string(raw) || !reflect.DeepEqual(in, out) {
		t.Fatalf("read back %+v (%v)\n first %s\n again %s", out, err, raw, again)
	}
	if raw, err = json.Marshal(AccountResult{NetLiquidation: 5}); err != nil || strings.Contains(string(raw), "null") || !strings.Contains(string(raw), `"net_liquidation":5`) {
		t.Fatalf("an account without availability: %s %v, want its values as they are", raw, err)
	}
}

// A cushion is a figure the broker's amounts give, or missing. Margin without
// its excess says nothing about the cushion, and a sent zero is a real zero.
func TestTheCushionIsNeverInvented(t *testing.T) {
	account := func(f AccountFieldAvailability, edit func(*AccountResult)) AccountResult {
		a := AccountResult{NetLiquidation: 200000, Authority: &AccountDataAuthority{Fields: &f}}
		edit(&a)
		return a
	}
	is := func(got *float64, want float64) bool { return got != nil && *got == want }
	margin := account(AccountFieldAvailability{NetLiquidation: true, LookAheadMaintMargin: true, MaintenanceMargin: true}, func(a *AccountResult) {
		a.LookAheadMaintMargin, a.MaintenanceMargin = 50000, 50000
	})
	if now, ahead := AccountCushionPct(margin), AccountLookAheadCushionPct(margin); now != nil || ahead != nil {
		t.Errorf("margin without excess: cushion %v, look-ahead %v, want both missing", now, ahead)
	}
	zero := account(AccountFieldAvailability{NetLiquidation: true, ExcessLiquidity: true, LookAheadExcess: true}, func(*AccountResult) {})
	if !is(AccountCushionPct(zero), 0) || !is(AccountLookAheadCushionPct(zero), 0) {
		t.Error("a sent zero excess is a zero cushion")
	}
	full := account(AccountFieldAvailability{NetLiquidation: true, Cushion: true, ExcessLiquidity: true, LookAheadExcess: true}, func(a *AccountResult) {
		a.Cushion, a.ExcessLiquidity, a.LookAheadExcess = 0.4, 60000, 40000
	})
	if !is(AccountCushionPct(full), 40) || !is(AccountLookAheadCushionPct(full), 20) {
		t.Errorf("cushion %v, look-ahead %v, want 40 and 20", *AccountCushionPct(full), *AccountLookAheadCushionPct(full))
	}
}

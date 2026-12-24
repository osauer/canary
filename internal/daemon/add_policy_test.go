// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

// ownedAddBand is Canary's opportunity policy file with one put band moved by
// the owner.
func ownedAddBand(t *testing.T) string {
	t.Helper()
	file := string(policyfiles.OpportunityTemplate("v0"))
	owned := strings.Replace(file, "{ days = 90, dte = [76, 105], delta = [0.20, 0.30], target = 0.25 }", "{ days = 90, dte = [76, 105], delta = [0.15, 0.25], target = 0.20 }", 1)
	if owned == file {
		t.Fatal("the template carries no 90-day put band to edit")
	}
	return owned
}

// Add uses the bands of the policy file, the owner's where they moved one and
// Canary's defaults for the rest.
func TestAddUsesTheBandsOfThePolicyFile(t *testing.T) {
	path := filepath.Join(privateTestDir(t), "opportunity-policy.toml")
	if err := os.WriteFile(path, []byte(ownedAddBand(t)), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newOpportunityPolicyManager(path, false, 0, nil)
	m.reload()
	s := &Server{
		policies: policyRuntime{
			opportunityPolicies: m,
		},
	}
	if b := s.addSide("P").bandForDTE(90); b.Min != .15 || b.Max != .25 || b.Target != .2 {
		t.Fatalf("the owner's put band was not used: %+v", b)
	}
	if b := s.addSide("C").bandForDTE(30); b.Min != .35 || b.Max != .5 || b.Target != .5 {
		t.Fatalf("call band = %+v, want the default", b)
	}
}

// A band the file lists but Add cannot use leaves Add on Canary's bands.
func TestAnUnusableAddBandKeepsTheDefaults(t *testing.T) {
	bad := strings.Replace(string(policyfiles.OpportunityTemplate("v0")), "delta = [0.30, 0.40], target = 0.35", "delta = [0.40, 0.30], target = 0.35", 1)
	path := filepath.Join(privateTestDir(t), "opportunity-policy.toml")
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newOpportunityPolicyManager(path, false, 0, nil)
	m.reload()
	if b := (&Server{
		policies: policyRuntime{
			opportunityPolicies: m,
		},
	}).addSide("P").bandForDTE(30); b.Min != .3 || b.Max != .4 {
		t.Fatalf("unusable band served: %+v", b)
	}
}

// The bands judge a put's delta without its sign, and a contract between or
// past horizons takes the nearest earlier horizon's band.
func TestAddSideBands(t *testing.T) {
	puts, calls := defaultAddSide("P"), defaultAddSide("C")
	for _, tc := range []struct {
		side    addSide
		dte     int
		min, mx float64
	}{
		{calls, 3, .5, .7}, {calls, 21, .5, .7}, {calls, 22, .35, .5}, {calls, 57, .25, .4}, {calls, 200, .25, .4},
		{puts, 10, .3, .4}, {puts, 60, .25, .35}, {puts, 90, .2, .3}, {puts, 300, .2, .3},
	} {
		if b := tc.side.bandForDTE(tc.dte); b.Min != tc.min || b.Max != tc.mx {
			t.Errorf("%s %d days: band %+v, want %v–%v", tc.side.noun(), tc.dte, b, tc.min, tc.mx)
		}
	}
	c := testAddContract("P", 35)
	if !puts.holds(c, -.35) || puts.holds(c, .35) || puts.holds(c, -.5) {
		t.Fatal("put delta is not judged by its size")
	}
}

// testAddContract is a standard option expiring dte days from today in New
// York, as addHorizonExpiry counts them.
func testAddContract(right string, dte int) *rpc.ContractParams {
	loc, _ := time.LoadLocation("America/New_York")
	today := time.Now().In(loc)
	expiry := time.Date(today.Year(), today.Month(), today.Day()+dte, 0, 0, 0, 0, time.UTC).Format("20060102")
	return &rpc.ContractParams{ConID: 1, Symbol: "ABC", SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: expiry, Strike: 100, Right: right, Multiplier: 100, TradingClass: "ABC"}
}

// testCallSide is the call picker with Canary's default bands.
var testCallSide = defaultAddSide("C")

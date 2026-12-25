// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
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
	if b := s.addSide("P").BandForDTE(90); b.Min != .15 || b.Max != .25 || b.Target != .2 {
		t.Fatalf("the owner's put band was not used: %+v", b)
	}
	if b := s.addSide("C").BandForDTE(30); b.Min != .35 || b.Max != .5 || b.Target != .5 {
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
	}).addSide("P").BandForDTE(30); b.Min != .3 || b.Max != .4 {
		t.Fatalf("unusable band served: %+v", b)
	}
}

// testCallSide is the call picker with Canary's default bands.
var testCallSide = defaultAddSide("C")

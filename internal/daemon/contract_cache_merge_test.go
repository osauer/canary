// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// One lane replaced a retired identity while the other still held the copy
// seeded at startup. Persisting that copy made every reconnect reseed it, draw
// code 200 and log the identity change again (2026-12).
func TestContractSnapshotMergeDropsRetiredIdentityFromEitherLane(t *testing.T) {
	retiredCopy := ibkrlib.ContractDetailsLite{Symbol: "SYNTH", SecType: "STK", ConID: 101}
	current := ibkrlib.ContractDetailsLite{Symbol: "SYNTH", SecType: "STK", ConID: 202}
	other := ibkrlib.ContractDetailsLite{Symbol: "OTHER", SecType: "STK", ConID: 303}
	retired := map[string]int{"SYNTH": 101}

	for name, lanes := range map[string][]map[string]ibkrlib.ContractDetailsLite{
		"stale copy last":  {{"SYNTH": current, "OTHER": other}, {"SYNTH": retiredCopy}},
		"stale copy first": {{"SYNTH": retiredCopy}, {"SYNTH": current, "OTHER": other}},
	} {
		merged := mergeContractSnapshots(retired, lanes...)
		if merged["SYNTH"].ConID != 202 {
			t.Fatalf("%s: persisted conID %d, want the current identity 202", name, merged["SYNTH"].ConID)
		}
		if merged["OTHER"].ConID != 303 {
			t.Fatalf("%s: lost an unrelated entry: %+v", name, merged)
		}
	}

	// Only the retired lane copy: the symbol is left out, to be resolved fresh.
	if merged := mergeContractSnapshots(retired, map[string]ibkrlib.ContractDetailsLite{"SYNTH": retiredCopy}); len(merged) != 0 {
		t.Fatalf("persisted %+v, want the retired identity left out", merged)
	}
}

// Without retirements the later snapshot wins a conflict; the daemon lists
// the primary lane last.
func TestContractSnapshotMergeLaterLaneWins(t *testing.T) {
	bulk := ibkrlib.ContractDetailsLite{Symbol: "SYNTH", ConID: 101, PrimaryExch: "ARCA"}
	primary := ibkrlib.ContractDetailsLite{Symbol: "SYNTH", ConID: 101, PrimaryExch: "NYSE"}
	merged := mergeContractSnapshots(nil, map[string]ibkrlib.ContractDetailsLite{"SYNTH": bulk}, map[string]ibkrlib.ContractDetailsLite{"SYNTH": primary})
	if merged["SYNTH"].PrimaryExch != "NYSE" {
		t.Fatalf("merged = %+v, want the primary lane's entry", merged["SYNTH"])
	}
}

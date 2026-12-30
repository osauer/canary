// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func wrote(totals ...int64) []workMeters {
	runs := make([]workMeters, len(totals))
	for i, n := range totals {
		runs[i].disk[2] = n
	}
	return runs
}

func TestTheDiskBudgetHoldsTheMiddleRun(t *testing.T) {
	const budget = 50e6
	unread := wrote(40e6, 40e6, 40e6)
	unread[2].diskErr = errors.New("no such process")
	for _, tc := range []struct {
		name    string
		runs    []workMeters
		counted bool
		fails   bool
	}{
		{"under the budget", wrote(40e6, 41e6, 42e6), true, false},
		{"at the budget", wrote(50e6, 50e6, 50e6), true, false},
		{"over the budget", wrote(51e6, 52e6, 53e6), true, true},
		{"one run over is not the middle one", wrote(90e6, 41e6, 42e6), true, false},
		{"two runs over are", wrote(90e6, 41e6, 51e6), true, true},
		{"a run macOS gave no count for", unread, true, true},
		{"a count of nothing", wrote(40e6, 0, 40e6), true, true},
		{"no run", nil, true, true},
		{"a system that keeps no count", unread, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := judgeDisk(budget, tc.runs, tc.counted); (err != nil) != tc.fails {
				t.Errorf("judgeDisk = %v, want a failure: %v", err, tc.fails)
			}
			if _, err := judgeDisk(0, tc.runs, tc.counted); err != nil {
				t.Errorf("without a budget: %v", err)
			}
		})
	}
}

func TestTheDiskBudgetFileFailsLoudly(t *testing.T) {
	if _, err := parseDiskBudget(diskBudgetFile); err != nil {
		t.Errorf("the checked-in file: %v", err)
	}
	if got, err := parseDiskBudget("# why\n\n12.5 # MB\n"); err != nil || got != 12_500_000 {
		t.Errorf("12.5 MB read as %d bytes, %v", got, err)
	}
	if got, err := parseDiskBudget("report # not measured yet"); err != nil || got != 0 {
		t.Errorf("report read as %d bytes, %v", got, err)
	}
	for _, text := range []string{"", "report\n12", "# only a comment", "0", "-3", "many", "NaN", "Inf", "12 MB", "12\n13"} {
		if got, err := parseDiskBudget(text); err == nil {
			t.Errorf("%q gave a budget of %d bytes", text, got)
		}
	}
}

// The count is taken from a child that has ended, up to its last write, and a
// process that is gone gives an error, never a count.
func TestTheCountHoldsAChildsLastWrite(t *testing.T) {
	const size = 8 << 20
	path := filepath.Join(t.TempDir(), "written")
	cmd := exec.Command("/bin/dd", "if=/dev/zero", "of="+path, "bs=1048576", "count=8")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	written, err := diskWritesAtExit(cmd.Process.Pid)
	if waitErr := cmd.Wait(); waitErr != nil {
		t.Fatal(waitErr)
	}
	if !diskWritesCounted {
		if err == nil {
			t.Error("a system without the counter gave a count")
		}
		return
	}
	if info, statErr := os.Stat(path); statErr != nil || info.Size() != size {
		t.Fatalf("the child wrote %v, %v", info, statErr)
	}
	if err != nil || written < size || written > 2*size {
		t.Errorf("counted %d bytes for a child that wrote %d: %v", written, size, err)
	}
	if n, _, err := diskWrites(cmd.Process.Pid); err == nil {
		t.Errorf("a process that is gone gave a count of %d", n)
	}
}

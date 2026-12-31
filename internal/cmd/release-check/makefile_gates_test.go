// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"strings"
	"testing"
)

func TestFindUnscopedCITargets(t *testing.T) {
	yaml := `
jobs:
  check:
    steps:
      - run: make check CHECK_DEPS=parity-check
      - run: make consumer-build-check
  test-pkg:
    steps:
      - run: make test-pkg
`
	missing, err := findUnscopedCITargets(yaml, []string{"test-pkg consumer-build-check"})
	if err != nil || len(missing) != 0 {
		t.Fatalf("expected all targets scoped, got missing=%v err=%v", missing, err)
	}
	missing, err = findUnscopedCITargets(yaml, []string{"test-pkg"})
	if err != nil || len(missing) != 1 || missing[0] != "consumer-build-check" {
		t.Fatalf("expected consumer-build-check missing, got %v err=%v", missing, err)
	}
	if _, err := findUnscopedCITargets("jobs: {}", []string{"test-pkg"}); err == nil {
		t.Fatal("expected error when ci.yml contains no make targets")
	}
}

func TestFormatCoverageBadge(t *testing.T) {
	for _, tc := range []struct {
		out       string
		wantPct   string
		wantColor string
	}{
		{"pkg/futu/a.go:10:\tFoo\t85.2%\ntotal:\t(statements)\t84.6%\n", "84.6%", "brightgreen"},
		{"total:\t(statements)\t65.0%\n", "65.0%", "yellow"},
		{"total:\t(statements)\t42.1%\n", "42.1%", "red"},
	} {
		pct, badge, err := formatCoverageBadge("futu", tc.out)
		if err != nil {
			t.Fatalf("formatCoverageBadge(%q): %v", tc.out, err)
		}
		if pct != tc.wantPct || !strings.Contains(badge, `"color":"`+tc.wantColor+`"`) {
			t.Errorf("got (%q, %q), want pct=%q color=%q", pct, badge, tc.wantPct, tc.wantColor)
		}
	}
	if _, _, err := formatCoverageBadge("futu", "no total line\n"); err == nil {
		t.Fatal("expected error when total: line is absent")
	}
}

func TestPipelineRatchetRejectsWeakening(t *testing.T) {
	cleanCI := "jobs:\n  check:\n    steps:\n      - run: make check CHECK_DEPS=parity-check CHECK_SIM=0\n"
	if got := checkCIWorkflowAntiWeakening(cleanCI); len(got) != 0 {
		t.Fatalf("clean ci.yml flagged: %v", got)
	}
	weakCI := "jobs:\n  check:\n    steps:\n      - run: make check CHECK_DEPS=parity-check || true\n        continue-on-error: true\n"
	got := checkCIWorkflowAntiWeakening(weakCI)
	if len(got) != 2 || !strings.Contains(strings.Join(got, "\n"), "continue-on-error: true") || !strings.Contains(strings.Join(got, "\n"), "|| true") {
		t.Fatalf("expected 2 weakening diagnostics, got %v", got)
	}
	if mk := checkMakefileAntiWeakening("vet-check:\n\tgo vet ./... || true\n"); len(mk) != 1 {
		t.Fatalf("expected 1 Makefile weakening diagnostic, got %v", mk)
	}
	if mk := checkMakefileAntiWeakening("vet-check:\n\tgo vet ./...\n"); len(mk) != 0 {
		t.Fatalf("clean Makefile flagged: %v", mk)
	}
}

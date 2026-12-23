// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestWriteCandidateReportingTokenIsPrivate(t *testing.T) {
	t.Parallel()

	secret := []byte("private-token")
	path, err := writeCandidateReportingToken(t.TempDir(), secret)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode = %04o", got)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(stored) != "private-token\n" {
		t.Fatal("stored token does not match input")
	}
}

func TestValidSetupReportingQueryID(t *testing.T) {
	t.Parallel()

	if !validSetupReportingQueryID("123456") {
		t.Fatal("rejected numeric Query ID")
	}
	for _, value := range []string{"", "12 34", "12a4", "１２３４"} {
		if validSetupReportingQueryID(value) {
			t.Fatalf("accepted %q", value)
		}
	}
}

func TestReadSetupSecretLineAcceptsLongPastedToken(t *testing.T) {
	t.Parallel()

	want := strings.Repeat("9", 256)
	got, err := readSetupSecretLine(bufio.NewReader(strings.NewReader(want + "\n")))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatal("pasted token did not round trip")
	}
}

func TestSetupReportingPromptIsConciseAndExplainsHiddenPaste(t *testing.T) {
	t.Parallel()

	var checklist bytes.Buffer
	printReportingChecklist(&checklist)
	for _, section := range flexstmt.CanonicalQueryManifest() {
		if !strings.Contains(checklist.String(), section.Label) {
			t.Fatalf("checklist missing section %q", section.Label)
		}
	}
	if strings.Contains(checklist.String(), "IBCommissionCurrency") {
		t.Fatal("checklist printed the verbose field manifest")
	}

	var prompt bytes.Buffer
	printSetupReportingTokenPrompt(&prompt)
	for _, phrase := range []string{"Command-V on macOS", "press Return", "Nothing will appear"} {
		if !strings.Contains(prompt.String(), phrase) {
			t.Fatalf("token prompt missing %q", phrase)
		}
	}
}

func TestSetupReportingValidationExplainsAbsentEmptyAndMissing(t *testing.T) {
	t.Parallel()
	result := rpc.ReportingValidationResult{
		Outcome: rpc.ReportingValidationUnproved,
		Requirements: []rpc.ReportingSectionRequirement{
			{Key: "trades", Label: "Trades", Status: flexstmt.QueryRequirementAbsent, LevelOfDetail: "Executions", Fields: []string{"dateTime"}},
			{Key: "transfers", Label: "Transfers", Status: flexstmt.QueryRequirementEmpty, Fields: []string{"date"}},
			{Key: "open_positions", Label: "Open Positions", Status: flexstmt.QueryRequirementMissing, LevelOfDetail: "Summary", Fields: []string{"markPrice"}, MissingFields: []string{"markPrice"}},
		},
		Action: "Open each section and choose Select All.",
	}
	var out bytes.Buffer
	renderSetupReportingValidation(&out, &result)
	for _, phrase := range []string{
		"absent: trades (Trades; detail=Executions; section was not returned)",
		"empty: transfers (Transfers; section returned with no rows)",
		"missing: open_positions.markPrice (Open Positions; detail=Summary; choose Select All)",
	} {
		if !strings.Contains(out.String(), phrase) {
			t.Fatalf("validation output missing %q: %s", phrase, out.String())
		}
	}
}

func TestPruneSupersededReportingTokensKeepsActiveAndRollbackGeneration(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	active := filepath.Join(dir, "flex-token-active")
	rollback := filepath.Join(dir, "flex-token-rollback")
	relativeRollback := filepath.Join(dir, "flex-token-relative")
	old := filepath.Join(dir, "flex-token-old")
	unrelated := filepath.Join(dir, "operator-note")
	for _, path := range []string{active, rollback, relativeRollback, old, unrelated} {
		if err := os.WriteFile(path, []byte("private"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := pruneSupersededReportingTokens(dir, active, "~/flex-token-rollback", "flex-token-relative"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{active, rollback, relativeRollback, unrelated} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("kept file %s: %v", filepath.Base(path), err)
		}
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("superseded token still exists: %v", err)
	}
}

func TestPruneSupersededReportingTokensRejectsFilesystemRoot(t *testing.T) {
	t.Parallel()
	root := filepath.VolumeName(t.TempDir()) + string(os.PathSeparator)
	if err := pruneSupersededReportingTokens(root); err == nil {
		t.Fatal("filesystem-root token cleanup was accepted")
	}
}

func TestConfirmUnprovedReportingActivationDefaultsYesWhenEquityPassed(t *testing.T) {
	t.Parallel()

	withEquity := &rpc.ReportingValidationResult{
		Outcome: rpc.ReportingValidationUnproved,
		Requirements: []rpc.ReportingSectionRequirement{
			{Key: "equity", Label: "Net Asset Value (NAV) Summary in Base", Status: flexstmt.QueryRequirementObserved},
			{Key: "transfers", Label: "Transfers", Status: flexstmt.QueryRequirementAbsent},
		},
	}
	var out bytes.Buffer
	if !confirmUnprovedReportingActivation(&out, bufio.NewReader(strings.NewReader("\n")), withEquity) {
		t.Fatalf("default Return aborted valid unproved setup: %s", out.String())
	}
	if !strings.Contains(out.String(), "[Y/n]") || !strings.Contains(out.String(), "Transfers") {
		t.Fatalf("prompt output = %q", out.String())
	}
	if confirmUnprovedReportingActivation(&bytes.Buffer{}, bufio.NewReader(strings.NewReader("n\n")), withEquity) {
		t.Fatal("explicit 'n' activated unproved setup")
	}

	withoutEquity := &rpc.ReportingValidationResult{
		Outcome: rpc.ReportingValidationUnproved,
		Requirements: []rpc.ReportingSectionRequirement{
			{Key: "equity", Label: "Net Asset Value (NAV) Summary in Base", Status: flexstmt.QueryRequirementAbsent},
		},
	}
	if confirmUnprovedReportingActivation(&bytes.Buffer{}, bufio.NewReader(strings.NewReader("\n")), withoutEquity) {
		t.Fatal("default Return activated setup when equity itself was absent")
	}
}

func TestSetupReportingFlagValidationAndSSHBrowserFallback(t *testing.T) {
	if code := setupReporting([]string{"--web", "--terminal"}); code != 2 {
		t.Fatalf("expected exit 2 for --web --terminal, got %d", code)
	}
	if code := setupReporting([]string{"--terminal", "--no-open"}); code != 2 {
		t.Fatalf("expected exit 2 for --terminal --no-open, got %d", code)
	}
	if code := setupReporting([]string{"--help"}); code != 0 {
		t.Fatalf("expected exit 0 for --help, got %d", code)
	}

	t.Setenv("SSH_CONNECTION", "1.2.3.4 12345 5.6.7.8 22")
	if canOpenLocalBrowser() {
		t.Fatal("canOpenLocalBrowser returned true inside SSH_CONNECTION")
	}
}

// A restart that fails after the config was written still reports the
// candidate as saved, so no caller removes the token the config now names.
func TestActivateReportsSavedWhenRestartFails(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CANARY_CONFIG", filepath.Join(dir, "config.toml"))
	candidate, err := writeCandidateReportingToken(dir, []byte("synthetic-token"))
	if err != nil {
		t.Fatal(err)
	}
	prev := runReportingRestart
	runReportingRestart = func(context.Context, []string, io.Writer, io.Writer) int { return 1 }
	t.Cleanup(func() { runReportingRestart = prev })

	_, saved, err := activateReportingCandidate(t.Context(), "123456", candidate, false, io.Discard, io.Discard)
	if err == nil {
		t.Fatal("a failed restart was reported as success")
	}
	if !saved {
		t.Fatal("the config names the candidate token, but it was reported as not saved")
	}
	if _, statErr := os.Stat(candidate); statErr != nil {
		t.Fatalf("candidate token file: %v", statErr)
	}
}

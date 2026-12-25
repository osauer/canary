// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A fresh install under a new HOME writes all four files at the documented
// paths, owner-only, each with the review header; a second start changes
// nothing.
func TestEnsurePolicyFilesFreshInstallUnderHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	set := policyfiles.FileSetFor(nil)
	policies := filepath.Join(home, ".config", "ibkr", "policies")
	want := policyfiles.FileSet{
		Rulebook:     filepath.Join(policies, "rulebook-policy.toml"),
		Protection:   filepath.Join(policies, "protection-policy.toml"),
		Opportunity:  filepath.Join(policies, "opportunity-policy.toml"),
		Constitution: filepath.Join(policies, "risk-policy.toml"),
	}
	if !reflect.DeepEqual(set, want) {
		t.Fatalf("default paths = %+v, want %+v", set, want)
	}
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	first := ensureActions(policyfiles.EnsureFiles(set, policyfiles.EnsureOptions{Release: "v9.9.9", Now: now}))
	for _, name := range []string{policyfiles.FileRulebook, policyfiles.FileProtection, policyfiles.FileOpportunity, policyfiles.FileConstitution} {
		a := first[name]
		if a.Action != policyfiles.ActionCreated || a.Error != "" {
			t.Fatalf("%s: %+v", name, a)
		}
		info, err := os.Stat(a.Path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v err %v", name, info.Mode().Perm(), err)
		}
		if data := readPolicyTestFile(t, a.Path); policyfiles.FileReview(data) != rpc.PolicyReviewUnreviewed || !bytes.Equal(data, templateFor(name, "v9.9.9")) {
			t.Fatalf("%s is not the template:\n%s", name, data)
		}
	}
	if info, err := os.Stat(policies); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("policy directory mode %v err %v", info.Mode().Perm(), err)
	}
	before := map[string][]byte{}
	for name, a := range first {
		before[name] = readPolicyTestFile(t, a.Path)
	}
	for name, a := range ensureActions(policyfiles.EnsureFiles(set, policyfiles.EnsureOptions{Release: "v9.9.10", Now: now.Add(time.Hour)})) {
		if a.Action != policyfiles.ActionUnchanged || len(a.Notes) != 0 || !bytes.Equal(readPolicyTestFile(t, a.Path), before[name]) {
			t.Fatalf("second start touched %s: %+v", name, a)
		}
	}
	if backups, _ := filepath.Glob(filepath.Join(policies, "*.bak-*")); len(backups) != 0 {
		t.Fatalf("an idempotent start left backups: %v", backups)
	}
	// The managers read what was written as the owner's file, unreviewed.
	m := newRulebookPolicyManager(set.Rulebook, time.Minute, time.Now)
	m.reload()
	if _, st := m.Active(); st.Status != rpc.RulebookPolicyStatusActive || st.Source != policyfiles.RulebookSourceFile || st.Review != rpc.PolicyReviewUnreviewed || len(st.Missing) != 0 {
		t.Fatalf("rulebook manager reads %+v", st)
	}
	pm := newProtectionPolicyManager(set.Protection, false, time.Minute, time.Now)
	pm.reload()
	if _, st := pm.Active(); st.Status != rpc.ProtectionPolicyStatusActive || st.Review != rpc.PolicyReviewUnreviewed || st.AutomationPaused {
		t.Fatalf("protection manager reads %+v", st)
	}
	rm := newRiskPolicyManager(set.Constitution, time.Minute, time.Now)
	rm.reload()
	if snap := rm.snapshot(); snap.status != rpc.RiskPolicyStatusActive || snap.review != rpc.PolicyReviewUnreviewed || snap.policy == nil || len(snap.policy.UnapprovedKeys()) == 0 {
		t.Fatalf("constitution manager reads %+v", snap)
	}
}

// A file that does not parse is never replaced, migrated or backed up: the
// policy in force stays and the step says so. Other files are still written.
func TestEnsurePolicyFilesLeavesABrokenFileAlone(t *testing.T) {
	set := policyTestSet(t)
	broken := "kind = \"ibkr.protection_policy\"\npolicy_version = [oops\n"
	writePolicyTestFile(t, set.Protection, broken)
	writePolicyTestFile(t, set.Rulebook, "single_name_watch_pct = 55.0\nsingle_name_act_pct = 50.0\n")
	got := ensureActions(policyfiles.EnsureFiles(set, policyfiles.EnsureOptions{Release: "v9.9.9"}))
	for _, name := range []string{policyfiles.FileProtection, policyfiles.FileRulebook} {
		a := got[name]
		if a.Action != policyfiles.ActionUnreadable || a.Error == "" || !slices.ContainsFunc(a.Notes, func(n string) bool { return strings.Contains(n, "left untouched") }) {
			t.Fatalf("%s: %+v", name, a)
		}
	}
	if string(readPolicyTestFile(t, set.Protection)) != broken {
		t.Fatal("a broken protection file was rewritten")
	}
	if backups, _ := filepath.Glob(filepath.Join(filepath.Dir(set.Protection), "*.bak-*")); len(backups) != 0 {
		t.Fatalf("a broken file was backed up as if migrated: %v", backups)
	}
	if got[policyfiles.FileOpportunity].Action != policyfiles.ActionCreated || got[policyfiles.FileConstitution].Action != policyfiles.ActionCreated {
		t.Fatalf("a broken sibling stopped the others: %+v", got)
	}
	// The protection manager keeps proposing on the embedded default and
	// pauses only automatic submission.
	pm := newProtectionPolicyManager(set.Protection, false, time.Minute, time.Now)
	pm.reload()
	if _, st := pm.Active(); st.Status != rpc.ProtectionPolicyStatusError || !st.AutomationPaused {
		t.Fatalf("broken file status %+v", st)
	}
}

// The daemon runs the ensure step at start and its managers reread what it
// wrote: an absent file that ran on defaults becomes the owner's file.
func TestEnsurePolicyFilesOnStartReloadsTheManagers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	set := policyTestSet(t)
	cfg := &config.Resolved{
		Rulebook:      config.Rulebook{PolicyFile: set.Rulebook},
		AutoTrade:     config.AutoTrade{PolicyFile: set.Protection},
		Opportunities: config.Opportunities{PolicyFile: set.Opportunity},
	}
	var logs bytes.Buffer
	s := &Server{
		cfg:     cfg,
		version: "v9.9.9",
		logger:  NewLogger(&logs, "debug"),
		policies: policyRuntime{
			ensurePolicyFiles:   true,
			protectionPolicies:  newProtectionPolicyManager(set.Protection, false, time.Minute, time.Now),
			rulebookPolicies:    newRulebookPolicyManager(set.Rulebook, time.Minute, time.Now),
			opportunityPolicies: newOpportunityPolicyManager(set.Opportunity, false, time.Minute, time.Now),
		},
	}
	s.policies.protectionPolicies.reload()
	s.policies.rulebookPolicies.reload()
	if _, st := s.policies.rulebookPolicies.Active(); st.Status != rpc.RulebookPolicyStatusDefault {
		t.Fatalf("before start: %+v", st)
	}
	s.ensurePolicyFilesOnStart()
	if _, st := s.policies.rulebookPolicies.Active(); st.Status != rpc.RulebookPolicyStatusActive || st.Review != rpc.PolicyReviewUnreviewed {
		t.Fatalf("rulebook after start: %+v", st)
	}
	if _, st := s.policies.protectionPolicies.Active(); st.Status != rpc.ProtectionPolicyStatusActive || st.Review != rpc.PolicyReviewUnreviewed {
		t.Fatalf("protection after start: %+v", st)
	}
	if _, st := s.policies.opportunityPolicies.Active(); st.Review != rpc.PolicyReviewUnreviewed {
		t.Fatalf("opportunity after start: %+v", st)
	}
	constitution := filepath.Join(home, ".config", "ibkr", "policies", "risk-policy.toml")
	if data := readPolicyTestFile(t, constitution); policyfiles.FileReview(data) != rpc.PolicyReviewUnreviewed {
		t.Fatal("constitution template not written under HOME")
	}
	if !strings.Contains(logs.String(), "policy file rulebook: created "+set.Rulebook) {
		t.Fatalf("start did not log what it wrote:\n%s", logs.String())
	}
	// A server built without the option (every test server) never writes.
	quiet := t.TempDir()
	t.Setenv("HOME", quiet)
	t.Setenv("XDG_CONFIG_HOME", "")
	(&Server{cfg: &config.Resolved{Rulebook: config.Rulebook{PolicyFile: filepath.Join(quiet, "rb.toml")}}, logger: NewLogger(&logs, "debug")}).ensurePolicyFilesOnStart()
	if entries, _ := os.ReadDir(quiet); len(entries) != 0 {
		t.Fatalf("a server without EnsurePolicyFiles wrote %v", entries)
	}
}

// `canary policy show --explain` lists every file with its review state and
// the features waiting for the owner's number.
func TestPolicyFileStatusesNameReviewAndMissingNumbers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	set := policyTestSet(t)
	cfg := &config.Resolved{
		Rulebook:      config.Rulebook{PolicyFile: set.Rulebook},
		AutoTrade:     config.AutoTrade{PolicyFile: set.Protection},
		Opportunities: config.Opportunities{PolicyFile: set.Opportunity},
	}
	s := &Server{
		cfg:     cfg,
		version: "v9.9.9",
		logger:  NewLogger(&bytes.Buffer{}, "error"),
		policies: policyRuntime{
			protectionPolicies:  newProtectionPolicyManager(set.Protection, false, time.Minute, time.Now),
			rulebookPolicies:    newRulebookPolicyManager(set.Rulebook, time.Minute, time.Now),
			opportunityPolicies: newOpportunityPolicyManager(set.Opportunity, false, time.Minute, time.Now),
		},
	}
	policyfiles.EnsureFiles(policyfiles.FileSet{Rulebook: set.Rulebook, Protection: set.Protection, Opportunity: set.Opportunity, Constitution: filepath.Join(home, ".config", "ibkr", "policies", "risk-policy.toml")}, policyfiles.EnsureOptions{Release: "v9.9.9"})
	s.policies.protectionPolicies.reload()
	s.policies.rulebookPolicies.reload()
	s.policies.opportunityPolicies.reload()
	rm := newRiskPolicyManager(policyfiles.DefaultConstitutionPath(), time.Minute, time.Now)
	rm.reload()
	rows := map[string]rpc.PolicyFileStatus{}
	for _, row := range s.policyFileStatuses(rm.snapshot()) {
		rows[row.Policy] = row
	}
	for _, name := range []string{policyfiles.FileRulebook, policyfiles.FileProtection, policyfiles.FileOpportunity, policyfiles.FileConstitution} {
		if rows[name].Review != rpc.PolicyReviewUnreviewed {
			t.Fatalf("%s row = %+v", name, rows[name])
		}
	}
	joined := strings.Join(rows[policyfiles.FileProtection].NeedsYourNumber, " | ")
	if !strings.Contains(joined, "automatic submission") || !strings.Contains(joined, "premium budget governor") {
		t.Fatalf("protection needs = %s", joined)
	}
	joined = strings.Join(rows[policyfiles.FileConstitution].NeedsYourNumber, " | ")
	if !strings.Contains(joined, "capital.declared_risk_capital") || !strings.Contains(joined, "automatic brake release") {
		t.Fatalf("constitution needs = %s", joined)
	}
	if !slices.Contains(rows[policyfiles.FileRulebook].Notes, "no issuer groups declared: every symbol is its own issuer") {
		t.Fatalf("rulebook notes = %v", rows[policyfiles.FileRulebook].Notes)
	}
}

// startWithConstitution runs daemon start's ensure step against a
// constitution under HOME, with the daemon's SQLite authority at db.
func startWithConstitution(t *testing.T, home, db string) string {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	set := policyTestSet(t)
	core := openTestCoreStore(t, db)
	defer core.Close()
	s := &Server{
		cfg: &config.Resolved{
			Rulebook:      config.Rulebook{PolicyFile: set.Rulebook},
			AutoTrade:     config.AutoTrade{PolicyFile: set.Protection},
			Opportunities: config.Opportunities{PolicyFile: set.Opportunity},
		},
		version:   "v9.9.9",
		logger:    NewLogger(&bytes.Buffer{}, "error"),
		coreStore: core,
		policies: policyRuntime{
			ensurePolicyFiles: true,
		},
	}
	s.ensurePolicyFilesOnStart()
	return filepath.Join(home, ".config", "ibkr", "policies", "risk-policy.toml")
}

// The hedge table's presence is the permission to place a hedge. An owner
// who wrote both default tables, and later deletes the hedge table to take
// that permission back, keeps it deleted: no start writes 25 again, though
// no Canary note ever reached the file. The same holds when the owner
// tidied away the note a Canary write left.
func TestADeletedHedgeTableStaysDeletedAcrossStarts(t *testing.T) {
	ownerTables := "\n[mandate.iv_fallback]\nshort_band_pct = 65.0\nmonth_band_pct = 15.0\nlong_band_pct = 8.0\nmeasured_pct = 5.0\nrange_pct = 20.0\n\n[mandate.index_hedge]\nmax_contracts = 4\n"
	for _, tc := range []struct {
		name  string
		start string
		hedge string
	}{
		{"owner wrote both", mandateDefaultsBase() + ownerTables, "[mandate.index_hedge]\nmax_contracts = 4\n"},
		{"canary wrote, note tidied away", mandateDefaultsBase(), "[mandate.index_hedge]\nmax_contracts = 25  # Canary's mandate default\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			db := filepath.Join(t.TempDir(), "state", "daemon.db")
			path := filepath.Join(home, ".config", "ibkr", "policies", "risk-policy.toml")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.start), 0o600); err != nil {
				t.Fatal(err)
			}
			startWithConstitution(t, home, db)
			written := readPolicyTestFile(t, path)
			if !strings.Contains(string(written), tc.hedge) {
				t.Fatalf("first start: hedge table not as expected:\n%s", written)
			}
			var kept []string
			for line := range strings.SplitSeq(strings.Replace(string(written), tc.hedge, "", 1), "\n") {
				if !strings.Contains(line, "mandate defaults of 2026-10-29 written once") {
					kept = append(kept, line)
				}
			}
			deleted := strings.Join(kept, "\n")
			if err := os.WriteFile(path, []byte(deleted), 0o600); err != nil {
				t.Fatal(err)
			}
			// Two starts within one second would share a backup stamp and
			// fail on the second backup, passing for the wrong reason.
			backups, _ := filepath.Glob(path + ".bak-*")
			for _, b := range backups {
				if err := os.Remove(b); err != nil {
					t.Fatal(err)
				}
			}
			startWithConstitution(t, home, db)
			after := readPolicyTestFile(t, path)
			if c := decodeTestConstitution(t, after); c.Mandate.IndexHedge != nil {
				t.Fatalf("a start wrote the deleted hedge table again:\n%s", after)
			}
			if string(after) != deleted {
				t.Fatalf("a start changed the file after the deletion:\n%s", after)
			}
			// `canary policy ensure` has no daemon record: its plan never
			// proposes the defaults, so --apply-plan cannot write them back.
			for _, a := range policyfiles.EnsureFiles(policyfiles.FileSet{Constitution: path}, policyfiles.EnsureOptions{DryRun: true, Release: "v9.9.9"}) {
				if strings.Contains(strings.Join(a.Changes, "\n"), "[mandate.") {
					t.Fatalf("the CLI plan proposes the deleted table: %q", a.Changes)
				}
			}
		})
	}
}

// An install whose record already holds the first batch gains
// [mandate.regime_gate] (50, 50, 1, 2) and [mandate.reduction] (2.0) at the
// next start, once, while the hedge table the owner deleted after the first
// batch stays deleted.
func TestASecondDefaultsBatchWritesOnlyItsOwnTables(t *testing.T) {
	home := t.TempDir()
	db := filepath.Join(t.TempDir(), "state", "daemon.db")
	path := filepath.Join(home, ".config", "ibkr", "policies", "risk-policy.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	start := mandateDefaultsBase() + "\n[mandate.iv_fallback]\nshort_band_pct = 65.0\nmonth_band_pct = 15.0\nlong_band_pct = 8.0\nmeasured_pct = 5.0\nrange_pct = 20.0\n"
	if err := os.WriteFile(path, []byte(start), 0o600); err != nil {
		t.Fatal(err)
	}
	core := openTestCoreStore(t, db)
	raw, _ := json.Marshal(map[string]time.Time{path: time.Date(2026, 10, 29, 7, 6, 0, 0, time.UTC)})
	if _, err := core.CompareAndSwapStateDocument(context.Background(), corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: stateKindMandateDefaults, JSON: raw}); err != nil {
		t.Fatal(err)
	}
	core.Close()

	startWithConstitution(t, home, db)
	written := readPolicyTestFile(t, path)
	c := decodeTestConstitution(t, written)
	if c.Mandate.IndexHedge != nil {
		t.Fatalf("the second batch wrote the first batch's deleted hedge table:\n%s", written)
	}
	b, h, stale, confirm, why := c.Mandate.RegimeGateNumbers()
	if why != "" || b != 50 || h != 50 || stale != 1 || confirm != 2 {
		t.Fatalf("regime gate = %g %g %d %d %q:\n%s", b, h, stale, confirm, why, written)
	}
	if v, ok := c.Mandate.CheapLegGivePct(); !ok || v != 2 {
		t.Fatalf("cheap leg give = %g %v", v, ok)
	}
	if !strings.Contains(string(written), "confirm_closes = 2  # Canary's mandate default, regime gate and reduction") {
		t.Fatalf("the written key lacks its provenance:\n%s", written)
	}

	backups, _ := filepath.Glob(path + ".bak-*")
	for _, b := range backups {
		_ = os.Remove(b)
	}
	startWithConstitution(t, home, db)
	if again := readPolicyTestFile(t, path); string(again) != string(written) {
		t.Fatalf("a second start changed the file:\n%s", again)
	}
}

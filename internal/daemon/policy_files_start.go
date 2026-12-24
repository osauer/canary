// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
)

// What a daemon start does with the policy files: it settles files left in
// the directory used before v3.35.0, writes missing files, migrates existing
// ones after a backup and prunes old backups. It needs the daemon's config,
// its managers and the records it keeps in daemon.db; reading and writing the
// files themselves needs none of these.

const (
	stateKindPolicyDirAdoption = "policy_dir_adoption"
	stateKindMandateDefaults   = "mandate_defaults"
)

// ensurePolicyFilesOnStart runs the ensure step once per daemon start, logs
// every action, and makes the file managers reread what it wrote. It writes
// missing files and applies each existing file's migration after a backup, so
// an upgrade needs no plan. Start
// calls it after the SQLite authority is bound, because a reread journals
// status transitions. A failure is logged and never stops the daemon: an
// absent or broken file never blocks exits, trims or reads.
func (s *Server) ensurePolicyFilesOnStart() {
	if s == nil || !s.policies.ensurePolicyFiles {
		return
	}
	set := PolicyFileSetFor(s.cfg)
	// Adoption comes first: the ensure step then migrates the adopted files
	// like any other, and the mandate-defaults record read below is the one
	// carried over with the risk policy.
	s.adoptLegacyPolicyFilesOnStart(set)
	done, all := s.mandateDefaultsDone(set.Constitution)
	set.WriteMandateDefaults, set.MandateDefaultsDone = !all, done
	actions := EnsurePolicyFiles(set, EnsureOptions{Release: s.version, ApplyMigrations: true, LegacyDirDecided: true})
	if set.WriteMandateDefaults {
		s.recordMandateDefaults(set.Constitution, actions)
	}
	for _, a := range actions {
		line := fmt.Sprintf("policy file %s: %s %s", a.Policy, a.Action, a.Path)
		if a.Backup != "" {
			line += " (backup " + a.Backup + ")"
		}
		if len(a.Changes) > 0 {
			line += "; " + strings.Join(a.Changes, "; ")
		}
		if a.Error != "" {
			line += "; error: " + a.Error
		}
		switch a.Action {
		case PolicyFileFailed, PolicyFileUnreadable:
			s.warnf("%s", line)
		case PolicyFileUnchanged:
			s.logger.Debugf("%s", line)
		default:
			s.logger.Infof("%s", line)
		}
		for _, n := range a.Notes {
			s.logger.Infof("policy file %s: %s", a.Policy, n)
		}
	}
	if s.policies.protectionPolicies != nil {
		s.policies.protectionPolicies.reload()
	}
	if s.policies.rulebookPolicies != nil {
		s.policies.rulebookPolicies.reload()
	}
	if s.policies.opportunityPolicies != nil {
		s.policies.opportunityPolicies.reload()
	}
	if s.policies.riskPolicies != nil {
		s.policies.riskPolicies.reload()
	}
}

// legacyPolicyDirIsOurs says whether this daemon's own record shows it ran on
// the policy files now sitting in the old directory. Only then are they
// adopted. A second daemon given its own config root, which is what the
// directory move was for, has no such record and must not inherit another
// daemon's limits or its permission to send orders.
//
// The record is the journal of risk-policy status events: every risk policy
// and Rulebook policy the daemon activated, by fingerprint. A fingerprint
// equal to that of Canary's own default proves nothing, because every fresh
// daemon has activated the default; an edited file's fingerprint is its own.
// One of the two files is enough: until v3.35.0 all four defaults lived in
// the one directory.
func (s *Server) legacyPolicyDirIsOurs(ctx context.Context, set PolicyFileSet) bool {
	if s == nil || s.coreStore == nil {
		return false
	}
	seen := func(kind, legacy string, fingerprint func([]byte) (string, bool), template []byte) bool {
		if legacy == "" {
			return false
		}
		data, err := os.ReadFile(legacy)
		if err != nil {
			return false
		}
		fp, ok := fingerprint(data)
		if !ok {
			return false
		}
		if def, ok := fingerprint(template); ok && def == fp {
			return false
		}
		found, err := s.coreStore.RiskPolicyFingerprintSeen(ctx, kind, fp)
		return err == nil && found
	}
	constitution := func(data []byte) (string, bool) {
		c, err := parseConstitutionFile(data)
		if err != nil || c == nil {
			return "", false
		}
		return c.FingerprintKey(), true
	}
	rulebook := func(data []byte) (string, bool) {
		read, err := parseRulebookPolicy(data)
		if err != nil {
			return "", false
		}
		return read.policy.FingerprintKey(), true
	}
	return seen("policy_status", legacyPolicyPath(set.Constitution), constitution, constitutionPolicyTemplateFrom(s.version, set.OrderGateSource, set.OrderGateSourceRead)) ||
		seen("rulebook_policy_status", legacyPolicyPath(set.Rulebook), rulebook, RulebookPolicyTemplate(s.version))
}

func (s *Server) loadPolicyDirSettlements(ctx context.Context) (map[string]policyDirSettlement, int64, error) {
	out := map[string]policyDirSettlement{}
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, stateKindPolicyDirAdoption)
	if err != nil || !ok {
		return out, 0, err
	}
	if err := json.Unmarshal(doc.JSON, &out); err != nil {
		return nil, 0, fmt.Errorf("decode policy directory record: %w", err)
	}
	return out, doc.Revision, nil
}

// carryMandateDefaults gives the adopted risk policy the record its original
// had. The record says which default batches a file at a path has had, and
// the start-up migration writes the others. Without it the adopted copy
// would count as never seen: a table the owner deleted on purpose would be
// written again. The new path gets exactly the old path's record, no more,
// so a batch the old file never had is still written.
func (s *Server) carryMandateDefaults(ctx context.Context, oldPath, newPath string) {
	if s == nil || s.coreStore == nil || oldPath == "" || newPath == "" || oldPath == newPath {
		return
	}
	records, revision, err := loadMandateDefaults(ctx, s.coreStore)
	if err != nil {
		s.warnf("carry mandate defaults record: %v", err)
		return
	}
	changed := false
	for _, batch := range mandateDefaultBatchKeys() {
		from, to := mandateDefaultsRecordKey(oldPath, batch), mandateDefaultsRecordKey(newPath, batch)
		switch at, ok := records[from]; {
		case ok && !at.IsZero():
			if !records[to].Equal(at) {
				records[to], changed = at, true
			}
		default:
			if _, had := records[to]; had {
				delete(records, to)
				changed = true
			}
		}
	}
	if !changed {
		return
	}
	raw, err := json.Marshal(records)
	if err == nil {
		_, err = s.coreStore.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: stateKindMandateDefaults, ExpectedRevision: revision, JSON: raw})
	}
	if err != nil {
		s.warnf("carry mandate defaults record: %v", err)
	}
}

// adoptLegacyPolicyFilesOnStart runs before the ensure step, so that the
// adopted files are what it migrates. Each file is settled once and the
// outcome recorded; a failure to read or write the record settles nothing,
// so no file is changed without a record that it was.
func (s *Server) adoptLegacyPolicyFilesOnStart(set PolicyFileSet) {
	if s == nil || s.coreStore == nil {
		return
	}
	ctx := context.Background()
	settled, revision, err := s.loadPolicyDirSettlements(ctx)
	if err != nil {
		s.warnf("policy directory record unreadable, old policy files left alone: %v", err)
		return
	}
	pending := false
	for _, path := range []string{set.Rulebook, set.Protection, set.Opportunity, set.Constitution} {
		if _, done := settled[path]; !done && legacyPolicyPath(path) != "" {
			pending = true
		}
	}
	if !pending || !s.legacyPolicyDirIsOurs(ctx, set) {
		return
	}
	// The files are settled, then the record is written. If that write
	// fails the next start looks again and finds each adopted file equal to
	// its twin, which it records as the same.
	actions, outcomes := adoptLegacyPolicyFiles(set, s.version, time.Now(), settled)
	maps.Copy(settled, outcomes)
	raw, err := json.Marshal(settled)
	if err == nil {
		_, err = s.coreStore.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: stateKindPolicyDirAdoption, ExpectedRevision: revision, JSON: raw})
	}
	if err != nil {
		s.warnf("policy directory record not written; the old policy files will be looked at again at the next start: %v", err)
	}
	for _, a := range actions {
		if a.Action == PolicyFileUnchanged && len(a.Notes) == 0 {
			continue // identical files: settled, nothing to say
		}
		line := fmt.Sprintf("policy file %s: %s %s", a.Policy, a.Action, a.Path)
		if a.Backup != "" {
			line += " (backup " + a.Backup + ")"
		}
		if a.Error != "" {
			line += "; error: " + a.Error
		}
		if len(a.Notes) > 0 {
			line += "; " + strings.Join(a.Notes, "; ")
		}
		// Said once, at the start that settled it: limits came back into
		// force, or two files disagree.
		s.warnf("%s", line)
		if a.Policy == PolicyFileConstitution && a.Action == PolicyFileAdopted {
			s.carryMandateDefaults(ctx, legacyPolicyPath(set.Constitution), set.Constitution)
		}
	}
}

// policyDirNotes are the standing notes for `canary policy show --explain`:
// a file kept beside a different one in the old directory says so for as
// long as that old file is there.
func (s *Server) policyDirNotes(ctx context.Context) map[string]string {
	out := map[string]string{}
	if s == nil || s.coreStore == nil {
		return out
	}
	settled, _, err := s.loadPolicyDirSettlements(ctx)
	if err != nil {
		return out
	}
	for path, settlement := range settled {
		if note := settlement.standingNote(); note != "" {
			out[path] = note
		}
	}
	return out
}

// mandateDefaultsDone reads the daemon's record of which default batches
// the constitution at path already had, and whether it had all of them. An
// unreadable record counts as all done: writing the hedge table hands out a
// permission, so a doubt keeps it unwritten. A server without the SQLite
// authority (a test server) has no record and relies on the file's notes.
func (s *Server) mandateDefaultsDone(path string) (done []string, all bool) {
	if s.coreStore == nil || path == "" {
		return nil, false
	}
	records, _, err := loadMandateDefaults(context.Background(), s.coreStore)
	if err != nil {
		s.warnf("mandate defaults record unreadable, nothing written: %v", err)
		return nil, true
	}
	for _, batch := range mandateDefaultBatchKeys() {
		if !records[mandateDefaultsRecordKey(path, batch)].IsZero() {
			done = append(done, batch)
		}
	}
	return done, len(done) == len(mandateDefaultBatchKeys())
}

// recordMandateDefaults records every batch for the constitution at path
// once daemon start has seen it with an active [mandate] and its ensure step
// did not fail: from then on each batch was either written or found
// written. A batch recorded before keeps its first time.
func (s *Server) recordMandateDefaults(path string, actions []PolicyFileAction) {
	if s.coreStore == nil || path == "" {
		return
	}
	for _, a := range actions {
		if a.Policy == PolicyFileConstitution && (a.Action == PolicyFileFailed || a.Action == PolicyFileUnreadable) {
			return
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var c risk.Constitution
	if _, err := toml.Decode(string(data), &c); err != nil || c.Mandate == nil || parseTOMLDoc(data).headerLine("mandate") < 0 {
		return
	}
	ctx := context.Background()
	records, revision, err := loadMandateDefaults(ctx, s.coreStore)
	if err != nil {
		s.warnf("record mandate defaults: %v", err)
		return
	}
	for _, batch := range mandateDefaultBatchKeys() {
		if key := mandateDefaultsRecordKey(path, batch); records[key].IsZero() {
			records[key] = time.Now().UTC()
		}
	}
	raw, err := json.Marshal(records)
	if err == nil {
		_, err = s.coreStore.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: stateKindMandateDefaults, ExpectedRevision: revision, JSON: raw})
	}
	if err != nil {
		s.warnf("record mandate defaults: %v", err)
	}
}

func loadMandateDefaults(ctx context.Context, core *corestore.Store) (map[string]time.Time, int64, error) {
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, stateKindMandateDefaults)
	if err != nil || !ok {
		return map[string]time.Time{}, 0, err
	}
	records := map[string]time.Time{}
	if err := json.Unmarshal(doc.JSON, &records); err != nil {
		return nil, 0, fmt.Errorf("decode mandate defaults record: %w", err)
	}
	return records, doc.Revision, nil
}

// prunePolicyBackupsAfterStart runs the retention rule for every policy file
// once the daemon is serving. It runs after the serving marker on purpose: a
// start that fails keeps every backup it might need. Only the daemon that
// materialises the policy files (ensurePolicyFiles) prunes them, so there is
// exactly one writer, the same one that made the backups.
func (s *Server) prunePolicyBackupsAfterStart() {
	if s == nil || !s.policies.ensurePolicyFiles {
		return
	}
	set := PolicyFileSetFor(s.cfg)
	now := time.Now()
	var removed int
	var bytes int64
	for _, path := range []string{set.Rulebook, set.Protection, set.Opportunity, set.Constitution} {
		n, b, err := prunePolicyBackups(path, now)
		removed += n
		bytes += b
		if err != nil {
			s.warnf("policy backups: %s: %v", filepath.Base(path), err)
		}
	}
	if removed == 0 {
		return
	}
	s.logger.Infof("policy backups: removed %d older than %d days (%s); the newest %d of each file and every younger backup stay",
		removed, int(policyBackupMaxAge.Hours()/24), formatBackupBytes(bytes), policyBackupKeep)
}

func formatBackupBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d B", n)
}

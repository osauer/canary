// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
)

// An install with an active [mandate] gains the volatility fallback and the
// index hedge's contract cap at daemon start, so an option without its own
// volatility no longer blinds the verdict and the Reduce hedge can be placed
// when the trader asks for it. The bands come from one week of recorded
// chains; the hedge cap is 25 contracts. Canary writes each table once, and a
// table the owner deletes after it stays deleted: the hedge table's presence
// is the permission to place a hedge. The once is daemon state
// (stateKindMandateDefaults), recorded at the first start that sees the file
// with an active [mandate], whether it wrote a table or found both written by
// the owner. The closing note a write leaves in the file is kept for the
// reader and still honoured, but it cannot be the record alone: a file whose
// tables the owner wrote never gets one, and a comment is the owner's to
// delete.
//
// The second batch is [mandate.regime_gate] and [mandate.reduction], written
// once in the same way and recorded under their own key, so a table of the
// first batch the owner deleted is never written again by the second.
//
// The third: the two numbers that step an unfilled cut toward the bid join
// [mandate.reduction] where the file writes that table. They are keys of a
// later batch in a table of an earlier one, so the batch adds each key the
// table lacks and never the table: one the owner deleted stays deleted, and
// a key the owner commented out stays out.
//
// Each batch's source is the comment Canary writes beside its keys and must
// differ from every other batch's, because the migration trailer finds a
// batch by it. The notes and batch keys keep their dates: the note is a
// marker read back from existing files and the key names the daemon's record,
// so changing either would write a batch twice.
const (
	mandateDefaultsSource = "Canary's mandate default"
	mandateDefaultsNote   = "mandate defaults of 2026-10-29 written once"

	stateKindMandateDefaults = "mandate_defaults"
)

type mandateDefaultTable struct {
	table string
	keys  [][2]string
	// into adds the keys to a table the file already writes, and writes
	// nothing where the table is absent.
	into bool
}

// mandateDefaultsBatch is one batch of default tables. key names the batch
// in the daemon's record ("" is the first, recorded under the path alone).
type mandateDefaultsBatch struct {
	key, source, note string
	tables            []mandateDefaultTable
}

var mandateDefaultBatches = []mandateDefaultsBatch{
	{"", mandateDefaultsSource, mandateDefaultsNote, []mandateDefaultTable{
		{table: "mandate.iv_fallback", keys: [][2]string{{"short_band_pct", "65.0"}, {"month_band_pct", "15.0"}, {"long_band_pct", "8.0"}, {"measured_pct", "5.0"}, {"range_pct", "20.0"}}},
		{table: "mandate.index_hedge", keys: [][2]string{{"max_contracts", "25"}}},
	}},
	{"2026-11-03", "Canary's mandate default, regime gate and reduction", "mandate defaults of 2026-11-03 written once", []mandateDefaultTable{
		{table: "mandate.regime_gate", keys: [][2]string{{"breadth_min_pct", "50.0"}, {"half_scale_pct", "50.0"}, {"stale_after_sessions", "1"}, {"confirm_closes", "2"}}},
		{table: "mandate.reduction", keys: [][2]string{{"cheap_leg_give_pct_of_loss", "2.0"}}},
	}},
	{"2026-11-17", "Canary's mandate default, unfilled cut steps", "mandate defaults of 2026-11-17 written once", []mandateDefaultTable{
		{table: "mandate.reduction", keys: [][2]string{{"unfilled_step_after_minutes", "10"}, {"unfilled_steps", "2"}}, into: true},
	}},
}

// mandateDefaultsRecordKey is the batch's key in the daemon's record.
func mandateDefaultsRecordKey(path, batch string) string {
	if batch == "" {
		return path
	}
	return path + "|" + batch
}

// migrateConstitutionMandateDefaults writes each default table the file
// lacks, uncommenting a commented-out proposal in place when nothing active
// sits under it, and raises policy_version when raise is set. A table the
// owner wrote is never touched, nor one the owner commented out with other
// values than the proposal's. write is false unless the daemon's record says
// this file has not had every batch; done names the batches it has had.
func migrateConstitutionMandateDefaults(doc *tomlDoc, c risk.Constitution, data string, raise, write bool, done []string) []string {
	if !write || c.Mandate == nil || doc.headerLine("mandate") < 0 {
		return nil
	}
	m := c.Mandate
	present := map[string]bool{"mandate.iv_fallback": m.IVFallback != nil, "mandate.index_hedge": m.IndexHedge != nil,
		"mandate.regime_gate": m.RegimeGate != nil, "mandate.reduction": m.Reduction != nil}
	var changes []string
	for _, b := range mandateDefaultBatches {
		if slices.Contains(done, b.key) || strings.Contains(data, b.note) {
			continue
		}
		for _, t := range b.tables {
			if t.into {
				if doc.headerLine(t.table) < 0 {
					continue
				}
				var lines []string
				for _, kv := range t.keys {
					if _, written := doc.find(t.table, kv[0]); written || doc.commentedKey(t.table, kv[0]) {
						continue
					}
					lines = append(lines, kv[0]+" = "+kv[1]+"  # "+b.source)
					changes = append(changes, fmt.Sprintf("write [%s].%s = %s (%s)", t.table, kv[0], kv[1], b.source))
				}
				if len(lines) > 0 {
					doc.insert(t.table, lines)
				}
				continue
			}
			if present[t.table] || doc.headerLine(t.table) >= 0 || doc.commentedTableDiffers(t.table, t.keys) {
				continue
			}
			if !doc.uncommentTableHeader(t.table) {
				doc.addTable(t.table)
			}
			var lines []string
			for _, kv := range t.keys {
				doc.dropCommentedKey(t.table, kv[0])
				lines = append(lines, kv[0]+" = "+kv[1]+"  # "+b.source)
				changes = append(changes, fmt.Sprintf("write [%s].%s = %s (%s)", t.table, kv[0], kv[1], b.source))
			}
			doc.insert(t.table, lines)
		}
	}
	if len(changes) > 0 && raise {
		next := c.PolicyVersion + 1
		doc.set("", "policy_version", strconv.Itoa(next), nil)
		changes = append(changes, fmt.Sprintf("raise policy_version %d -> %d so the daemon adopts the mandate defaults", c.PolicyVersion, next))
	}
	return changes
}

// uncommentTableHeader turns a "# [table]" line into the header when no
// active key sits between it and the next header, so uncommenting adopts no
// key of another table. It reports whether it did.
func (d *tomlDoc) uncommentTableHeader(table string) bool {
	for i, line := range d.lines {
		if strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "#")) != "["+table+"]" || !strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, next := range d.lines[i+1:] {
			if tomlHeaderRe.MatchString(next) {
				break
			}
			if tomlKeyRe.MatchString(next) {
				return false
			}
		}
		d.lines[i] = "[" + table + "]"
		return true
	}
	return false
}

// commentedTableDiffers reports whether a "# [table]" block carries a
// commented key the proposal lacks or a value other than the proposal's:
// the owner's own table, switched off, which Canary leaves as it is. The
// block ends at the next header, written or commented.
func (d *tomlDoc) commentedTableDiffers(table string, proposal [][2]string) bool {
	commented := func(line string) (string, bool) {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "#")
		return strings.TrimSpace(rest), ok
	}
	for i, line := range d.lines {
		if text, ok := commented(line); !ok || text != "["+table+"]" {
			continue
		}
		for _, next := range d.lines[i+1:] {
			text, ok := commented(next)
			if tomlHeaderRe.MatchString(next) || (ok && tomlHeaderRe.MatchString(text)) {
				break
			}
			m := tomlKeyRe.FindStringSubmatch(text)
			if !ok || m == nil {
				continue
			}
			value, _, _ := strings.Cut(strings.TrimSpace(text[len(m[0]):]), "#")
			j := slices.IndexFunc(proposal, func(kv [2]string) bool { return kv[0] == m[1] })
			if j < 0 || !sameTOMLNumber(strings.TrimSpace(value), proposal[j][1]) {
				return true
			}
		}
		return false
	}
	return false
}

func sameTOMLNumber(a, b string) bool {
	x, errA := strconv.ParseFloat(a, 64)
	y, errB := strconv.ParseFloat(b, 64)
	return errA == nil && errB == nil && x == y
}

// commentedKeyLine is the line of a "# key = value" in table's written
// block, or -1.
func (d *tomlDoc) commentedKeyLine(table, key string) int {
	header := d.headerLine(table)
	if header < 0 {
		return -1
	}
	for i := header + 1; i < len(d.lines) && !tomlHeaderRe.MatchString(d.lines[i]); i++ {
		text := strings.TrimSpace(d.lines[i])
		if rest, ok := strings.CutPrefix(text, "#"); ok {
			if m := tomlKeyRe.FindStringSubmatch(strings.TrimSpace(rest)); m != nil && m[1] == key {
				return i
			}
		}
	}
	return -1
}

// commentedKey reports a key the owner commented out in a written table.
func (d *tomlDoc) commentedKey(table, key string) bool {
	return d.commentedKeyLine(table, key) >= 0
}

// dropCommentedKey removes a "# key = value" line in table's block, the
// commented proposal the written key replaces.
func (d *tomlDoc) dropCommentedKey(table, key string) {
	if i := d.commentedKeyLine(table, key); i >= 0 {
		d.lines = append(d.lines[:i], d.lines[i+1:]...)
	}
}

// mandateDefaultsPreserved reports whether a default table the file wrote
// before keeps every value after.
func mandateDefaultsPreserved(before, after *risk.ConstitutionMandate) bool {
	if before == nil {
		return true
	}
	if after == nil {
		return false
	}
	return (before.IVFallback == nil || reflect.DeepEqual(before.IVFallback, after.IVFallback)) &&
		(before.IndexHedge == nil || reflect.DeepEqual(before.IndexHedge, after.IndexHedge)) &&
		(before.RegimeGate == nil || reflect.DeepEqual(before.RegimeGate, after.RegimeGate)) &&
		(before.Reduction == nil || after.Reduction != nil &&
			writtenKept(before.Reduction.CheapLegGivePctOfLoss, after.Reduction.CheapLegGivePctOfLoss) &&
			writtenKept(before.Reduction.UnfilledStepAfterMinutes, after.Reduction.UnfilledStepAfterMinutes) &&
			writtenKept(before.Reduction.UnfilledSteps, after.Reduction.UnfilledSteps))
}

// writtenKept reports that a key written before keeps its value after; a key
// unwritten before may be written.
func writtenKept[T comparable](before, after *T) bool {
	return before == nil || after != nil && *before == *after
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
	for _, b := range mandateDefaultBatches {
		if !records[mandateDefaultsRecordKey(path, b.key)].IsZero() {
			done = append(done, b.key)
		}
	}
	return done, len(done) == len(mandateDefaultBatches)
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
	for _, b := range mandateDefaultBatches {
		if key := mandateDefaultsRecordKey(path, b.key); records[key].IsZero() {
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

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyedit

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Files is one read of the two files these settings edit: the protection
// policy file (its bytes and revision, its state against the policy Canary
// runs, the parsed file when it parses, and the keys it writes, legacy places
// counting at the new ones) and, under Con, the risk constitution. Revision
// names both files' bytes.
type Files struct {
	Path     string
	Data     []byte
	Revision string
	state    string
	Message  string
	legacy   bool
	File     policyfiles.Protection
	defined  map[string]bool
	InForce  policyfiles.Protection
	Con      Constitution
}

// Constitution is the risk constitution as these settings read
// it. present is false while no constitution manager runs, and the order
// limits are then out of scope. file is nil when the file is missing or
// refused; inForce is the policy the manager runs, nil when none does.
type Constitution struct {
	Present  bool
	Path     string
	Data     []byte
	revision string
	state    string
	Message  string
	File     *risk.Constitution
	defined  map[string]bool
	InForce  *risk.Constitution
}

// Writable reports whether a save may write the protection file: Canary runs
// it as written, or adopts it at its next reread.
func (r Files) Writable() bool {
	return r.state == rpc.CashPolicyFileOK || r.state == rpc.CashPolicyFileAhead
}

// Writable reports the same for the constitution.
func (c Constitution) Writable() bool {
	return c.Present && c.File != nil && (c.state == rpc.CashPolicyFileOK || c.state == rpc.CashPolicyFileAhead)
}

// view is what the settings show: each file when a save may write it, else
// the policy in force.
func (r Files) view() state {
	st := state{p: r.InForce}
	if r.Writable() {
		st.p = r.File
	}
	if r.Con.Present {
		st.c = r.Con.InForce
		if r.Con.Writable() {
			st.c = r.Con.File
		}
	}
	return st
}

// definedKey reports whether the viewed file writes a key.
func (r Files) definedKey(key string) bool {
	if strings.HasPrefix(key, risk.OrderLimitsTable+".") {
		if r.Con.Writable() {
			return r.Con.defined[key]
		}
		return definedIn(state{c: r.Con.InForce})(key)
	}
	if r.Writable() {
		return r.defined[key]
	}
	return definedIn(state{p: r.InForce})(key)
}

// ReadProtection reads the protection policy file and states it against
// the policy in force. adopted says whether that policy came from the file, and
// within how soon the daemon rereads it (", within 30 seconds", or empty).
func ReadProtection(path string, active policyfiles.Protection, adopted func() bool, within string) Files {
	r := Files{Path: path, InForce: active, Revision: "none"}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		r.state, r.Message = rpc.CashPolicyFileMissing, "there is no protection policy file yet; Canary writes it at its next start"
		return r
	case err != nil:
		r.state, r.Message = rpc.CashPolicyFileRefused, err.Error()
		return r
	}
	r.Data, r.Revision = data, Digest(data)
	p, _, err := policyfiles.ParseProtection(data)
	if err != nil {
		r.state, r.Message = rpc.CashPolicyFileRefused, err.Error()
		return r
	}
	var raw map[string]any
	md, _ := toml.Decode(string(data), &raw)
	r.File, r.defined, r.legacy = p, policyfiles.DefinedKeys(data), md.IsDefined("buckets", "cash_sweep")
	switch {
	case p.PolicyVersion == active.PolicyVersion && policyfiles.SameEffective(policyfiles.EffectiveProtectionFingerprint(p), policyfiles.EffectiveProtectionFingerprint(active)):
		r.state = rpc.CashPolicyFileOK
	case p.PolicyVersion > active.PolicyVersion || !adopted():
		r.state = rpc.CashPolicyFileAhead
		r.Message = fmt.Sprintf("the file holds version %d; Canary runs version %d and adopts the file at its next reread%s", p.PolicyVersion, active.PolicyVersion, within)
	default:
		r.state = rpc.CashPolicyFileDrift
		r.Message = fmt.Sprintf("the file was edited without raising policy_version, so Canary keeps version %d in force and has not adopted the edits", active.PolicyVersion)
	}
	return r
}

// ReadConstitution reads the risk constitution beside the protection file and
// states it against the policy in force. The read's revision then names both
// files.
func (r *Files) ReadConstitution(path string, active *risk.Constitution, reloadInterval time.Duration) {
	r.Con = readConstitutionFile(path, active, reloadInterval)
	r.Revision += "+" + r.Con.revision
}

func readConstitutionFile(path string, active *risk.Constitution, reloadInterval time.Duration) Constitution {
	c := Constitution{Present: true, Path: path, InForce: active, revision: "none"}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		c.state, c.Message = rpc.CashPolicyFileMissing, "there is no risk policy file yet; Canary writes it at its next start"
		return c
	case err != nil:
		c.state, c.Message = rpc.CashPolicyFileRefused, err.Error()
		return c
	}
	c.Data, c.revision = data, Digest(data)
	parsed, err := policyfiles.ParseConstitution(data)
	if err != nil {
		c.state, c.Message = rpc.CashPolicyFileRefused, err.Error()
		return c
	}
	c.File, c.defined = parsed, policyfiles.DefinedKeys(data)
	within := ", within " + Duration(reloadInterval)
	switch {
	case active == nil:
		c.state = rpc.CashPolicyFileAhead
		c.Message = fmt.Sprintf("the file holds version %d; Canary runs no risk policy yet and adopts the file at its next reread%s", parsed.PolicyVersion, within)
	case parsed.PolicyVersion == active.PolicyVersion && parsed.EffectiveFingerprintKey() == active.EffectiveFingerprintKey():
		c.state = rpc.CashPolicyFileOK
	case parsed.PolicyVersion > active.PolicyVersion:
		c.state = rpc.CashPolicyFileAhead
		c.Message = fmt.Sprintf("the file holds version %d; Canary runs version %d and adopts the file at its next reread%s", parsed.PolicyVersion, active.PolicyVersion, within)
	default:
		c.state = rpc.CashPolicyFileDrift
		c.Message = fmt.Sprintf("the file was edited without raising policy_version, so Canary keeps version %d in force and has not adopted the edits", active.PolicyVersion)
	}
	return c
}

// Snapshot is what the files say, as policy.cash.get answers it: every
// setting with its value, source and fact, and the presets. The caller adds
// what only the daemon knows.
func (r Files) Snapshot(b Book) rpc.CashPolicySnapshot {
	view := r.view()
	facts, sections := factsOf(view.p, b)
	sections.Leveling.Present, sections.Sweep.Present = view.p.Cash.Leveling != nil, view.p.Cash.Sweep != nil
	currencies := b.currencies(view.p)
	rows, ratesThrough := currencyRows(view.p, b, currencies)
	out := rpc.CashPolicySnapshot{Revision: r.Revision, Path: r.Path, FileState: r.state, Message: r.Message, LegacyLayout: r.legacy,
		PolicyVersion: r.File.PolicyVersion, InForceVersion: r.InForce.PolicyVersion, Writable: r.Writable(), AsOf: b.At, BaseCurrency: b.Base,
		Sections: sections, Settings: settingRows(view, r.definedKey, currencies, facts), Currencies: rows,
		RatesSource: rpc.CashInterestSourceFlexTiers, RatesThrough: ratesThrough, Findings: []rpc.CashPolicyFinding{}}
	window := r.InForce.Cash.ConfirmationDuration()
	out.ConfirmationWindowSeconds, out.Confirmation = int64(window/time.Second), confirmationSentence(window)
	if r.Con.Present {
		con := &rpc.CashPolicyFile{Path: r.Con.Path, FileState: r.Con.state, Message: r.Con.Message, Writable: r.Con.Writable()}
		if r.Con.File != nil {
			con.PolicyVersion = r.Con.File.PolicyVersion
		}
		if r.Con.InForce != nil {
			con.InForceVersion = r.Con.InForce.PolicyVersion
		}
		out.Constitution = con
	}
	preset := r.Preset()
	out.Preset = &preset
	out.Presets = presetOptions(view, b)
	return out
}

// Preset derives the stance of one read: from each file when a save may
// write it, else from the policy in force, with a note naming the file in
// another state.
func (r Files) Preset() rpc.CashPolicyPreset {
	var notes []string
	if !r.Writable() {
		notes = append(notes, "the cash settings are compared from the policy in force ("+nonEmpty(r.Message, r.state)+")")
	}
	if r.Con.Present && !r.Con.Writable() {
		notes = append(notes, "the order caps are compared from the policy in force ("+nonEmpty(r.Con.Message, r.Con.state)+")")
	}
	return stanceOf(presetTables(), coveredValues(r.view()), notes...)
}

// confirmationSentence says what [cash] confirmation_window in
// force means for a save from Desk; the file decides it.
func confirmationSentence(window time.Duration) string {
	if window <= 0 {
		return "Every save asks your passkey or companion. You can allow a few minutes without asking in Canary's protection policy file (confirmation_window in [cash])."
	}
	d := Duration(window)
	return "For " + d + " after your passkey or companion confirms a save, further saves from the same Desk console that let no more reach the broker need no new confirmation. You can change the " + d + " in Canary's protection policy file (confirmation_window in [cash]). A change to an order cap always asks your device."
}

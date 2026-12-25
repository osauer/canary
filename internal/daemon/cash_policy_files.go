// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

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

// cashPolicyRead is one read of the two files these settings edit: the
// protection policy file (its bytes and revision, its state against the
// policy Canary runs, the parsed file when it parses, and the keys it writes,
// legacy places counting at the new ones) and, under con, the risk
// constitution. revision names both files' bytes.
type cashPolicyRead struct {
	path     string
	data     []byte
	revision string
	state    string
	message  string
	legacy   bool
	file     policyfiles.Protection
	defined  map[string]bool
	inForce  policyfiles.Protection
	con      cashPolicyConstitutionRead
}

// cashPolicyConstitutionRead is the risk constitution as these settings read
// it. present is false while no constitution manager runs, and the order
// limits are then out of scope. file is nil when the file is missing or
// refused; inForce is the policy the manager runs, nil when none does.
type cashPolicyConstitutionRead struct {
	present  bool
	path     string
	data     []byte
	revision string
	state    string
	message  string
	file     *risk.Constitution
	defined  map[string]bool
	inForce  *risk.Constitution
}

// writable reports whether a save may write the protection file: Canary runs
// it as written, or adopts it at its next reread.
func (r cashPolicyRead) writable() bool {
	return r.state == rpc.CashPolicyFileOK || r.state == rpc.CashPolicyFileAhead
}

// writable reports the same for the constitution.
func (c cashPolicyConstitutionRead) writable() bool {
	return c.present && c.file != nil && (c.state == rpc.CashPolicyFileOK || c.state == rpc.CashPolicyFileAhead)
}

// view is what the settings show: each file when a save may write it, else
// the policy in force.
func (r cashPolicyRead) view() cashPolicyState {
	st := cashPolicyState{p: r.inForce}
	if r.writable() {
		st.p = r.file
	}
	if r.con.present {
		st.c = r.con.inForce
		if r.con.writable() {
			st.c = r.con.file
		}
	}
	return st
}

// definedKey reports whether the viewed file writes a key.
func (r cashPolicyRead) definedKey(key string) bool {
	if strings.HasPrefix(key, risk.OrderLimitsTable+".") {
		if r.con.writable() {
			return r.con.defined[key]
		}
		return cashPolicyDefinedIn(cashPolicyState{c: r.con.inForce})(key)
	}
	if r.writable() {
		return r.defined[key]
	}
	return cashPolicyDefinedIn(cashPolicyState{p: r.inForce})(key)
}

// readProtectionFile reads the protection policy file and states it against
// the policy in force. adopted says whether that policy came from the file, and
// within how soon the daemon rereads it (", within 30 seconds", or empty).
func readProtectionFile(path string, active policyfiles.Protection, adopted func() bool, within string) cashPolicyRead {
	r := cashPolicyRead{path: path, inForce: active, revision: "none"}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		r.state, r.message = rpc.CashPolicyFileMissing, "there is no protection policy file yet; Canary writes it at its next start"
		return r
	case err != nil:
		r.state, r.message = rpc.CashPolicyFileRefused, err.Error()
		return r
	}
	r.data, r.revision = data, cashPolicyDigest(data)
	p, _, err := policyfiles.ParseProtection(data)
	if err != nil {
		r.state, r.message = rpc.CashPolicyFileRefused, err.Error()
		return r
	}
	var raw map[string]any
	md, _ := toml.Decode(string(data), &raw)
	r.file, r.defined, r.legacy = p, policyfiles.DefinedKeys(data), md.IsDefined("buckets", "cash_sweep")
	switch {
	case p.PolicyVersion == active.PolicyVersion && policyfiles.SameEffective(policyfiles.EffectiveProtectionFingerprint(p), policyfiles.EffectiveProtectionFingerprint(active)):
		r.state = rpc.CashPolicyFileOK
	case p.PolicyVersion > active.PolicyVersion || !adopted():
		r.state = rpc.CashPolicyFileAhead
		r.message = fmt.Sprintf("the file holds version %d; Canary runs version %d and adopts the file at its next reread%s", p.PolicyVersion, active.PolicyVersion, within)
	default:
		r.state = rpc.CashPolicyFileDrift
		r.message = fmt.Sprintf("the file was edited without raising policy_version, so Canary keeps version %d in force and has not adopted the edits", active.PolicyVersion)
	}
	return r
}

// readConstitution reads the risk constitution beside the protection file and
// states it against the policy in force. The read's revision then names both
// files.
func (r *cashPolicyRead) readConstitution(path string, active *risk.Constitution, reloadInterval time.Duration) {
	r.con = readConstitutionFile(path, active, reloadInterval)
	r.revision += "+" + r.con.revision
}

func readConstitutionFile(path string, active *risk.Constitution, reloadInterval time.Duration) cashPolicyConstitutionRead {
	c := cashPolicyConstitutionRead{present: true, path: path, inForce: active, revision: "none"}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		c.state, c.message = rpc.CashPolicyFileMissing, "there is no risk policy file yet; Canary writes it at its next start"
		return c
	case err != nil:
		c.state, c.message = rpc.CashPolicyFileRefused, err.Error()
		return c
	}
	c.data, c.revision = data, cashPolicyDigest(data)
	parsed, err := policyfiles.ParseConstitution(data)
	if err != nil {
		c.state, c.message = rpc.CashPolicyFileRefused, err.Error()
		return c
	}
	c.file, c.defined = parsed, policyfiles.DefinedKeys(data)
	within := ", within " + cashPolicyDuration(reloadInterval)
	switch {
	case active == nil:
		c.state = rpc.CashPolicyFileAhead
		c.message = fmt.Sprintf("the file holds version %d; Canary runs no risk policy yet and adopts the file at its next reread%s", parsed.PolicyVersion, within)
	case parsed.PolicyVersion == active.PolicyVersion && parsed.EffectiveFingerprintKey() == active.EffectiveFingerprintKey():
		c.state = rpc.CashPolicyFileOK
	case parsed.PolicyVersion > active.PolicyVersion:
		c.state = rpc.CashPolicyFileAhead
		c.message = fmt.Sprintf("the file holds version %d; Canary runs version %d and adopts the file at its next reread%s", parsed.PolicyVersion, active.PolicyVersion, within)
	default:
		c.state = rpc.CashPolicyFileDrift
		c.message = fmt.Sprintf("the file was edited without raising policy_version, so Canary keeps version %d in force and has not adopted the edits", active.PolicyVersion)
	}
	return c
}

// snapshot is what the files say, as policy.cash.get answers it: every
// setting with its value, source and fact, and the presets. The caller adds
// what only the daemon knows.
func (r cashPolicyRead) snapshot(b cashPolicyBook) rpc.CashPolicySnapshot {
	view := r.view()
	facts, sections := cashPolicyFacts(view.p, b)
	sections.Leveling.Present, sections.Sweep.Present = view.p.Cash.Leveling != nil, view.p.Cash.Sweep != nil
	currencies := b.currencies(view.p)
	rows, ratesThrough := cashPolicyCurrencyRows(view.p, b, currencies)
	out := rpc.CashPolicySnapshot{Revision: r.revision, Path: r.path, FileState: r.state, Message: r.message, LegacyLayout: r.legacy,
		PolicyVersion: r.file.PolicyVersion, InForceVersion: r.inForce.PolicyVersion, Writable: r.writable(), AsOf: b.at, BaseCurrency: b.base,
		Sections: sections, Settings: cashPolicySettingsFor(view, r.definedKey, currencies, facts), Currencies: rows,
		RatesSource: rpc.CashInterestSourceFlexTiers, RatesThrough: ratesThrough, Findings: []rpc.CashPolicyFinding{}}
	window := r.inForce.Cash.ConfirmationDuration()
	out.ConfirmationWindowSeconds, out.Confirmation = int64(window/time.Second), cashPolicyConfirmationSentence(window)
	if r.con.present {
		con := &rpc.CashPolicyFile{Path: r.con.path, FileState: r.con.state, Message: r.con.message, Writable: r.con.writable()}
		if r.con.file != nil {
			con.PolicyVersion = r.con.file.PolicyVersion
		}
		if r.con.inForce != nil {
			con.InForceVersion = r.con.inForce.PolicyVersion
		}
		out.Constitution = con
	}
	preset := r.preset()
	out.Preset = &preset
	out.Presets = cashPolicyPresetOptions(view, b)
	return out
}

// preset derives the stance of one read: from each file when a save may
// write it, else from the policy in force, with a note naming the file in
// another state.
func (r cashPolicyRead) preset() rpc.CashPolicyPreset {
	var notes []string
	if !r.writable() {
		notes = append(notes, "the cash settings are compared from the policy in force ("+nonEmptyString(r.message, r.state)+")")
	}
	if r.con.present && !r.con.writable() {
		notes = append(notes, "the order caps are compared from the policy in force ("+nonEmptyString(r.con.message, r.con.state)+")")
	}
	return cashPolicyStance(cashPolicyPresetTables(), cashPolicyCoveredValues(r.view()), notes...)
}

// cashPolicyConfirmationSentence says what [cash] confirmation_window in
// force means for a save from Desk; the file decides it.
func cashPolicyConfirmationSentence(window time.Duration) string {
	if window <= 0 {
		return "Every save asks your passkey or companion. You can allow a few minutes without asking in Canary's protection policy file (confirmation_window in [cash])."
	}
	d := cashPolicyDuration(window)
	return "For " + d + " after your passkey or companion confirms a save, further saves from the same Desk console that let no more reach the broker need no new confirmation. You can change the " + d + " in Canary's protection policy file (confirmation_window in [cash]). A change to an order cap always asks your device."
}

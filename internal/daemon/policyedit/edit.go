// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyedit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// edit is one change a draft makes: the key in scope, the value
// that applies before it (with where that comes from) and the new value; a
// nil To removes the key. Raw is To as canonical JSON.
type edit struct {
	key        string
	spec       setting
	ccy        string
	from       any
	fromSource string
	to         any
	raw        json.RawMessage
}

// Draft is a draft checked against one read of the files: the changes that
// change something, the errors per key ("" for one that names no key), and,
// when there are none, the policies as Canary would read them: the protection
// policy and its bytes, and the constitution and its bytes (the read ones when
// no order-limit key changes).
type Draft struct {
	read         Files
	edits        []edit
	Errors       map[string]string
	policy       policyfiles.Protection
	Data         []byte
	constitution *risk.Constitution
	ConData      []byte
}

// state is the draft as the settings read it.
func (d Draft) state() state {
	return state{p: d.policy, c: d.constitution}
}

// cashEdits and capEdits split the edits by file.
func (d Draft) cashEdits() []edit {
	return slices.DeleteFunc(slices.Clone(d.edits), func(e edit) bool { return e.spec.section == rpc.CashPolicySectionOrderLimits })
}

func (d Draft) capEdits() []edit {
	return slices.DeleteFunc(slices.Clone(d.edits), func(e edit) bool { return e.spec.section != rpc.CashPolicySectionOrderLimits })
}

// Empty reports whether the draft changes nothing.
func (d Draft) Empty() bool { return len(d.edits) == 0 }

// ChangesCaps reports whether the draft edits the risk constitution.
func (d Draft) ChangesCaps() bool { return len(d.capEdits()) > 0 }

// Changes lists the edits in the review's words.
func (d Draft) Changes(b Book) []rpc.CashPolicyChange {
	out := []rpc.CashPolicyChange{}
	for _, e := range d.edits {
		out = append(out, rpc.CashPolicyChange{Key: e.key, Label: e.spec.label, Unit: e.spec.unit, Currency: e.ccy, From: e.from, FromSource: e.fromSource, To: e.to,
			FromText: e.spec.fromText(e.from, e.fromSource, b.Base, e.ccy), ToText: e.spec.valueText(e.to, b.Base, e.ccy)})
	}
	return out
}

// Facts is the line beside each cash setting, worked out from the draft.
func (d Draft) Facts(b Book) map[string]string {
	facts, _ := factsOf(d.policy, b)
	return facts
}

// Preset names the Preset the draft lands on, custom for none.
func (d Draft) Preset() string { return PresetOf(d.policy, d.constitution) }

// Consequences says what the draft lets reach the broker that the files do
// not (consequencesOf).
func (d Draft) Consequences(b Book) []string {
	return consequencesOf(d.read.view(), d.state(), d.edits, b)
}

// Terms are the draft's canonical Terms and their digest.
func (d Draft) Terms() (string, string) {
	return termsFor(d.read.Revision, d.edits)
}

// Replaced is each edited key's value as the files write it, nil for one they
// do not.
func (d Draft) Replaced() map[string]any {
	before := map[string]any{}
	for _, e := range d.edits {
		if e.fromSource == rpc.CashPolicySourceFile {
			before[e.key] = e.from
		} else {
			before[e.key] = nil
		}
	}
	return before
}

// CapChanges is each order cap before and after.
func (d Draft) CapChanges() map[string]any {
	changes := map[string]any{}
	for _, e := range d.capEdits() {
		changes[e.key] = map[string]any{"from": e.from, "to": e.to}
	}
	return changes
}

// Rendered is a draft as the files will hold it: each edited file's
// bytes and what they read as. A file without an edit has none.
type Rendered struct {
	Constitution      []byte
	ConstitutionAfter *risk.Constitution
	Protection        []byte
	ProtectionAfter   policyfiles.Protection
}

// Render writes the draft into the files' bytes, each changed line with its
// provenance, and proves that each file then says what the draft means and
// nothing else.
func (d Draft) Render(note Note) (Rendered, error) {
	note.preset = presetProvenance(d.Preset())
	r := d.read
	var out Rendered
	var err error
	if caps := d.capEdits(); len(caps) > 0 {
		out.Constitution, err = editConstitution(r.Con.Data, caps, r.Con.File.PolicyVersion, &note)
		if err != nil {
			return Rendered{}, err
		}
		out.ConstitutionAfter, err = policyfiles.ParseConstitution(out.Constitution)
		if err != nil {
			return Rendered{}, fmt.Errorf("the saved risk policy file would not parse; nothing written: %w", err)
		}
		if err := verifyConstitution(r.Con.File, out.ConstitutionAfter, caps); err != nil {
			return Rendered{}, fmt.Errorf("the saved risk policy file would not say what the changes mean (%v); nothing written", err)
		}
	}
	if cash := d.cashEdits(); len(cash) > 0 {
		out.Protection, err = editProtection(r.Data, cash, r.File.PolicyVersion, &note)
		if err != nil {
			return Rendered{}, err
		}
		out.ProtectionAfter, _, err = policyfiles.ParseProtection(out.Protection)
		if err != nil {
			return Rendered{}, fmt.Errorf("the saved file would not parse; nothing written: %w", err)
		}
		if err := verifyProtection(r.File, out.ProtectionAfter, cash); err != nil {
			return Rendered{}, fmt.Errorf("the saved file would not say what the changes mean (%v); nothing written", err)
		}
	}
	return out, nil
}

// Plan checks a draft against the file: each key must be in
// scope and of its type, a change that changes nothing is dropped, owner
// question 3's rule applies, and the loader's own validation runs on each
// change alone and then on all of them together. Nothing is written.
func Plan(r Files, changes map[string]json.RawMessage) Draft {
	st := r.view()
	// Without a cap edit the draft's constitution is the one in view (the
	// policy in force while the file is not writable), so the stance after a
	// cash-only change reads as the screen does.
	d := Draft{read: r, Errors: map[string]string{}, policy: r.File, Data: r.Data, constitution: st.c, ConData: r.Con.Data}
	for _, key := range slices.Sorted(maps.Keys(changes)) {
		sp, ccy, ok := settingFor(key)
		if !ok || (sp.section == rpc.CashPolicySectionOrderLimits && (!r.Con.Present || r.Con.File == nil)) {
			d.Errors[key] = "Desk cannot change this setting; change it in the file."
			continue
		}
		to, msg := sp.decode(changes[key])
		if msg != "" {
			d.Errors[key] = msg
			continue
		}
		defined := r.defined[key]
		if sp.section == rpc.CashPolicySectionOrderLimits {
			defined = r.Con.defined[key]
		}
		from := sp.effective(st, ccy)
		if !defined {
			from = sp.builtin
		}
		switch {
		case defined && same(from, to):
			continue
		case !defined && (to == nil || (sp.absent == rpc.CashPolicySourceCanaryDefault && same(sp.builtin, to))):
			continue
		}
		source := sp.absent
		if defined {
			source = rpc.CashPolicySourceFile
		}
		raw, _ := json.Marshal(to)
		e := edit{key: key, spec: sp, ccy: ccy, from: from, fromSource: source, to: to, raw: raw}
		if sp.section == rpc.CashPolicySectionOrderLimits {
			if out, err := editConstitution(r.Con.Data, []edit{e}, r.Con.File.PolicyVersion, nil); err != nil {
				d.Errors[key] = Message(err.Error(), key)
				continue
			} else if _, err := policyfiles.ParseConstitution(out); err != nil {
				d.Errors[key] = Message(err.Error(), key)
				continue
			}
			d.edits = append(d.edits, e)
			continue
		}
		if out, err := editProtection(r.Data, []edit{e}, r.File.PolicyVersion, nil); err != nil {
			d.Errors[key] = Message(err.Error(), key)
			continue
		} else if _, _, err := policyfiles.ParseProtection(out); err != nil {
			d.Errors[key] = Message(err.Error(), key)
			continue
		}
		d.edits = append(d.edits, e)
	}
	if len(d.Errors) > 0 || len(d.edits) == 0 {
		return d
	}
	// Screen order: a feature's switch first, then its settings.
	order := func(e edit) int {
		return slices.IndexFunc(settings, func(sp setting) bool {
			return sp.section == e.spec.section && sp.leaf == e.spec.leaf && sp.perCurrency == e.spec.perCurrency
		})
	}
	slices.SortStableFunc(d.edits, func(a, b edit) int {
		if oa, ob := order(a), order(b); oa != ob {
			return oa - ob
		}
		return strings.Compare(a.ccy, b.ccy)
	})
	if caps := d.capEdits(); len(caps) > 0 {
		out, err := editConstitution(r.Con.Data, caps, r.Con.File.PolicyVersion, nil)
		if err != nil {
			d.Errors[""] = Message(err.Error(), "")
			return d
		}
		after, err := policyfiles.ParseConstitution(out)
		if err != nil {
			key := ""
			for _, e := range caps {
				if strings.HasPrefix(err.Error(), e.key) {
					key = e.key
				}
			}
			d.Errors[key] = Message(err.Error(), key)
			return d
		}
		if err := verifyConstitution(r.Con.File, after, caps); err != nil {
			d.Errors[""] = "Canary cannot write these changes alone: " + err.Error() + "."
			return d
		}
		d.constitution, d.ConData = after, out
	}
	cash := d.cashEdits()
	if len(cash) == 0 {
		return d
	}
	out, err := editProtection(r.Data, cash, r.File.PolicyVersion, nil)
	if err != nil {
		d.Errors[""] = Message(err.Error(), "")
		return d
	}
	after, _, err := policyfiles.ParseProtection(out)
	if err != nil {
		key := ""
		for _, e := range cash {
			if strings.HasPrefix(err.Error(), e.key) {
				key = e.key
			}
		}
		d.Errors[key] = Message(err.Error(), key)
		return d
	}
	if err := verifyProtection(r.File, after, cash); err != nil {
		d.Errors[""] = "Canary cannot write these changes alone: " + err.Error() + "."
		return d
	}
	d.policy, d.Data = after, out
	return d
}

// editConstitution writes order-limit edits into the constitution's
// bytes and raises policy_version to version+1, changing only the lines it
// names, as editProtection does. The table must be in the file: Canary
// writes it at its start, and Desk never creates it.
func editConstitution(data []byte, edits []edit, version int, note *Note) ([]byte, error) {
	if _, err := toml.Decode(string(data), &map[string]any{}); err != nil {
		return nil, err
	}
	doc := policyfiles.ParseTOMLDoc(data)
	if doc.HeaderLine(risk.OrderLimitsTable) < 0 {
		return nil, fmt.Errorf("%w: risk-policy.toml has no [%s] table yet; Canary writes it at its next start", errUnwritable, risk.OrderLimitsTable)
	}
	for _, e := range edits {
		if e.to == nil {
			return nil, fmt.Errorf("%s cannot be left empty", e.key)
		}
		doc.SetNoted(risk.OrderLimitsTable, e.spec.leaf, e.literal(), note.set)
	}
	doc.SetNoted("", "policy_version", strconv.Itoa(version+1), note.raised)
	return doc.Bytes(), nil
}

// verifyConstitution proves a written constitution says what the edits
// meant and nothing else: each edited key reads its new value, every other
// [order_limits] key reads as before, everything outside the table is
// unchanged, and policy_version is one higher.
func verifyConstitution(before, after *risk.Constitution, edits []edit) error {
	if before == nil || after == nil {
		return errors.New("the constitution could not be read")
	}
	if after.PolicyVersion != before.PolicyVersion+1 {
		return fmt.Errorf("policy_version reads %d, not %d", after.PolicyVersion, before.PolicyVersion+1)
	}
	if before.OrderLimits == nil || after.OrderLimits == nil {
		return errors.New("[order_limits] is missing")
	}
	edited := map[string]bool{}
	for _, e := range edits {
		edited[e.key] = true
		got, set := e.spec.get(state{c: after}, "")
		if !set || !same(got, e.to) {
			return fmt.Errorf("%s reads %v, not %v", e.key, got, e.to)
		}
	}
	rest := *after.OrderLimits
	for _, key := range []string{risk.OrderLimitMaxOrderFloorBase, risk.OrderLimitMaxOrderPctNLV, risk.OrderLimitMaxOptionContracts} {
		if !edited[risk.OrderLimitsTable+"."+key] {
			continue
		}
		switch key {
		case risk.OrderLimitMaxOrderFloorBase:
			rest.MaxOrderFloorBase = before.OrderLimits.MaxOrderFloorBase
		case risk.OrderLimitMaxOrderPctNLV:
			rest.MaxOrderPctNLV = before.OrderLimits.MaxOrderPctNLV
		case risk.OrderLimitMaxOptionContracts:
			rest.MaxOptionContracts = before.OrderLimits.MaxOptionContracts
		}
	}
	if !reflect.DeepEqual(rest, *before.OrderLimits) {
		return errors.New("an [order_limits] key changed, and no change named it")
	}
	a, b := *after, *before
	a.OrderLimits, b.OrderLimits = nil, nil
	a.PolicyVersion = b.PolicyVersion
	if a.FingerprintKey() != b.FingerprintKey() {
		return errors.New("a setting outside [order_limits] changed")
	}
	return nil
}

// decode reads one draft value as the key's type. Bounds are the loader's;
// decode adds what the loader cannot see: a whole number of days, and a
// largest order of 0, which the loader reads as not written.
func (sp setting) decode(raw json.RawMessage) (any, string) {
	raw = bytes.TrimSpace(raw)
	if bytes.Equal(raw, []byte("null")) {
		if sp.removable {
			return nil, ""
		}
		return nil, "Cannot be left empty."
	}
	switch sp.typ {
	case rpc.CashPolicyTypeBool:
		var v bool
		if json.Unmarshal(raw, &v) != nil {
			return nil, "Must be on or off."
		}
		return v, ""
	case rpc.CashPolicyTypeChoice:
		var v string
		if json.Unmarshal(raw, &v) != nil || !slices.Contains(sp.choices, v) {
			return nil, "Must be " + strings.Join(sp.choiceNames, " or ") + "."
		}
		return v, ""
	}
	var v float64
	if json.Unmarshal(raw, &v) != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, "Must be a number."
	}
	if sp.typ == rpc.CashPolicyTypeInteger {
		if v != math.Trunc(v) || math.Abs(v) > 1e9 {
			if sp.unit == rpc.CashPolicyUnitDays {
				return nil, "Must be a whole number of days."
			}
			return nil, "Must be a whole number."
		}
		return int(v), ""
	}
	if sp.leaf == "max_order_notional" && v == 0 {
		return nil, "Must be more than 0: Canary reads 0 as not written."
	}
	return v, ""
}

// same compares two values of one key; numbers compare by value.
func same(a, b any) bool {
	fa, aNum := Number(a)
	fb, bNum := Number(b)
	if aNum || bNum {
		return aNum && bNum && fa == fb
	}
	return a == b
}

// Message is a loader or check message in the screen's words: the
// key path it starts with dropped, capitalised, ending in a full stop.
func Message(msg, key string) string {
	msg = strings.TrimSpace(msg)
	if key != "" {
		for _, sep := range []string{" ", ": "} {
			if rest, ok := strings.CutPrefix(msg, key+sep); ok {
				msg = rest
				break
			}
		}
	}
	if r, size := utf8.DecodeRuneInString(msg); size > 0 {
		msg = string(unicode.ToUpper(r)) + msg[size:]
	}
	if !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	return msg
}

// Note is the provenance a save writes beside each line it
// changes: when, in Europe/Berlin time, and how the owner confirmed it.
type Note struct {
	At        string
	Confirmed string
	// preset names the preset the save lands on (" from the Cautious
	// preset"), empty for a custom save.
	preset string
}

func (n *Note) set(was string, present bool) string {
	if n == nil {
		return ""
	}
	text := "set in Desk " + n.At + n.preset + ", " + n.Confirmed
	if !present {
		return text + "; was not in the file"
	}
	return text + "; was " + was
}

func (n *Note) raised(string, bool) string {
	if n == nil {
		return ""
	}
	return "raised in Desk " + n.At
}

// table names the table an edit writes, at the place the file keeps it: a
// file that still has the sweep under [buckets.cash_sweep] is edited there,
// so the sweep is never written twice.
func (e edit) table(legacy bool) string {
	table := "cash." + e.spec.section
	if legacy && e.spec.section == rpc.CashPolicySectionSweep {
		table = "buckets.cash_sweep"
	}
	if e.spec.perCurrency {
		table += ".currency." + e.ccy
	}
	return table
}

// literal is the edit's value as TOML.
func (e edit) literal() string {
	switch v := e.to.(type) {
	case float64:
		return policyfiles.TOMLFloat(v)
	case int:
		return strconv.Itoa(v)
	case bool:
		return strconv.FormatBool(v)
	case string:
		return strconv.Quote(v)
	}
	return fmt.Sprint(e.to)
}

// errUnwritable marks a file Canary cannot edit in place.
var errUnwritable = errors.New("policy unwritable")

// editProtection writes edits into the file's bytes and raises
// policy_version to version+1. It changes only the lines it names: a new
// table goes after its family, a removed key leaves a comment in its place,
// and every other line, value and comment stays byte for byte. A nil note
// writes no provenance (a check); a save passes the note.
func editProtection(data []byte, edits []edit, version int, note *Note) ([]byte, error) {
	var raw map[string]any
	md, err := toml.Decode(string(data), &raw)
	if err != nil {
		return nil, err
	}
	legacy := md.IsDefined("buckets", "cash_sweep")
	doc := policyfiles.ParseTOMLDoc(data)
	for _, e := range edits {
		table := e.table(legacy)
		if doc.HeaderLine(table) < 0 {
			if md.IsDefined(strings.Split(table, ".")...) {
				return nil, fmt.Errorf("%w: [%s] is not a plain section in the file, so Canary does not edit it; change it in the file", errUnwritable, table)
			}
			doc.AddTable(table)
		}
		if e.to == nil {
			if note == nil {
				doc.Remove(table, e.spec.leaf)
				continue
			}
			doc.RemoveNoted(table, e.spec.leaf, func(was string) string {
				return "removed in Desk " + note.At + ", " + note.Confirmed + "; was " + was
			})
			continue
		}
		doc.SetNoted(table, e.spec.leaf, e.literal(), note.set)
	}
	doc.SetNoted("", "policy_version", strconv.Itoa(version+1), note.raised)
	return doc.Bytes(), nil
}

// verifyProtection proves a written file says what the edits meant and
// nothing else: each edited key reads its new value, every other key in scope
// reads as before, everything outside cash management is unchanged, and
// policy_version is one higher.
func verifyProtection(before, after policyfiles.Protection, edits []edit) error {
	if after.PolicyVersion != before.PolicyVersion+1 {
		return fmt.Errorf("policy_version reads %d, not %d", after.PolicyVersion, before.PolicyVersion+1)
	}
	edited := map[string]bool{}
	for _, e := range edits {
		edited[e.key] = true
		got, set := e.spec.get(state{p: after}, e.ccy)
		switch {
		case e.to == nil && set:
			return fmt.Errorf("%s still reads %v", e.key, got)
		case e.to != nil && (!set || !same(got, e.to)):
			return fmt.Errorf("%s reads %v, not %v", e.key, got, e.to)
		}
	}
	currencies := map[string]bool{}
	for _, p := range []policyfiles.Protection{before, after} {
		if l := p.Cash.Leveling; l != nil {
			for ccy := range l.Currency {
				currencies[ccy] = true
			}
		}
		if s := p.Cash.Sweep; s != nil {
			for ccy := range s.Currency {
				currencies[ccy] = true
			}
		}
	}
	for _, sp := range settings {
		if sp.section == rpc.CashPolicySectionOrderLimits {
			continue
		}
		ccys := []string{""}
		if sp.perCurrency {
			ccys = slices.Sorted(maps.Keys(currencies))
		}
		for _, ccy := range ccys {
			if key := sp.key(ccy); !edited[key] && !same(sp.effective(state{p: before}, ccy), sp.effective(state{p: after}, ccy)) {
				return fmt.Errorf("%s changed, and no change named it", key)
			}
		}
	}
	if outOfScope(before) != outOfScope(after) {
		return errors.New("a setting outside cash management changed")
	}
	return nil
}

// outOfScope fingerprints a policy with every key in scope cleared:
// two policies that differ only by settings the screen edits get the same
// key. Every leveling key is in scope; a sweep currency table left with only
// its compiled declaration reads as no table.
func outOfScope(p policyfiles.Protection) string {
	p.PolicyVersion = 0
	p.Cash.Leveling = nil
	if s := p.Cash.Sweep; s != nil {
		c := *s
		c.Enabled, c.Mode, c.MaxOrderNotional = false, "", 0
		c.MaxOrderPctNLV, c.MinOrderNotional, c.ReserveFloorBase, c.ReservePctNLV, c.OrderStepBase, c.KeepCash = nil, nil, nil, nil, nil, nil
		c.BillsExemptFromTradingMaxNotional, c.NoBuyWhileBorrowed = nil, nil
		currencies := map[string]policyfiles.SweepCurrency{}
		for ccy, v := range c.Currency {
			v.KeepCash = nil
			if !reflect.DeepEqual(v, policyfiles.DefaultSweepCurrency(ccy)) {
				currencies[ccy] = v
			}
		}
		c.Currency = nil
		if len(currencies) > 0 {
			c.Currency = currencies
		}
		p.Cash.Sweep = &c
		if reflect.DeepEqual(c, policyfiles.CashSweep{}) {
			p.Cash.Sweep = nil
		}
	}
	return policyfiles.ProtectionFingerprint(p).Key
}

// keepCash is the settlement float that applies to ccy: its own,
// else the common one; nil when neither is written.
func keepCash(p policyfiles.Protection, ccy string) any {
	if v, ok := p.Cash.Sweep.KeepCashFor(ccy); ok {
		return v
	}
	return nil
}

// daemonSends reports whether the daemon places the sweep's
// orders itself: the file pre-authorises the sweep, it is on and active, and
// it has every number it reads from the file (until then it holds).
func daemonSends(p policyfiles.Protection) bool {
	return p.PreAuthorises(rpc.PreAuthorisedBucketCashSweep) && p.Cash.Sweep.On() && p.Cash.Sweep.EffectiveMode() == rpc.CashSweepModeActive &&
		len(p.Cash.Sweep.MissingNumbers()) == 0
}

// daemonSendsSentence says that the daemon will send the sweep's
// orders itself and how large each may be: the sweep's cap in force at
// today's NLV, held to the order cap in force unless bills are exempt.
func daemonSendsSentence(p policyfiles.Protection, b Book) string {
	s := p.Cash.Sweep
	text := "The daemon will send sweep orders itself, " + Duration(p.Authority.VetoDuration()) + " after announcing them"
	top, _, ok := largestOrder(s, b)
	switch {
	case s.MaxOrderNotional <= 0:
		return text + ", once the sweep's numbers are in the file."
	case !ok:
		return text + ", up to " + policyfiles.WholeMoney(s.MaxOrderNotional, b.Base) + " each, more as NLV grows."
	case riskcapital.ValueOrZero(s.MaxOrderPctNLV) > 0:
		return text + ", up to " + policyfiles.WholeMoney(top, b.Base) + " each at today's NLV."
	}
	return text + ", up to " + policyfiles.WholeMoney(top, b.Base) + " each."
}

// largestOrder is the sweep's largest order at today's NLV under
// the order cap in force: the larger of the fixed amount and the share of
// NLV, held to the order cap unless bills are exempt from it. Bound names
// what sets it (fixed, share or cap); ok is false without the fixed amount,
// or when a share applies and NLV cannot be read.
func largestOrder(s *policyfiles.CashSweep, b Book) (top float64, bound string, ok bool) {
	if s == nil || s.MaxOrderNotional <= 0 {
		return 0, "", false
	}
	top, bound = s.MaxOrderNotional, "fixed"
	if pct := riskcapital.ValueOrZero(s.MaxOrderPctNLV); pct > 0 {
		if b.NLV <= 0 {
			return 0, "", false
		}
		if share := pct / 100 * b.NLV; share > top {
			top, bound = share, "share"
		}
	}
	if !s.BillsExempt() && b.OrderCapReason == "" && b.OrderCap > 0 && b.OrderCap < top {
		top, bound = b.OrderCap, "cap"
	}
	return top, bound, true
}

// reserveAt is the sweep's reserve at today's NLV: the larger of the
// amount and the share of NLV. Bound names what sets it (amount or share);
// ok is false when a share applies and NLV cannot be read.
func reserveAt(s *policyfiles.CashSweep, b Book) (reserve float64, bound string, ok bool) {
	if s == nil || (s.ReserveFloorBase == nil && s.ReservePctNLV == nil) {
		return 0, "", false
	}
	reserve, bound = riskcapital.ValueOrZero(s.ReserveFloorBase), "amount"
	if pct := riskcapital.ValueOrZero(s.ReservePctNLV); pct > 0 {
		if b.NLV <= 0 {
			return 0, "", false
		}
		if share := pct / 100 * b.NLV; share > reserve {
			reserve, bound = share, "share"
		}
	}
	return reserve, bound, true
}

// numberNouns names each number a feature reads from the file only, for
// a sentence about the file not having it.
var numberNouns = map[string]string{
	"trigger_base": "band", "cushion_base": "cushion", "max_slippage_bp": "limit from the mid", "payback_days": "payback window",
	"reserve_floor_base": "reserve amount", "reserve_pct_nlv": "reserve share of NLV", "min_order_notional": "smallest buy",
	"max_order_notional": "largest order", "max_order_pct_nlv": "largest order's share of NLV", "no_buy_while_borrowed": "rule on borrowed currencies",
	"order_step_base": "order step", "keep_cash": "common settlement float",
}

func nounList(keys []string) string {
	var names []string
	for _, k := range keys {
		if n, ok := numberNouns[k]; ok {
			names = append(names, n)
		} else {
			names = append(names, k)
		}
	}
	return policyfiles.JoinAnd(names)
}

// missingNumbers lists what a feature still needs from the file before it
// does anything, as if it were on: the numbers it reads from the file only.
// The sweep's common settlement float counts: a currency without its own
// waits for it.
func missingNumbers(p policyfiles.Protection, section string) []string {
	if section == rpc.CashPolicySectionLeveling {
		l := policyfiles.CurrencyLeveling{}
		if p.Cash.Leveling != nil {
			l = *p.Cash.Leveling
		}
		l.Enabled = true
		return l.MissingNumbers()
	}
	s := policyfiles.CashSweep{}
	if p.Cash.Sweep != nil {
		s = *p.Cash.Sweep
	}
	s.Enabled = true
	missing := s.MissingNumbers()
	if s.KeepCash == nil {
		missing = append(missing, "keep_cash")
	}
	return missing
}

// consequencesOf states what changes at the broker, one sentence
// for each change that lets more reach it: a feature switched on, shadow
// changed to active, a rule loosened, a band, reserve or float made smaller,
// a limit, cushion, payback window or order size made larger, and any number
// written where the file had none (a feature that waited for it can then
// act). Sizes that depend on NLV or the order cap in force say what they come
// to at today's NLV, and when that does not change today, why. When the
// draft makes the daemon send the sweep's orders itself (the file
// pre-authorises the sweep), that comes first; while it already does, each
// sweep change says so. Whether a change has a sentence never depends on the
// book: only the wording does.
func consequencesOf(beforeState, afterState state, edits []edit, b Book) []string {
	before, after := beforeState.p, afterState.p
	out := []string{}
	// One sentence per quantity (D5): the reserve pair and the order cap's
	// floor and share each describe one quantity, so the second key of a
	// pair adds no second sentence.
	quantity := map[string]string{"cash.sweep.reserve_floor_base": "reserve", "cash.sweep.reserve_pct_nlv": "reserve",
		"order_limits.max_order_floor_base": "order cap", "order_limits.max_order_pct_nlv": "order cap"}
	saidQuantity := map[string]bool{}
	startsSending := !daemonSends(before) && daemonSends(after)
	daemonSends := daemonSends(before) && daemonSends(after)
	if startsSending {
		out = append(out, daemonSendsSentence(after, b))
	}
	switchedOn := map[string]bool{}
	for _, e := range edits {
		if !e.spec.perCurrency && e.spec.leaf == "enabled" && turnsOn(e.from, e.to) {
			switchedOn[e.spec.section] = true
		}
	}
	written := newNumbers(before, after, edits)
	change := change{before: before, after: after, limitsBefore: beforeState.c, limitsAfter: afterState.c, startsSending: startsSending, book: b}
	said := map[string]bool{}
	for _, e := range edits {
		from, to := editEnds(before, after, e)
		section := e.spec.section
		if from == nil && to != nil && !said[section] {
			said[section] = true
			covered := switchedOn[section] || (section == rpc.CashPolicySectionSweep && startsSending)
			if text := writtenSentence(before, after, section, written[section], covered); text != "" {
				out = append(out, text)
			}
		}
		if e.spec.more == nil || !e.spec.more(from, to) {
			continue
		}
		if q := quantity[e.key]; q != "" {
			if saidQuantity[q] {
				continue
			}
			saidQuantity[q] = true
		}
		text := change.sentence(e, from, to)
		if text == "" {
			continue
		}
		if daemonSends && section == rpc.CashPolicySectionSweep {
			text += " The daemon sends sweep orders itself, " + Duration(after.Authority.VetoDuration()) + " after announcing them."
		}
		out = append(out, text)
	}
	return out
}

// editEnds are the values an edit moves between. A currency's
// settlement float moves between the floats in force, the common one included.
func editEnds(before, after policyfiles.Protection, e edit) (from, to any) {
	if e.spec.section == rpc.CashPolicySectionSweep && e.spec.perCurrency {
		return keepCash(before, e.ccy), keepCash(after, e.ccy)
	}
	return e.from, e.to
}

// newNumbers names, by section, the numbers the edits write where
// the file had none.
func newNumbers(before, after policyfiles.Protection, edits []edit) map[string][]string {
	written := map[string][]string{}
	for _, e := range edits {
		from, to := editEnds(before, after, e)
		if from == nil && to != nil {
			key := e.spec.leaf
			if e.spec.perCurrency {
				key = e.ccy + " settlement float"
			}
			written[e.spec.section] = append(written[e.spec.section], key)
		}
	}
	return written
}

// change is one draft as the consequence sentences read it: the
// policies and order limits before and after it, whether it makes the daemon
// send the sweep's orders itself, and today's book.
type change struct {
	before, after             policyfiles.Protection
	limitsBefore, limitsAfter *risk.Constitution
	startsSending             bool
	book                      Book
}

// money states a value of the draft in the base currency.
func (c change) money(v any) string {
	f, _ := Number(v)
	return policyfiles.WholeMoney(f, c.book.Base)
}

// plainNumber states a value of the draft without a unit.
func plainNumber(v any) string {
	f, _ := Number(v)
	return riskcapital.FormatNumber(f)
}

// sentence states what one loosening edit lets reach the broker, empty when it
// has nothing to add.
func (c change) sentence(e edit, from, to any) string {
	switch e.spec.section {
	case rpc.CashPolicySectionLeveling:
		return c.levelingSentence(e, from, to)
	case rpc.CashPolicySectionSweep:
		return c.sweepSentence(e, from, to)
	case rpc.CashPolicySectionOrderLimits:
		return c.orderLimitSentence(e, from, to)
	}
	return ""
}

// levelingSentence states a change to currency leveling.
func (c change) levelingSentence(e edit, from, to any) string {
	switch e.key {
	case "cash.leveling.enabled":
		text := "Currency leveling starts proposing conversions that repay borrowed currencies. Each repayment waits for your approval."
		if t := c.after.Cash.Leveling.TriggerBase; t != nil {
			text = "Currency leveling starts proposing conversions for loans beyond " + policyfiles.WholeMoney(*t, c.book.Base) + ". Each repayment waits for your approval."
		}
		if missing := missingNumbers(c.after, e.spec.section); len(missing) > 0 {
			text = "Currency leveling is switched on and waits until the file has its " + nounList(missing) + "."
		}
		return text
	case "cash.leveling.trigger_base":
		return "Leveling repays loans from " + c.money(to) + " instead of " + c.money(from) + "."
	case "cash.leveling.cushion_base":
		return "A repaid currency may end up to " + c.money(to) + " above zero instead of " + c.money(from) + "."
	case "cash.leveling.max_slippage_bp":
		return "A conversion's limit may sit " + plainNumber(to) + " bp from the mid instead of " + plainNumber(from) + " bp."
	case "cash.leveling.payback_days":
		return "A conversion may take " + plainNumber(to) + " days to pay back instead of " + plainNumber(from) + "."
	default:
		if e.spec.leaf == "deliberate_carry" {
			return "Leveling may repay " + e.ccy + " and spend from it."
		}
	}
	return ""
}

// sweepSentence states a change to the cash sweep. A switch that makes the
// daemon send its orders adds nothing: that sentence already leads.
func (c change) sweepSentence(e edit, from, to any) string {
	before, after, b := c.before, c.after, c.book
	switch e.key {
	case "cash.sweep.enabled":
		text := "The cash sweep starts in Observe only: it lists the bills it would buy and sends no order."
		switch missing := missingNumbers(after, e.spec.section); {
		case c.startsSending:
			return ""
		case len(missing) > 0:
			text = "The cash sweep is switched on and waits until the file has its " + nounList(missing) + "."
		case after.Cash.Sweep.EffectiveMode() == rpc.CashSweepModeActive:
			text = "The cash sweep starts proposing bill orders for you to approve."
		}
		return text
	case "cash.sweep.mode":
		text := "Sweep rows become proposals you can approve."
		switch missing := missingNumbers(after, e.spec.section); {
		case c.startsSending:
			return ""
		case !after.Cash.Sweep.On():
			text = "Once the sweep is on, its rows become proposals you can approve."
		case after.PreAuthorises(rpc.PreAuthorisedBucketCashSweep) && len(after.Cash.Sweep.MissingNumbers()) > 0:
			text = "Once the file has the sweep's " + nounList(after.Cash.Sweep.MissingNumbers()) + ", the daemon will send sweep orders itself, " +
				Duration(after.Authority.VetoDuration()) + " after announcing them."
		case len(missing) > 0:
			text = "Once the file has the sweep's " + nounList(missing) + ", its rows become proposals you can approve."
		}
		return text
	case "cash.sweep.reserve_floor_base", "cash.sweep.reserve_pct_nlv":
		return reserveSentence(before.Cash.Sweep, after.Cash.Sweep, e.key, from, to, b)
	case "cash.sweep.min_order_notional":
		return "The smallest bill buy falls from " + c.money(from) + " to " + c.money(to) + "."
	case "cash.sweep.max_order_notional", "cash.sweep.max_order_pct_nlv":
		return largestOrderSentence(before.Cash.Sweep, after.Cash.Sweep, e.key, from, to, b)
	case "cash.sweep.no_buy_while_borrowed":
		return "Bill buys may go ahead while a currency is borrowed."
	case "cash.sweep.bills_exempt_from_trading_max_notional":
		return exemptSentence(before.Cash.Sweep, after.Cash.Sweep, b)
	case "cash.sweep.keep_cash":
		return "The settlement float falls from " + plainNumber(from) + " to " + plainNumber(to) + " in each currency's own unit."
	default:
		if e.spec.leaf == "keep_cash" {
			f, _ := Number(from)
			t, _ := Number(to)
			return e.ccy + " keeps " + policyfiles.WholeMoney(t, e.ccy) + " as settlement float instead of " + policyfiles.WholeMoney(f, e.ccy) + "."
		}
	}
	return ""
}

// orderLimitSentence states a change to the order limits.
func (c change) orderLimitSentence(e edit, from, to any) string {
	switch e.key {
	case "order_limits.max_order_floor_base", "order_limits.max_order_pct_nlv":
		return orderCapSentence(c.limitsBefore, c.limitsAfter, e.key, from, to, c.book)
	case "order_limits.max_option_contracts":
		f, _ := Number(from)
		t, _ := Number(to)
		return "An opening option order may hold up to " + contractsText(int(t)) + " instead of " + contractsText(int(f)) + "; a delta-reducing exit is not held to it."
	}
	return ""
}

// writtenSentence says what writing numbers the file had none of
// means for a feature: it can then act, or it still waits for others. A
// feature switched on in the same save, or a sweep the daemon starts to send
// for, already has its sentence; the numbers are in the change list.
func writtenSentence(before, after policyfiles.Protection, section string, written []string, covered bool) string {
	if covered {
		return ""
	}
	missingBefore, missingAfter := missingNumbers(before, section), missingNumbers(after, section)
	feature, act := "The sweep", "work once you switch it on"
	if section == rpc.CashPolicySectionLeveling {
		feature = "Leveling"
		if after.Cash.Leveling.On() {
			act = "propose conversions for you to approve"
		}
	} else if s := after.Cash.Sweep; s.On() {
		act = "list the bills it would buy; it sends no order"
		if s.EffectiveMode() == rpc.CashSweepModeActive {
			act = "propose bill orders for you to approve"
		}
	}
	whose := "the sweep's"
	if section == rpc.CashPolicySectionLeveling {
		whose = "leveling's"
	}
	switch {
	case len(missingAfter) > 0:
		return "The file gets " + whose + " " + nounList(written) + "; " + strings.ToLower(feature[:1]) + feature[1:] + " still waits for its " + nounList(missingAfter) + "."
	case len(missingBefore) > 0:
		return feature + " can now " + act + ": the file had no " + nounList(written) + "."
	}
	return feature + " now uses the " + nounList(written) + " written here; the file had none."
}

// largestOrderSentence says what a larger fixed amount or share
// does to the sweep's largest order at today's NLV under the cap in force,
// and why when nothing changes today.
func largestOrderSentence(before, after *policyfiles.CashSweep, key string, from, to any, b Book) string {
	was, _, okBefore := largestOrder(before, b)
	now, bound, okAfter := largestOrder(after, b)
	if !okBefore || !okAfter {
		if key == "cash.sweep.max_order_pct_nlv" {
			f, _ := Number(from)
			t, _ := Number(to)
			return "The largest sweep order's share rises from " + riskcapital.FormatNumber(f) + "% to " + riskcapital.FormatNumber(t) + "% of NLV; what that comes to today is unknown, because NLV cannot be read now."
		}
		f, _ := Number(from)
		t, _ := Number(to)
		return "The largest sweep order's fixed amount rises from " + policyfiles.WholeMoney(f, b.Base) + " to " + policyfiles.WholeMoney(t, b.Base) + "; what that comes to today is unknown, because NLV cannot be read now."
	}
	if now > was {
		return "At today's NLV the largest sweep order rises from " + policyfiles.WholeMoney(was, b.Base) + " to " + policyfiles.WholeMoney(now, b.Base) + "."
	}
	why := "the fixed amount sets it, so the change matters only if NLV grows"
	switch bound {
	case "share":
		why = riskcapital.FormatNumber(riskcapital.ValueOrZero(after.MaxOrderPctNLV)) + "% of NLV sets it, so the change matters only if NLV falls"
	case "cap":
		why = "the order cap in force holds it, so the change matters only if that cap rises or bills may pass it"
	}
	return "At today's NLV the largest sweep order stays " + policyfiles.WholeMoney(now, b.Base) + ": " + why + "."
}

// orderCapSentence says what a larger floor or share does to the
// order cap on new orders at today's NLV under the file's ceiling, and why
// when nothing changes today. Delta-reducing exits are not held to the cap,
// so the sentence speaks of new orders.
func orderCapSentence(before, after *risk.Constitution, key string, from, to any, b Book) string {
	f, _ := Number(from)
	t, _ := Number(to)
	var was, now float64
	okBefore, okAfter := false, false
	if before != nil {
		was, okBefore = orderCapAt(before.OrderLimits, b.NLV)
	}
	if after != nil {
		now, okAfter = orderCapAt(after.OrderLimits, b.NLV)
	}
	if b.NLV <= 0 || !okBefore || !okAfter {
		if key == "order_limits.max_order_pct_nlv" {
			return "The order cap's share rises from " + riskcapital.FormatNumber(f) + "% to " + riskcapital.FormatNumber(t) + "% of NLV; what that comes to today is unknown, because NLV cannot be read now, so the floor applies meanwhile."
		}
		return "The order cap's floor rises from " + policyfiles.WholeMoney(f, b.Base) + " to " + policyfiles.WholeMoney(t, b.Base) + ": the cap on new orders while NLV cannot be read."
	}
	if now > was {
		return "At today's NLV the order cap on new orders rises from " + policyfiles.WholeMoney(was, b.Base) + " to " + policyfiles.WholeMoney(now, b.Base) + "."
	}
	why := "the floor sets it, so the change matters only if NLV grows"
	o := after.OrderLimits
	switch {
	case o.MaxOrderCeilingBase != nil && now >= *o.MaxOrderCeilingBase:
		why = "the " + policyfiles.WholeMoney(*o.MaxOrderCeilingBase, b.Base) + " ceiling holds it"
	case o.MaxOrderPctNLV != nil && o.MaxOrderFloorBase != nil && *o.MaxOrderPctNLV/100*b.NLV > *o.MaxOrderFloorBase:
		why = riskcapital.FormatNumber(*o.MaxOrderPctNLV) + "% of NLV sets it, so the change matters only if NLV falls"
	}
	return "At today's NLV the order cap on new orders stays " + policyfiles.WholeMoney(now, b.Base) + ": " + why + "."
}

// reserveSentence says what a smaller amount or share does to the
// reserve at today's NLV, and why when nothing changes today.
func reserveSentence(before, after *policyfiles.CashSweep, key string, from, to any, b Book) string {
	was, _, okBefore := reserveAt(before, b)
	now, bound, okAfter := reserveAt(after, b)
	f, _ := Number(from)
	t, _ := Number(to)
	if !okBefore || !okAfter {
		if key == "cash.sweep.reserve_pct_nlv" {
			return "The reserve's share falls from " + riskcapital.FormatNumber(f) + "% to " + riskcapital.FormatNumber(t) + "% of NLV; what that comes to today is unknown, because NLV cannot be read now."
		}
		return "The reserve's amount falls from " + policyfiles.WholeMoney(f, b.Base) + " to " + policyfiles.WholeMoney(t, b.Base) + "; what that comes to today is unknown, because NLV cannot be read now."
	}
	if now < was {
		return "At today's NLV the reserve kept as cash falls from " + policyfiles.WholeMoney(was, b.Base) + " to " + policyfiles.WholeMoney(now, b.Base) + "."
	}
	why := "the amount sets it, so the change matters only if NLV grows"
	if bound == "share" {
		why = riskcapital.FormatNumber(riskcapital.ValueOrZero(after.ReservePctNLV)) + "% of NLV sets it, so the change matters only if NLV falls"
	}
	return "At today's NLV the reserve kept as cash stays " + policyfiles.WholeMoney(now, b.Base) + ": " + why + "."
}

// exemptSentence says what letting bill orders pass the order cap
// in force does to the largest order at today's NLV.
func exemptSentence(before, after *policyfiles.CashSweep, b Book) string {
	text := "Bill orders may pass the order cap in force, up to the sweep's largest order."
	if b.OrderCapReason != "" || b.OrderCap <= 0 {
		return text
	}
	was, _, okBefore := largestOrder(before, b)
	now, _, okAfter := largestOrder(after, b)
	switch {
	case !okBefore || !okAfter:
		return text
	case now > was:
		return "Bill orders may pass the order cap in force of " + policyfiles.WholeMoney(b.OrderCap, b.Base) + ": at today's NLV the largest sweep order rises from " +
			policyfiles.WholeMoney(was, b.Base) + " to " + policyfiles.WholeMoney(now, b.Base) + "."
	}
	return "Bill orders may pass the order cap in force of " + policyfiles.WholeMoney(b.OrderCap, b.Base) + "; at today's NLV the largest sweep order, " +
		policyfiles.WholeMoney(now, b.Base) + ", is within it already, so nothing changes today."
}

// termsKind names the terms a check returns and apply takes.
const termsKind = "canary.cash_policy_change"

// Terms are the exact terms of one save. Its fields are in
// alphabetical order and Changes is a map, so json.Marshal writes the
// canonical form, keys sorted; Digest is the hash of those bytes.
type Terms struct {
	Changes          map[string]json.RawMessage `json:"changes"`
	ExpectedRevision string                     `json:"expected_revision"`
	Kind             string                     `json:"kind"`
	Version          int                        `json:"version"`
}

// termsFor returns the canonical terms of a draft and their digest.
func termsFor(revision string, edits []edit) (string, string) {
	changes := map[string]json.RawMessage{}
	for _, e := range edits {
		changes[e.key] = e.raw
	}
	raw, _ := json.Marshal(Terms{Changes: changes, ExpectedRevision: revision, Kind: termsKind, Version: 1})
	return string(raw), Digest(raw)
}

func Digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// DecodeTerms reads terms apply received; they must be exactly the
// canonical bytes a check returns.
func DecodeTerms(terms string) (Terms, error) {
	var t Terms
	if err := stateio.DecodeStrictJSON([]byte(terms), &t); err != nil {
		return t, errors.New("cash policy terms do not decode")
	}
	if t.Kind != termsKind || t.Version != 1 || t.ExpectedRevision == "" || len(t.Changes) == 0 {
		return t, errors.New("cash policy terms are not a cash policy change")
	}
	if canonical, _ := json.Marshal(t); string(canonical) != terms {
		return t, errors.New("cash policy terms are not in Canary's canonical form")
	}
	return t, nil
}

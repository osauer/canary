// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/core"
	"github.com/osauer/canary/v5/internal/daemon/closeseries"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/daemon/strategymonth"
	"github.com/osauer/canary/v5/internal/register"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

// The strategy evaluator (internal-docs/design/strategy-evaluator.md): one
// verdict per entry of the strategy register, in the shape the core sleeve's
// target has had from the start. The daemon keeps the
// entry's instrument's own closes (the line IBKR lists under its ISIN and
// currency, core_resolve.go, read by contract id on its primary exchange,
// judged fresh on that exchange's calendar, and never read by the book's
// verdict), decides each month at the exchange's last session's close with
// internal/core under the entry's trend filter, freezes the month's target
// with the digest of its inputs, sizes it on the mandate's capital against
// the entry's sleeve's risk allocation, cuts a buy to the mandate's headroom
// (the book at most at 0.95 of the budget, the strategy's gap at most at
// 0.95 of its cap, the sleeve inside its allocation) and serves what the
// rule would do. The core is the first instance; every entry runs through
// the same code. In shadow that is all (read-only); live, each entry's
// month's action is served as one proposal row the owner confirms on a
// device or Desk's controller sends under the standing mandate
// (core_rebalance.go, core-sleeve.md phases 2 and 3). The daemon itself
// sends no order.

const (
	coreSeriesKeyPrefix     = "core:con:"
	strategySeriesKeyPrefix = "strategy:"
	stateKindCoreTarget     = "core_target"
	coreTargetDocVer        = 1
)

var _ = corestore.StoredAs[coreFrozenTarget](stateKindCoreTarget)

// coreSeriesKey keys the core's series by its contract id.
func coreSeriesKey(conID int) string { return fmt.Sprintf("%s%d", coreSeriesKeyPrefix, conID) }

// strategySeriesKey keys a later entry's series by its id and contract: its
// own namespace, never a book key, so it never enters the book's verdict
// (strategy-register.md, section 4).
func strategySeriesKey(id string, conID int) string {
	return fmt.Sprintf("%s%s:con:%d", strategySeriesKeyPrefix, id, conID)
}

// seriesKeyFor keys a resolved entry's series: the core's as before the
// evaluator, every other entry's under its own namespace.
func seriesKeyFor(r register.Resolved, conID int) string {
	if r.Entry.Form == risk.StrategyFormCore {
		return coreSeriesKey(conID)
	}
	return strategySeriesKey(r.Entry.ID, conID)
}

// coreSeriesNeed is the core's series need: the contract IBKR lists under
// the ISIN, asked by its id with IBKR's symbol on its primary exchange,
// never SMART, and judged fresh on that exchange's calendar.
func coreSeriesNeed(k *strategymonth.Line) closeseries.Need {
	return instrumentSeriesNeed(coreSeriesKey(k.ConID), k)
}

// instrumentSeriesNeed is a strategy instrument's series need under a key.
func instrumentSeriesNeed(key string, k *strategymonth.Line) closeseries.Need {
	return closeseries.Need{Key: key, Market: k.Market, Contract: rpc.ContractParams{ConID: k.ConID, Symbol: k.Symbol, SecType: "STK",
		Currency: k.Currency, Exchange: k.PrimaryExch, PrimaryExch: k.PrimaryExch}}
}

// coreFrozenTarget is one month's decision as first made: the signal, the
// target and the capital it was sized on. Persisted per account and
// contract; a later reading of the same window that differs holds.
type coreFrozenTarget struct {
	Version  int         `json:"version"`
	Scope    string      `json:"scope"`
	Decision string      `json:"decision"`
	Digest   string      `json:"digest"`
	FrozenAt time.Time   `json:"frozen_at"`
	Signal   core.Signal `json:"signal"`
	On       core.Sizing `json:"on"`
	Size     core.Size   `json:"size"`
	// Row is the month's decision as recorded while the core was live
	// (core_rebalance.go); nil while the core decided the month in shadow.
	Row *coreDecisionRow `json:"row,omitempty"`
	// Measure is "signal" when the month was measured on the entry's signal
	// series (strategy_signal.go): the month keeps that series until its
	// next decision, so a hand-over never decides one month twice.
	Measure string `json:"measure,omitempty"`
}

type coreTargetStore struct {
	mu        sync.Mutex
	frozen    map[string]*coreFrozenTarget
	revisions map[string]int64
	loaded    map[string]bool
	// pins are the last resolutions of each strategy instrument's request,
	// by request key, and used the contract each last used per ISIN and
	// currency (core_resolve.go).
	pins          map[string]corePin
	used          map[string]*strategymonth.Line
	usedRevisions map[string]int64
	usedLoaded    map[string]bool
}

func coreTargetScope(scope string) string {
	sum := sha256.Sum256([]byte(scope))
	return "core/target/" + hex.EncodeToString(sum[:])
}

func (s *Server) coreFrozen(ctx context.Context, scope string) *coreFrozenTarget {
	st := &s.engines.coreTargets
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.frozen == nil {
		st.frozen, st.revisions, st.loaded = map[string]*coreFrozenTarget{}, map[string]int64{}, map[string]bool{}
	}
	if !st.loaded[scope] {
		st.loaded[scope] = true
		if s.coreStore != nil {
			doc, ok, err := s.coreStore.GetStateDocument(ctx, coreTargetScope(scope), stateKindCoreTarget)
			if err == nil && ok {
				var saved coreFrozenTarget
				if json.Unmarshal(doc.JSON, &saved) == nil && saved.Version == coreTargetDocVer && saved.Scope == scope {
					st.frozen[scope] = &saved
					st.revisions[scope] = doc.Revision
				}
			}
		}
	}
	return st.frozen[scope]
}

// freezeCore keeps a month's decision; a failed write keeps it in memory
// for this process and says so.
func (s *Server) freezeCore(ctx context.Context, f *coreFrozenTarget) error {
	st := &s.engines.coreTargets
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.frozen == nil {
		st.frozen, st.revisions, st.loaded = map[string]*coreFrozenTarget{}, map[string]int64{}, map[string]bool{}
	}
	st.frozen[f.Scope], st.loaded[f.Scope] = f, true
	if s.coreStore == nil {
		return nil
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	saved, err := s.coreStore.SaveStateDocument(ctx, s.nowUTC(), corestore.StateDocumentCAS{ScopeKey: coreTargetScope(f.Scope), Kind: stateKindCoreTarget, ExpectedRevision: st.revisions[f.Scope], JSON: raw})
	if err != nil {
		var conflict *corestore.RevisionConflictError
		if errors.As(err, &conflict) && conflict.Exists {
			// Another writer kept the month first: the store's document is
			// the month, so the in-memory copy is dropped and the next read
			// re-reads the store instead of serving a month the store never
			// kept.
			st.revisions[f.Scope] = conflict.Actual
			delete(st.frozen, f.Scope)
			st.loaded[f.Scope] = false
		}
		return err
	}
	st.revisions[f.Scope] = saved.Revision
	return nil
}

// coreInactiveResult is the payload while the constitution carries no
// [mandate.core]: nothing is decided and nothing is read.
func coreInactiveResult(now time.Time, c *risk.Constitution) *rpc.CoreTargetResult {
	msg := "the risk constitution carries no [mandate.core] table; the core sleeve is inactive"
	switch {
	case c == nil:
		msg = "no risk constitution is in force; the core sleeve is inactive"
	case c.Mandate == nil:
		msg = "the risk constitution carries no [mandate] table; the core sleeve is inactive"
	}
	return &rpc.CoreTargetResult{AsOf: now, Active: false, Status: rpc.CoreStatusInactive, Strategy: risk.CoreStrategyID, Sleeve: risk.CoreStrategyID, Message: msg, ReadOnly: true, Rule: core.RuleID, SpecID: core.SpecID, SpecHash: core.SpecHash}
}

// handleCoreTarget serves the core's target on the mandate verdict: the
// kept one while it is younger than mandateVerdictServeWithin, else a
// fresh evaluation after an account read, as mandate.risk serves it.
func (s *Server) handleCoreTarget(ctx context.Context, req *rpc.Request) (*rpc.CoreTargetResult, error) {
	var p rpc.CoreTargetParams
	if len(req.Params) > 0 && string(req.Params) != "null" {
		if err := decodeFor(api.CoreTarget, req.Params, &p); err != nil {
			return nil, err
		}
	}
	now := s.nowUTC()
	c := s.policies.riskPolicies.snapshot().policy
	if c == nil || c.Mandate == nil || c.Mandate.Core == nil {
		return coreInactiveResult(now, c), nil
	}
	s.refreshMandateForTarget(ctx, c, p.Refresh, now)
	return s.evaluateCoreTarget(ctx, now), nil
}

// handleStrategyTarget serves any register entry's target by id, the core
// included, as handleCoreTarget serves the core's.
func (s *Server) handleStrategyTarget(ctx context.Context, req *rpc.Request) (*rpc.StrategyTargetResult, error) {
	var p rpc.StrategyTargetParams
	if len(req.Params) > 0 && string(req.Params) != "null" {
		if err := decodeFor(api.StrategyTarget, req.Params, &p); err != nil {
			return nil, err
		}
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		return nil, errBadRequest("strategy.target needs the strategy's id; `canary mandate` lists the register")
	}
	now := s.nowUTC()
	c := s.policies.riskPolicies.snapshot().policy
	if id == risk.CoreStrategyID && (c == nil || c.Mandate == nil || c.Mandate.Core == nil) {
		return coreInactiveResult(now, c), nil
	}
	r, ok := s.resolvedStrategy(c, id)
	if !ok {
		return nil, errBadRequest(unknownStrategyMessage(id, s.resolvedRegister(c)))
	}
	s.refreshMandateForTarget(ctx, c, p.Refresh, now)
	return s.evaluateStrategyTarget(ctx, now, r), nil
}

// unknownStrategyMessage names what a read may ask for when its id is not
// in the register: the ids there, and, when the id is one of their rules
// (`canary mandate` prints each entry's id and rule side by side), which
// entry runs it.
func unknownStrategyMessage(id string, resolved []register.Resolved) string {
	var ids, runs []string
	for _, r := range resolved {
		ids = append(ids, r.Entry.ID)
		if r.Entry.Rule == id {
			runs = append(runs, r.Entry.ID)
		}
	}
	if len(runs) > 0 {
		return fmt.Sprintf("%q is a rule, not a strategy id; the strategy running it is %s (`canary strategy %s`)", id, strings.Join(runs, ", "), runs[0])
	}
	if len(ids) == 0 {
		return fmt.Sprintf("no strategy %q: the register is empty; `canary mandate` shows it", id)
	}
	return fmt.Sprintf("no strategy %q in the register; its ids are %s (`canary mandate` lists each with its rule)", id, strings.Join(ids, ", "))
}

// refreshMandateForTarget measures the mandate again when a target read
// asks for it, when none is kept for the policy in force, or when the kept
// one is older than mandateVerdictServeWithin.
func (s *Server) refreshMandateForTarget(ctx context.Context, c *risk.Constitution, refresh bool, now time.Time) {
	if result, _, at, fp := s.currentMandateVerdict(); refresh || result == nil || fp != c.FingerprintKey() || now.Sub(at) >= mandateVerdictServeWithin {
		s.evaluateMandate(ctx, true)
	}
}

// resolvedStrategy is one entry of the resolved register by id.
func (s *Server) resolvedStrategy(c *risk.Constitution, id string) (register.Resolved, bool) {
	for _, r := range s.resolvedRegister(c) {
		if r.Entry.ID == id {
			return r, true
		}
	}
	return register.Resolved{}, false
}

// refreshCoreTarget runs on the background cadence after the mandate
// verdict, so a month is frozen at its first evaluation after the decision
// close whether or not anyone reads it. It reads nothing from the broker.
func (s *Server) refreshCoreTarget(ctx context.Context) {
	if s.policies.riskPolicies == nil {
		return
	}
	c := s.policies.riskPolicies.snapshot().policy
	r, ok := resolvedCore(s.resolvedRegister(c))
	if !ok {
		return
	}
	s.refreshStrategyTarget(ctx, r)
}

// refreshStrategies runs every register entry on the background cadence
// after the mandate verdict: the core as before the evaluator, then each
// later entry, whose instrument is resolved and whose series is read here,
// after the verdict, so no entry ages the book's verdict (strategy-
// register.md, section 4).
func (s *Server) refreshStrategies(ctx context.Context) {
	if s.policies.riskPolicies == nil {
		return
	}
	s.refreshCoreTarget(ctx)
	c := s.policies.riskPolicies.snapshot().policy
	for _, r := range s.resolvedRegister(c) {
		if ctx.Err() != nil {
			return
		}
		if r.Entry.Form == risk.StrategyFormCore || r.Rule == nil || r.Instrument.ISIN == "" {
			continue
		}
		if k := s.resolveInstrument(ctx, r.Instrument, strategymonth.Name(r.Entry), strategyTable(r.Entry)); k != nil {
			if conn := s.brokerReads(); conn != nil {
				s.refreshMandateSeries(ctx, conn, instrumentSeriesNeed(seriesKeyFor(r, k.ConID), k))
			}
		}
		s.refreshStrategySignal(ctx, r)
		s.refreshStrategyTarget(ctx, r)
	}
}

// refreshStrategyTarget evaluates one entry on the background cadence and
// writes its shadow records when they are due.
func (s *Server) refreshStrategyTarget(ctx context.Context, r register.Resolved) {
	contract, _, _, _ := s.instrumentPinState(s.requestedInstrument(r))
	if contract == nil {
		return // nothing to decide on; a read names the hold
	}
	now := s.nowUTC()
	latest, _, why := strategymonth.DecisionDays(now, contract.Market)
	if why != "" {
		return
	}
	brokerScope := s.currentBrokerStateScope()
	scope := frozenScopeFor(r, brokerScope, contract.ConID)
	f := s.coreFrozen(ctx, scope)
	decided := f != nil && f.Decision == latest
	switch {
	case decided && r.State == register.StateLive && f.Row != nil && f.Row.Served && s.coreDecisionSubmitted(f, scope):
		// The month's row was sent: its record is final. Until then the
		// evaluation runs on, so a row served later in the window (the
		// verdict read reduce at the decision, within since) is recorded
		// (core_rebalance.go, recordStrategyDecision).
		return
	case decided && r.State != register.StateLive && !s.shadowDue(ctx, r, latest):
		return
	}
	// An entry measured on a signal line decides on that line's calendar,
	// whose month-end can differ from the traded line's: it is evaluated
	// every cadence (its records are written once each all the same).
	res := s.evaluateStrategyTarget(ctx, now, r)
	// The shadow record's only writer (strategy-register.md, section 3),
	// every live entry's decision record's (core_rebalance.go) and a live
	// entry's kill marks' (strategy_kill_live.go).
	s.recordStrategyShadow(ctx, res, r, now)
	s.recordStrategyDecision(ctx, res, r, now)
	s.recordLiveMark(ctx, res, r, brokerScope, now)
}

// coreScope keys a frozen month by account, mode and the core's contract.
func coreScope(scope stateio.BrokerScope, conID int) string {
	return fmt.Sprintf("%s|%s|%d", strings.TrimSpace(scope.KeyAccount()), scope.Mode, conID)
}

// frozenScopeFor keys a resolved entry's frozen month: the core's scope as
// before the evaluator, every other entry's under its id.
func frozenScopeFor(r register.Resolved, scope stateio.BrokerScope, conID int) string {
	if r.Entry.Form == risk.StrategyFormCore {
		return coreScope(scope, conID)
	}
	return "strategy|" + r.Entry.ID + "|" + coreScope(scope, conID)
}

// strategyTable is the policy table an entry is written in.
func strategyTable(e risk.StrategyEntry) string { return "[" + e.KeyPrefix + "]" }

// evaluateCoreTarget decides the core: evaluateStrategyTarget on the
// register's first entry.
func (s *Server) evaluateCoreTarget(ctx context.Context, now time.Time) *rpc.CoreTargetResult {
	c := s.policies.riskPolicies.snapshot().policy
	r, ok := resolvedCore(s.resolvedRegister(c))
	if !ok {
		return coreInactiveResult(now, c)
	}
	return s.evaluateStrategyTarget(ctx, now, r)
}

// evaluateStrategyTarget decides one entry on the kept mandate verdict, its
// instrument's contract as IBKR lists it and its series. Anything the
// decision lacks holds, and every hold is named.
func (s *Server) evaluateStrategyTarget(ctx context.Context, now time.Time, r register.Resolved) *rpc.StrategyTargetResult {
	c := s.policies.riskPolicies.snapshot().policy
	if r.Entry.Form == risk.StrategyFormCore && (c == nil || c.Mandate == nil || c.Mandate.Core == nil) {
		return coreInactiveResult(now, c)
	}
	t := s.newStrategyTargetRun(ctx, now, c, r)
	strategyTargetPolicyHolds(t)
	s.strategyTargetContract(t)
	s.strategyTargetSeries(ctx, t)
	s.strategyTargetDecision(ctx, t, s.strategyTargetMeasuredLine(ctx, t))
	// The decision's close is the traded line's own when the month was
	// measured on another class.
	t.sizeSig = t.sig
	if t.res.Decision != nil && t.res.Decision.TradedClose > 0 {
		t.sizeSig.Close = t.res.Decision.TradedClose
	}
	s.strategyTargetMandate(t)
	s.strategyTargetHolding(ctx, t)
	s.strategyTargetSize(ctx, t)
	if t.res.Kill == nil && !t.killUnreadable {
		s.strategyTargetKill(ctx, t, killMark{}) // nothing was sized: the kill rule is measured all the same
	}
	s.strategyTargetAct(t)
	return s.coreFinish(ctx, t.res, t.contract, r)
}

// newStrategyTargetRun starts an entry's evaluation with a result that names
// the entry, its rule, its policy and its stage, on hold until a stage says
// otherwise.
func (s *Server) newStrategyTargetRun(ctx context.Context, now time.Time, c *risk.Constitution, r register.Resolved) *strategyTargetRun {
	e := r.Entry
	isCore := e.Form == risk.StrategyFormCore
	ruleID, specID := e.Rule, ""
	if r.Rule != nil {
		ruleID, specID = r.Rule.ID, r.Rule.SpecID
	}
	// The instrument IBKR is asked for: the core's as the policy requests
	// it (the compiled fund while unwritten, core_resolve.go), a later
	// entry's as the register resolved it (empty on a hold).
	inst := s.requestedInstrument(r)
	res := &rpc.StrategyTargetResult{AsOf: now, Active: true, Status: rpc.CoreStatusHold, Strategy: e.ID, Sleeve: e.Sleeve, ReadOnly: true,
		Rule: ruleID, SpecID: specID, SpecHash: nonEmptyString(r.SpecHash, e.SpecHash), PolicyRule: e.Rule, Signal: nonEmptyString(r.Trend, e.Signal),
		PolicyFingerprint: &rpc.Fingerprint{Version: rpc.RiskConstitutionFingerprintVersion, Key: c.FingerprintKey()},
		Policy:            strategyPolicyView(c.Mandate, e),
		Instrument:        &rpc.CoreInstrument{Symbol: nonEmptyString(inst.Symbol, inst.ISIN), ISIN: inst.ISIN, ConID: inst.ConID, Currency: inst.Currency}}
	if isCore {
		res.Rule, res.SpecID, res.SpecHash = core.RuleID, core.SpecID, core.SpecHash
	}
	res.Stage = &rpc.CoreStageView{Written: e.Stage, State: string(r.State), ReservedPct: r.ReservedPct, SpecHashCited: e.SpecHash != "", Notes: r.Notes}
	res.Shadow = s.shadowView(ctx, e.ID, r.State)
	return &strategyTargetRun{now: now, policy: c, r: r, isCore: isCore, name: strategymonth.Name(e), inst: inst, res: res}
}

// strategyTargetKill is the kill rule's drawdown test, on a live entry's own
// fills (the core's holding) or in shadow on the paper sleeve, with this
// reading marked when it is not recorded yet. A breached bound, a missing
// bound on a live entry and marks that cannot be read each hold.
func (s *Server) strategyTargetKill(ctx context.Context, t *strategyTargetRun, mark killMark) {
	r, res, name := t.r, t.res, t.name
	on := "the shadow record"
	if r.State == register.StateLive && t.contract != nil {
		// A live entry keeps no shadow record: its own fills are the
		// measure, and the core's sleeve is its line's holding marked
		// at each decision (strategy_kill_live.go).
		kill, err := s.strategyKillLive(ctx, r, mark, t.contract.ConID)
		switch {
		case errors.Is(err, errLiveMarkScopeUnresolved):
			// Marks belong to one account and mode: without them
			// resolved nothing is measured, and the entry holds.
			t.killUnreadable = true
			t.hold(fmt.Sprintf("kill rule: %s, so the drawdown of %s cannot be measured: buys stop until the account resolves", errLiveMarkScopeUnresolved, name))
			return
		case err != nil:
			// A kill rule that cannot be measured is no kill rule:
			// the entry holds until the marks read.
			t.killUnreadable = true
			t.hold(fmt.Sprintf("kill rule: the marks of %s cannot be read, so its drawdown cannot be measured: buys stop until the mark is repaired (%v)", name, err))
			return
		}
		res.Kill, on = kill, "its own fills"
		if t.isCore {
			on = "its holding"
		}
	} else {
		res.Kill = s.strategyKill(ctx, r, mark)
	}
	switch {
	case res.Kill == nil:
	case res.Kill.Breached:
		t.hold(fmt.Sprintf("kill rule: the drawdown on %s is %.2f K, past the bound %g K: buys stop; suspend %s with stage = \"suspended\"", on, res.Kill.DrawdownK, *res.Kill.MaxDrawdownK, name))
	case res.Kill.MaxDrawdownK == nil && r.State == register.StateLive:
		// A live entry without a bound has a kill rule that cannot
		// fire: it holds, as any unwritten key holds, until the owner
		// writes the bound (strategy-evaluator.md §3).
		t.hold(fmt.Sprintf("kill rule: kill_drawdown_k is unwritten in [%s], so the kill rule cannot fire: buys stop until the bound is written", register.Table(r.Entry)))
	}
}

// digestLabel names what a frozen month was decided under: the core's
// rule and spec, as since phase 1; for a later entry its rule, the spec it
// cites, its filter and its instrument, as the entry writes them, so the
// label is the same whether or not the entry holds.
func digestLabel(r register.Resolved) string {
	e := r.Entry
	if e.Form == risk.StrategyFormCore {
		return core.CoreLabel
	}
	return e.Rule + "|" + e.SpecHash + "|" + e.Signal + "|" + e.ISIN + "|" + e.Currency
}

// strategyPolicyView is the entry as the daemon read it: [mandate.core]
// with the sleeve share from [mandate.sleeves], or a [mandate.strategies]
// table with its allocation and signal.
func strategyPolicyView(m *risk.ConstitutionMandate, e risk.StrategyEntry) *rpc.CorePolicyView {
	if e.Form == risk.StrategyFormCore {
		return corePolicyView(m)
	}
	return &rpc.CorePolicyView{Rule: e.Rule, ISIN: e.ISIN, ConID: e.ConID, Exchange: e.Exchange, Currency: e.Currency, Signal: e.Signal, ScalePct: e.ScalePct, BandPct: e.BandPct,
		MinOrderBase: e.MinOrderBase, MaxValuePct: e.MaxValuePct, AllocationPct: e.AllocationPct, Unapproved: e.Unwritten}
}

func corePolicyView(m *risk.ConstitutionMandate) *rpc.CorePolicyView {
	if m == nil || m.Core == nil {
		return nil
	}
	p := m.Core
	v := &rpc.CorePolicyView{Rule: p.Rule, ISIN: p.ISIN, ConID: p.ConID, Exchange: p.Exchange, Currency: p.Currency, ScalePct: p.ScalePct, BandPct: p.BandPct,
		MinOrderBase: p.MinOrderBase, MaxValuePct: p.MaxValuePct, Unapproved: m.CoreUnapprovedKeys()}
	if m.Sleeves != nil {
		v.CoreVolPct = m.Sleeves.CoreVolPct
	}
	return v
}

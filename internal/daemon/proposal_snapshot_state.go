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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

func (e *proposalEngine) installSnapshot(snap rpc.TradeProposalSnapshot, show bool, extraEvents ...proposalEvent) error {
	if e.server != nil && proposalSnapshotPersistable(snap) && proposalAuthoritySnapshotValid(snap) {
		// The producer records every breach, even while no Desk reader is
		// running. Keep the latch and publication ordered with authority reads:
		// a failed receipt cannot publish a newer within view and forget a hold.
		e.server.engines.mandateEpisode.mu.Lock()
		defer e.server.engines.mandateEpisode.mu.Unlock()
		e.mu.Lock()
		previous := rpc.CloneMandateStatus(e.snapshot.MandateReduction)
		e.mu.Unlock()
		for _, status := range []*rpc.TradeProposalMandateStatus{previous, snap.MandateReduction} {
			episode := ""
			if status != nil {
				episode = status.Episode
			}
			if _, err := e.server.lastMandateEpisodeLocked(context.Background(), episode, snap.AsOf); err != nil {
				return fmt.Errorf("persist proposal mandate hold: %w", err)
			}
		}
	}
	e.mu.Lock()
	prevRevision := e.snapshot.Revision
	prevMarkDate := e.snapshot.AsOf.Format(time.DateOnly)
	e.mu.Unlock()
	// "generated" events and daily outcome marks record new generation
	// work. At a 30s cadence most refreshes re-derive a revision-identical
	// proposal set; appending per-proposal duplicates would grow the
	// event stream many times faster and rescan the outcomes journal per
	// proposal per cycle for nothing. Marks still pass on a date
	// change: their identity is daily (proposalOutcomeIdentity includes
	// MarkDate), so a revision frozen across midnight still owes the new
	// day's mark.
	newRevision := snap.Revision != prevRevision
	newMarkDate := snap.AsOf.Format(time.DateOnly) != prevMarkDate
	var generated []proposalEvent
	if newRevision {
		generated = append(generated, extraEvents...)
		for _, prop := range snap.Proposals {
			ev := proposalEventForProposal("generated", prop, snap.AsOf, "", "", "proposal generated")
			ev.AccountID = snap.AccountID
			ev.AccountMode = snap.AccountMode
			ev.Broker = snap.Broker
			generated = append(generated, ev)
		}
	}
	// Persist the authoritative current document and its generation events in
	// one SQLite transaction before changing the served cache. A failed CAS,
	// closed database, or latched integrity error therefore leaves both the
	// previous current row and the in-memory view unchanged.
	if proposalSnapshotPersistable(snap) {
		if e.store == nil {
			return errors.New("proposal store is not attached")
		}
		digest, digestOK := proposalSnapshotContentDigest(snap)
		e.mu.Lock()
		skipSave := len(generated) == 0 && digestOK && e.lastPersisted && e.lastPersistedStore == e.store && e.lastPersistedDigest == digest
		e.mu.Unlock()
		if !skipSave {
			if err := e.store.SaveCurrentWithEvents(context.Background(), snap, generated); err != nil {
				return fmt.Errorf("persist proposal snapshot: %w", err)
			}
			if digestOK {
				e.mu.Lock()
				e.lastPersisted, e.lastPersistedDigest, e.lastPersistedStore = true, digest, e.store
				e.mu.Unlock()
			}
		}
	}
	e.replaceSnapshot(snap)
	for _, prop := range snap.Proposals {
		if (newRevision || newMarkDate) && e.server != nil && e.server.engines.proposalOutcomes != nil {
			if err := e.server.engines.proposalOutcomes.AppendMark(proposalOutcomeMarked(prop, snap.AsOf)); err != nil {
				e.server.warnf("trade proposal outcomes: append daily mark: %v", err)
			}
		}
	}
	if show {
		e.appendShownEvents(snap)
	}
	return nil
}

func (e *proposalEngine) installPreservedSnapshot(snap rpc.TradeProposalSnapshot, show bool) {
	e.replaceSnapshot(snap)
	if show {
		e.appendShownEvents(snap)
	}
}

// snapshotMaxAge is how old a cached snapshot may be and still be acted on
// without a refresh: two refresh cadences.
func (e *proposalEngine) snapshotMaxAge() time.Duration {
	if maxAge := 2 * e.cadence; maxAge > 0 {
		return maxAge
	}
	return 30 * time.Minute
}

func (e *proposalEngine) replaceSnapshot(snap rpc.TradeProposalSnapshot) {
	e.mu.Lock()
	e.snapshot = cloneProposalSnapshot(snap)
	e.mu.Unlock()
}

func (e *proposalEngine) preserveSnapshotOnRefreshFailure(scope stateio.BrokerScope, autoStatus rpc.AutoTradeStatus, policyStatus rpc.ProtectionPolicyStatus, blockers []rpc.TradingBlocker, show bool) (rpc.TradeProposalSnapshot, bool) {
	e.mu.Lock()
	snap := cloneProposalSnapshot(e.snapshot)
	e.mu.Unlock()
	if !proposalSnapshotUsable(snap) || !sameProposalPolicy(snap, policyStatus) {
		return rpc.TradeProposalSnapshot{}, false
	}
	// Preserving last-good proposals through a transient fetch failure is
	// only safe when they were generated for the same session: a paper
	// snapshot preserved through the reconnect blips of a paper→live
	// switch would resurface paper proposals under live.
	if !sameBrokerScope(stateio.RecordScope(snap.Broker, snap.AccountID, snap.AccountMode), scope) {
		if e.server != nil {
			e.server.warnf("trade proposals: dropping preserved snapshot on refresh failure: snapshot scope %q/%q does not match connected session %q/%q", snap.AccountID, snap.AccountMode, scope.Account, scope.Mode)
		}
		return rpc.TradeProposalSnapshot{}, false
	}
	snap.AutoTrade = autoStatus
	snap.PolicyStatus = policyStatus
	snap.Trading = autoStatus.Trading
	merged := append([]rpc.TradingBlocker(nil), blockers...)
	for _, blocker := range snap.Blockers {
		merged = appendTradingBlockerOnce(merged, blocker)
	}
	snap.Blockers = merged
	e.installPreservedSnapshot(snap, show)
	return snap, true
}

func proposalSnapshotUsable(snap rpc.TradeProposalSnapshot) bool {
	return snap.Kind == rpc.TradeProposalSnapshotKind && snap.Revision != "" && snap.Revision != "empty" && len(snap.Proposals) > 0
}

// proposalSnapshotPersistable reports whether snap is a generated,
// concretely scoped snapshot (including a legitimate zero-proposal
// generation) rather than a transient error/unscoped shell. Only these
// are written to disk; see replaceSnapshot.
func proposalSnapshotPersistable(snap rpc.TradeProposalSnapshot) bool {
	return snap.Revision != "" && snap.Revision != "empty" &&
		brokerScopeConcrete(stateio.RecordScope(snap.Broker, snap.AccountID, snap.AccountMode))
}

func sameProposalPolicy(snap rpc.TradeProposalSnapshot, status rpc.ProtectionPolicyStatus) bool {
	if snap.EffectivePolicyFingerprint.Key != "" || status.EffectiveFingerprint.Key != "" {
		if snap.EffectivePolicyFingerprint.Key != "" {
			return snap.PolicyID == status.PolicyID && sameEffectivePolicy(snap.EffectivePolicyFingerprint, status.EffectiveFingerprint)
		}
		// A legacy snapshot may be reused only against its exact validated provenance.
		return snap.PolicyID == status.PolicyID && snap.PolicyVersion == status.PolicyVersion && snap.PolicyFingerprint.Key != "" && snap.PolicyFingerprint == status.Fingerprint
	}

	if snap.PolicyID != "" && status.PolicyID != "" && snap.PolicyID != status.PolicyID {
		return false
	}
	if snap.PolicyVersion != 0 && status.PolicyVersion != 0 && snap.PolicyVersion != status.PolicyVersion {
		return false
	}
	if snap.PolicyFingerprint.Key != "" && status.Fingerprint.Key != "" && snap.PolicyFingerprint.Key != status.Fingerprint.Key {
		return false
	}
	return true
}

func (e *proposalEngine) appendShownEvents(snap rpc.TradeProposalSnapshot) {
	for _, prop := range snap.Proposals {
		e.appendEvent(proposalEventForProposal("shown", prop, e.clock(), "", "", "proposal shown"))
	}
}

func (e *proposalEngine) appendBlocked(prop rpc.TradeProposal, key, revision string, blockers []rpc.TradingBlocker, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	} else if len(blockers) > 0 {
		msg = blockers[0].Message
	}
	ev := proposalEventForProposal("blocked", prop, e.clock(), "", "", msg)
	if ev.Key == "" {
		ev.Key = strings.TrimSpace(key)
	}
	if ev.Revision == "" {
		ev.Revision = strings.TrimSpace(revision)
	}
	e.appendEvent(ev)
}

func proposalEventForProposal(eventType string, prop rpc.TradeProposal, at time.Time, tokenID, orderRef, msg string) proposalEvent {
	ev := proposalEvent{At: at, Type: eventType, Key: prop.Key, Revision: prop.Revision, Bucket: prop.Bucket, PolicyID: prop.PolicyID, PolicyVersion: prop.PolicyVersion, PolicyFingerprint: prop.PolicyFingerprint, PreviewTokenID: tokenID, OrderRef: orderRef, Message: msg, SourceFingerprints: prop.SourceFingerprints, Shadow: prop.Shadow}
	if prop.Bucket == rpc.TradeProposalBucketStrategyRebalance && prop.Core != nil {
		// The entry's id and sleeve go with its row's events, so its fills
		// are found by the row's order reference (strategy_placement.go)
		// and scored in its sleeve.
		ev.Strategy, ev.Sleeve, ev.ConID = prop.Core.Strategy, prop.Core.Sleeve, prop.Core.ConID
	}
	return ev
}

func (e *proposalEngine) appendEvent(ev proposalEvent) error {
	if e == nil || e.store == nil {
		return errors.New("proposal store is not attached")
	}
	if ev.AccountID == "" || ev.AccountMode == "" {
		e.mu.Lock()
		if ev.AccountID == "" {
			ev.AccountID = e.snapshot.AccountID
		}
		if ev.AccountMode == "" {
			ev.AccountMode = e.snapshot.AccountMode
			ev.Broker = e.snapshot.Broker
		}
		e.mu.Unlock()
	}
	if err := e.store.AppendEvent(ev); err != nil {
		if e.server != nil {
			e.server.warnf("trade proposals: append event: %v", err)
		}
		return err
	}
	return nil
}

func (e *proposalEngine) isIgnored(scope stateio.BrokerScope, key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.ignored[scopedIgnoreKey(scope, key)]
	return ok
}

func scopedIgnoreKey(scope stateio.BrokerScope, key string) string {
	return strings.ToUpper(strings.TrimSpace(scope.KeyAccount())) + "|" + strings.ToLower(strings.TrimSpace(scope.Mode)) + "|" + key
}

// currentScope resolves the connected broker session identity (account +
// paper/live mode) that scoped proposal state binds to.
func (e *proposalEngine) currentScope() stateio.BrokerScope {
	if e == nil {
		return stateio.BrokerScope{}
	}
	if e.scope != nil {
		return e.scope()
	}
	return e.server.currentBrokerStateScope()
}

// proposalScopeBlockers reports why a snapshot bound to snapAccount/snapMode
// must not be served or acted on under the current broker scope; nil means
// it matches.
func proposalScopeBlockers(snapBroker, snapAccount, snapMode string, scope stateio.BrokerScope) []rpc.TradingBlocker {
	if !brokerScopeConcrete(scope) {
		return []rpc.TradingBlocker{proposalScopeUnscopedBlocker(scope)}
	}
	if !sameBrokerScope(stateio.RecordScope(snapBroker, snapAccount, snapMode), scope) {
		return []rpc.TradingBlocker{{
			Code:    "proposal_scope_mismatch",
			Message: fmt.Sprintf("proposal snapshot was generated for account %q mode %q but the connected session is account %q mode %q", snapAccount, snapMode, scope.Account, scope.Mode),
			Action:  "Refresh proposals to regenerate them for the connected session.",
		}}
	}
	return nil
}

func proposalScopeUnscopedBlocker(scope stateio.BrokerScope) rpc.TradingBlocker {
	return rpc.TradingBlocker{
		Code:    "account_identity_unscoped",
		Message: fmt.Sprintf("connected session has no concrete single-account identity (observed account %q mode %q); protection proposals are scoped per account and paper/live mode", scope.Account, scope.Mode),
		Action:  brokerReconnectAction(scope, "refresh proposals"),
	}
}

func (e *proposalEngine) clock() time.Time {
	if e.now != nil {
		return e.now().UTC()
	}
	return time.Now().UTC()
}

func emptyProposalSnapshot(now time.Time) rpc.TradeProposalSnapshot {
	return rpc.TradeProposalSnapshot{Kind: rpc.TradeProposalSnapshotKind, SchemaVersion: rpc.TradeProposalSnapshotSchemaVersion, AsOf: now, Revision: "empty", Proposals: []rpc.TradeProposal{}}
}

func proposalCounts(proposals []rpc.TradeProposal, baseCurrency string) rpc.TradeProposalCounts {
	var out rpc.TradeProposalCounts
	out.Total = len(proposals)
	var thetaBase, riskBase float64
	thetaBaseOK, riskBaseOK := true, true
	for _, p := range proposals {
		// A held mandate row waits for a verdict; nobody can act on it yet.
		if p.AutomaticEligible() && len(mandateHeldBlockers(p)) == 0 {
			out.Actionable++
		}
		if p.CoveredBy != "" {
			out.Covered++
		}
		out.MarketFlags += len(p.MarketFlags)
		switch p.Bucket {
		case rpc.TradeProposalBucketThetaHygiene:
			out.ThetaHygiene++
			out.ThetaPerDay += p.ThetaPerDay
			out.ThetaPerDayCurrency = mergedCurrency(out.ThetaPerDayCurrency, p.Contract.Currency)
			if p.ThetaPerDayBase != nil {
				thetaBase += *p.ThetaPerDayBase
			} else {
				thetaBaseOK = false
			}
		case rpc.TradeProposalBucketRiskReduction:
			out.RiskReduction++
			out.RiskReductionExcessNotional += p.RiskExcessNotional
			out.RiskReductionExcessCurrency = mergedCurrency(out.RiskReductionExcessCurrency, p.RiskExcessCurrency)
			if p.RiskExcessNotionalBase != nil {
				riskBase += *p.RiskExcessNotionalBase
			} else {
				riskBaseOK = false
			}
		case rpc.TradeProposalBucketTrailingStop:
			out.TrailingStop++
		case rpc.TradeProposalBucketOptionLossExit:
			out.OptionLossExit++
		case rpc.TradeProposalBucketOptionExitReview:
			out.OptionExitReview++
		case rpc.TradeProposalBucketOptionExpiryClose:
			out.OptionExpiryClose++
		case rpc.TradeProposalBucketStrategyExit:
			out.StrategyExit++
		case rpc.TradeProposalBucketBudgetReduction:
			out.BudgetReduction++
			if p.Shadow {
				out.BudgetReductionShadow++
			}
		case rpc.TradeProposalBucketMandateReduction:
			out.MandateReduction++
		case rpc.TradeProposalBucketCoreRebalance:
			out.CoreRebalance++
		case rpc.TradeProposalBucketStrategyRebalance:
			out.StrategyRebalance++
		}
	}
	// A raw sum across different local currencies is meaningless. Rather
	// than serve EUR+USD arithmetic under a fake currency label (the SPA
	// used to coerce the "MIX" sentinel to USD), omit the local aggregate;
	// the base-currency twin below carries the converted sum when every
	// contributing row converted and the account base is known.
	if out.RiskReductionExcessCurrency == "MIX" {
		out.RiskReductionExcessNotional = 0
		out.RiskReductionExcessCurrency = ""
	}
	// ThetaPerDay has no omitempty and legacy renderers print it raw, so a
	// mixed-currency sum keeps its value and only loses the label — zeroing
	// it would read as "no theta action pending", which is a lie.
	if out.ThetaPerDayCurrency == "MIX" {
		out.ThetaPerDayCurrency = ""
	}
	// Base twins: served only when every contributing proposal converted
	// (nil means unavailable, not zero) and the account base is known.
	if baseCurrency = normCcy(baseCurrency); baseCurrency != "" {
		if out.ThetaHygiene > 0 && thetaBaseOK {
			out.ThetaPerDayBase = &thetaBase
		}
		if out.RiskReduction > 0 && riskBaseOK {
			out.RiskReductionExcessNotionalBase = &riskBase
		}
		if out.ThetaPerDayBase != nil || out.RiskReductionExcessNotionalBase != nil {
			out.BaseCurrency = baseCurrency
		}
	}
	return out
}

// proposalRevisionProjection is what a revision hashes. The list revision
// fills Proposal with every row's terms; a row revision fills Row with its
// own, so the two never collide and the list's bytes are unchanged.
type proposalRevisionProjection struct {
	Policy   rpc.Fingerprint                     `json:"policy"`
	Account  string                              `json:"account"`
	Mode     string                              `json:"mode"`
	Sources  rpc.TradeProposalSourceFingerprints `json:"sources"`
	Proposal []string                            `json:"proposal"`
	Row      []string                            `json:"row,omitempty"`
}

func newProposalRevisionProjection(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope stateio.BrokerScope) proposalRevisionProjection {
	stableSources := sources
	if sources.EffectiveRulebook.Key != "" {
		stableSources.Rulebook = &sources.EffectiveRulebook
	}
	stableSources.EffectiveRulebook = rpc.Fingerprint{}
	// Regime and market-event evidence are informative for ranking and blockers,
	// but their source-health fields can advance between list and preview. Keep
	// revision anchored to policy/account/positions so the one-confirm path does
	// not false-stale while refreshed proposals still carry live blockers.
	stableSources.Regime = nil
	stableSources.MarketEvents = nil
	// Account/mode enter the revision directly: the account and positions
	// fingerprints hash risk *buckets*, so two sessions with bucket-equal
	// exposure could otherwise collide on the same revision across a
	// paper/live switch.
	return proposalRevisionProjection{Policy: policy, Account: proposalRevisionAccount(scope), Mode: strings.ToLower(strings.TrimSpace(scope.Mode)), Sources: stableSources}
}

// proposalRevisionAccount is the account as a proposal revision hashes it.
func proposalRevisionAccount(scope stateio.BrokerScope) string {
	return strings.ToUpper(strings.TrimSpace(scope.KeyAccount()))
}

func (p proposalRevisionProjection) hash() string {
	raw, _ := json.Marshal(p)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func proposalRevision(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope stateio.BrokerScope, proposals []rpc.TradeProposal) string {
	projection := newProposalRevisionProjection(policy, sources, scope)
	for _, p := range proposals {
		projection.Proposal = append(projection.Proposal, proposalRevisionTerms(p)...)
	}
	return projection.hash()
}

// proposalRowRevision binds one row to its own terms and the shared policy,
// account and position evidence, so another row's change leaves it standing:
// a sweep re-sized on a moved net liquidation value, every refresh, must not
// stale a stop the owner is confirming (one Touch ID round-trip outlasts a
// refresh cadence). The cash-sweep row keeps the list revision instead
// (assigned at refresh): its episode chaining and veto window bind the list.
func proposalRowRevision(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope stateio.BrokerScope, p rpc.TradeProposal) string {
	projection := newProposalRevisionProjection(policy, sources, scope)
	projection.Row = proposalRevisionTerms(p)
	return projection.hash()
}

func (e *proposalEngine) rowRevision(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope stateio.BrokerScope, p rpc.TradeProposal, previous rpc.TradeProposalSnapshot) string {
	revision := proposalRowRevision(policy, sources, scope, p)
	if e == nil || p.Bucket != rpc.TradeProposalBucketMandateReduction || p.Mandate == nil {
		return revision
	}
	// Upgrading the revision format is not a new order. Keep the existing
	// record's identity until the saved proposal proves its holding changed.
	// Without that baseline, keep the old outcome rather than infer a fill.
	legacy := newProposalRevisionProjection(policy, sources, scope)
	legacy.Row = slices.DeleteFunc(proposalRevisionTerms(p), func(term string) bool {
		return strings.HasPrefix(term, "mandate-position:")
	})
	legacyRevision := legacy.hash()
	record, exists := e.automatic.get(p.Key, legacyRevision)
	if !exists || automaticRecordReplaceable(record) {
		return revision
	}
	// An intent or ambiguous failed attempt still needs broker/journal
	// reconciliation; a changed holding alone cannot settle its outcome.
	if record.State == rpc.TradeProposalAutomaticSubmitting || record.State == rpc.TradeProposalAutomaticFailed &&
		(!record.SubmittingAt.IsZero() || !record.SubmittedAt.IsZero() || record.PreviewTokenID != "" || record.OrderRef != "") {
		return legacyRevision
	}
	if sameBrokerScope(stateio.RecordScope(previous.Broker, previous.AccountID, previous.AccountMode), scope) {
		if prior, ok := servedProposal(previous, p.Key); ok {
			if prior.Revision != legacyRevision || prior.PositionQuantity != p.PositionQuantity {
				return revision
			}
		}
	}
	return legacyRevision
}

// proposalRevisionTerms are the lines a row contributes to a revision: its
// key, size and effect, plus the bindings a bucket needs beyond those.
func proposalRevisionTerms(p rpc.TradeProposal) []string {
	terms := []string{p.Key + ":" + strconv.Itoa(p.Quantity) + ":" + p.PositionEffect}
	if p.Bucket == rpc.TradeProposalBucketCashSweep && p.CashSweep != nil {
		// Bind material bill terms and date authority, not routine receipt
		// times, marks, or the daily days-to-maturity countdown.
		s := p.CashSweep
		binding := struct {
			ConID                                                     int
			SecType, Exchange, ContractCurrency, Currency, Instrument string
			Action, Side, QuantityUnit                                string
			FaceValue                                                 float64
			BillConID                                                 int
			BillType, BillInstrument, BillQuantityUnit                string
			BillSource, CUSIP, ISIN, Maturity, MaturitySource         string
			ResolutionSource                                          string
			PriceConvention                                           string
		}{ConID: p.Contract.ConID, SecType: p.Contract.SecType, Exchange: p.Contract.Exchange,
			ContractCurrency: p.Contract.Currency, Currency: s.Currency, Instrument: s.Instrument, Action: p.Action,
			Side: s.Side, QuantityUnit: s.QuantityUnit, FaceValue: s.FaceValue,
			Maturity: s.MaturityDate, MaturitySource: s.MaturitySource, CUSIP: s.CUSIP, ISIN: s.ISIN, ResolutionSource: s.ResolutionSource}
		if b := s.Bill; b != nil {
			binding.BillConID, binding.BillType, binding.BillInstrument = b.ConID, b.SecType, b.Instrument
			binding.BillQuantityUnit = b.QuantityUnit
			binding.ResolutionSource = b.ResolutionSource
			binding.BillSource, binding.CUSIP, binding.ISIN = b.Source, b.CUSIP, b.ISIN
			binding.Maturity, binding.MaturitySource, binding.PriceConvention = b.Maturity, b.MaturitySource, b.PriceConvention
		}
		raw, _ := json.Marshal(binding)
		terms = append(terms, "cash-sweep-material-v1:"+string(raw))
	}
	if p.Bucket == rpc.TradeProposalBucketMandateReduction && p.Mandate != nil {
		// A capped fill leaves a new installment even when its order size
		// and the portfolio's exposure buckets stay the same. Bind the
		// exact remaining holding, which the generator confirms against a
		// fresh verdict before sizing. Plan or mark drift without a holding
		// change must not retry an already submitted order.
		terms = append(terms, "mandate-position:"+strconv.FormatFloat(p.PositionQuantity, 'g', -1, 64))
		if p.Mandate.Session != "" {
			// A new session also renews a DAY order that expired unfilled.
			terms = append(terms, "mandate-session:"+p.Mandate.Session)
		}
	}
	if p.Bucket == rpc.TradeProposalBucketCoreRebalance && p.Core != nil && p.Core.Session != "" {
		// A core row is one session's order too: a DAY order that expired
		// unfilled is proposed afresh, as a new revision, the next session.
		terms = append(terms, "core-session:"+p.Core.Session)
	}
	if p.Bucket == rpc.TradeProposalBucketStrategyRebalance && p.Core != nil && p.Core.Session != "" {
		// Another entry's row likewise, under its id.
		terms = append(terms, "strategy-session:"+p.Core.Strategy+":"+p.Core.Session)
	}
	if p.OptionExit != nil {
		// Receipt times/values refresh at preview; scope and resulting role
		// are semantic revision inputs. Never churn solely on receipt time.
		binding := p.OptionExit.EconomicRole
		if p.OptionExit.EconomicEvidence != nil {
			binding += ":" + p.OptionExit.EconomicEvidence.Scope
		}
		// A take shares its trail's key but is another order: a close
		// now, not a broker trail. Bind the difference, so a review of
		// one never resolves to the other.
		if p.OptionExit.Kind == risk.OptionExitActionProfitTake {
			binding = p.OptionExit.Kind + ":" + binding
		}
		terms = append(terms, binding)
	}
	return terms
}

// servedProposal finds the row snap serves under key. A request's revision
// is checked against that row, never the list, so a neighbour's drift
// cannot stale it.
func servedProposal(snap rpc.TradeProposalSnapshot, key string) (rpc.TradeProposal, bool) {
	for _, prop := range snap.Proposals {
		if prop.Key == key {
			return prop, true
		}
	}
	return rpc.TradeProposal{}, false
}

func proposalKey(bucket string, contract rpc.ContractParams, action string) string {
	exactIdentity := ""
	if contract.ConID > 0 && (strings.EqualFold(contract.SecType, "OPT") || strings.EqualFold(contract.SecType, "OPTION")) {
		exactIdentity = "CONID:" + strconv.Itoa(contract.ConID)
	}
	raw := strings.Join([]string{bucket, exactIdentity, strings.ToUpper(contract.Symbol), strings.ToUpper(contract.SecType), strings.ToUpper(contract.LocalSymbol), strings.ToUpper(contract.TradingClass), strings.ToUpper(contract.Exchange), contract.Expiry, strings.ToUpper(contract.Right), fmt.Sprintf("%.4f", contract.Strike), strings.ToUpper(action)}, "|")
	sum := sha256.Sum256([]byte(raw))
	return bucket + ":" + hex.EncodeToString(sum[:8])
}

func optionDTE(expiry string, now time.Time) (int, bool) {
	expiry = strings.TrimSpace(expiry)
	var t time.Time
	var err error
	switch len(expiry) {
	case len("20060102"):
		t, err = time.ParseInLocation("20060102", expiry, now.Location())
	case len("2006-01-02"):
		t, err = time.ParseInLocation("2006-01-02", expiry, now.Location())
	default:
		return 0, false
	}
	if err != nil {
		return 0, false
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	expiryDay := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return int(expiryDay.Sub(today) / (24 * time.Hour)), true
}

func mergedCurrency(existing, next string) string {
	next = strings.ToUpper(strings.TrimSpace(next))
	if next == "" {
		return existing
	}
	if existing == "" {
		return next
	}
	if existing == next {
		return existing
	}
	return "MIX"
}

func proposalSupportedSecType(secType string) bool {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "STK", "STOCK", "ETF", "OPT", "OPTION":
		return true
	default:
		return false
	}
}

func cloneProposalSnapshot(in rpc.TradeProposalSnapshot) rpc.TradeProposalSnapshot {
	out := in
	if in.PlanningAuthority != nil {
		a := *in.PlanningAuthority
		if a.Fields != nil {
			fields := *a.Fields
			a.Fields = &fields
		}
		out.PlanningAuthority = &a
	}
	out.Proposals = append([]rpc.TradeProposal(nil), in.Proposals...)
	if in.OptionHedges != nil {
		out.OptionHedges = append([]rpc.OptionHedge(nil), in.OptionHedges...)
		for i := range out.OptionHedges {
			out.OptionHedges[i].MarketValueBase = cloneFloat64Ptr(in.OptionHedges[i].MarketValueBase)
			out.OptionHedges[i].MarketValuePctNLV = cloneFloat64Ptr(in.OptionHedges[i].MarketValuePctNLV)
		}
	}
	for i := range out.Proposals {
		out.Proposals[i].Trail = cloneTrailSpec(in.Proposals[i].Trail)
		out.Proposals[i].TrailSizing = cloneTrailSizing(in.Proposals[i].TrailSizing)
		out.Proposals[i].OptionExit = cloneOptionExit(in.Proposals[i].OptionExit)
		out.Proposals[i].ExecutionSemantics = cloneExecutionSemantics(in.Proposals[i].ExecutionSemantics)
		out.Proposals[i].StopRisk = cloneStopRisk(in.Proposals[i].StopRisk)
		out.Proposals[i].StopLadder = cloneStopLadder(in.Proposals[i].StopLadder)
		out.Proposals[i].Details = append([]string(nil), in.Proposals[i].Details...)
		out.Proposals[i].MarketFlags = append([]rpc.MarketEventFlag(nil), in.Proposals[i].MarketFlags...)
		out.Proposals[i].Blockers = append([]rpc.TradingBlocker(nil), in.Proposals[i].Blockers...)
		out.Proposals[i].Budget = cloneProposalBudget(in.Proposals[i].Budget)
		out.Proposals[i].Mandate = rpc.CloneProposalMandate(in.Proposals[i].Mandate)
		out.Proposals[i].Covers = append([]rpc.TradeProposalCoverage(nil), in.Proposals[i].Covers...)
		out.Proposals[i].CashSweep = rpc.CloneProposalCashSweep(in.Proposals[i].CashSweep)
		out.Proposals[i].CurrencyLeveling = rpc.CloneProposalCurrencyLeveling(in.Proposals[i].CurrencyLeveling)
	}
	out.BudgetReduction = cloneBudgetStatus(in.BudgetReduction)
	out.MandateReduction = rpc.CloneMandateStatus(in.MandateReduction)
	if in.StrategyRebalance != nil {
		out.StrategyRebalance = append([]rpc.TradeProposalCoreStatus(nil), in.StrategyRebalance...)
	}
	out.CashSweep = rpc.CloneCashSweepStatus(in.CashSweep)
	out.CurrencyLeveling = rpc.CloneCurrencyLevelingStatus(in.CurrencyLeveling)
	out.Blockers = append([]rpc.TradingBlocker(nil), in.Blockers...)
	if in.MarketEvents != nil {
		events := *in.MarketEvents
		events.Flags = append([]rpc.MarketEventFlag(nil), in.MarketEvents.Flags...)
		events.SourceHealth = append([]rpc.SourceHealth(nil), in.MarketEvents.SourceHealth...)
		events.BorrowFeeCoverage = append([]rpc.MarketEventBorrowFeeCoverage(nil), in.MarketEvents.BorrowFeeCoverage...)
		for i := range events.BorrowFeeCoverage {
			if feeRate := in.MarketEvents.BorrowFeeCoverage[i].FeeRate; feeRate != nil {
				value := *feeRate
				events.BorrowFeeCoverage[i].FeeRate = &value
			}
			if failure := in.MarketEvents.BorrowFeeCoverage[i].LastFailure; failure != nil {
				copy := *failure
				events.BorrowFeeCoverage[i].LastFailure = &copy
			}
		}
		events.WarningDetails = append([]rpc.DataWarning(nil), in.MarketEvents.WarningDetails...)
		if in.MarketEvents.BySymbol != nil {
			events.BySymbol = make(map[string][]rpc.MarketEventFlag, len(in.MarketEvents.BySymbol))
			for sym, flags := range in.MarketEvents.BySymbol {
				events.BySymbol[sym] = append([]rpc.MarketEventFlag(nil), flags...)
			}
		}
		out.MarketEvents = &events
	}
	return out
}

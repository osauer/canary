// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func (e *proposalEngine) installSnapshot(snap rpc.TradeProposalSnapshot, show bool, extraEvents ...proposallog.Event) error {
	if e.server != nil && proposallog.ProposalsPersistable(snap) && proposallog.ProposalsValid(snap) {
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
	// change: their identity is daily (proposallog.MarkIdentity includes
	// MarkDate), so a revision frozen across midnight still owes the new
	// day's mark.
	newRevision := snap.Revision != prevRevision
	newMarkDate := snap.AsOf.Format(time.DateOnly) != prevMarkDate
	var generated []proposallog.Event
	if newRevision {
		generated = append(generated, extraEvents...)
		for _, prop := range snap.Proposals {
			ev := proposallog.EventFor("generated", prop, snap.AsOf, "", "", "proposal generated")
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
	if proposallog.ProposalsPersistable(snap) {
		if e.store == nil {
			return errors.New("proposal store is not attached")
		}
		digest, digestOK := proposallog.ProposalsDigest(snap)
		e.mu.Lock()
		lag := snap.AsOf.Sub(e.lastPersistedAsOf)
		skipSave := len(generated) == 0 && digestOK && e.lastPersisted && e.lastPersistedStore == e.store && e.lastPersistedDigest == digest &&
			lag >= 0 && lag < proposallog.ProposalsIdlePersistInterval
		if skipSave {
			e.unsaved = new(proposalrow.CloneSnapshot(snap))
		}
		e.mu.Unlock()
		if !skipSave {
			if err := e.store.SaveCurrentWithEvents(context.Background(), snap, generated); err != nil {
				return fmt.Errorf("persist proposal snapshot: %w", err)
			}
			e.mu.Lock()
			e.unsaved = nil
			e.mu.Unlock()
			if digestOK {
				e.mu.Lock()
				e.lastPersisted, e.lastPersistedDigest, e.lastPersistedStore, e.lastPersistedAsOf = true, digest, e.store, snap.AsOf
				e.mu.Unlock()
			}
		}
	}
	e.replaceSnapshot(snap)
	for _, prop := range snap.Proposals {
		if (newRevision || newMarkDate) && e.server != nil && e.server.engines.proposalOutcomes != nil {
			if err := e.server.engines.proposalOutcomes.AppendMark(proposallog.DailyMark(prop, snap.AsOf)); err != nil {
				e.server.warnf("trade proposal outcomes: append daily mark: %v", err)
			}
		}
	}
	if show {
		e.appendShownEvents(snap)
	}
	return nil
}

// saveUnsaved stores the last snapshot whose save was put off, so an orderly
// restart continues from exactly what was served. Only a crash can continue
// from figures up to proposallog.ProposalsIdlePersistInterval old. The caller
// has stopped the refresh loop.
func (e *proposalEngine) saveUnsaved(ctx context.Context) error {
	if e == nil || e.store == nil {
		return nil
	}
	e.mu.Lock()
	unsaved := e.unsaved
	e.unsaved = nil
	e.mu.Unlock()
	if unsaved == nil {
		return nil
	}
	return e.store.SaveCurrentWithEvents(ctx, *unsaved, nil)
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
	e.snapshot = proposalrow.CloneSnapshot(snap)
	e.mu.Unlock()
}

func (e *proposalEngine) preserveSnapshotOnRefreshFailure(scope stateio.BrokerScope, autoStatus rpc.AutoTradeStatus, policyStatus rpc.ProtectionPolicyStatus, blockers []rpc.TradingBlocker, show bool) (rpc.TradeProposalSnapshot, bool) {
	e.mu.Lock()
	snap := proposalrow.CloneSnapshot(e.snapshot)
	e.mu.Unlock()
	if !proposallog.ProposalsUsable(snap) || !proposallog.ProposalsUnderPolicy(snap, policyStatus) {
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

func (e *proposalEngine) appendShownEvents(snap rpc.TradeProposalSnapshot) {
	for _, prop := range snap.Proposals {
		e.appendEvent(proposallog.EventFor("shown", prop, e.clock(), "", "", "proposal shown"))
	}
}

func (e *proposalEngine) appendBlocked(prop rpc.TradeProposal, key, revision string, blockers []rpc.TradingBlocker, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	} else if len(blockers) > 0 {
		msg = blockers[0].Message
	}
	ev := proposallog.EventFor("blocked", prop, e.clock(), "", "", msg)
	if ev.Key == "" {
		ev.Key = strings.TrimSpace(key)
	}
	if ev.Revision == "" {
		ev.Revision = strings.TrimSpace(revision)
	}
	e.appendEvent(ev)
}

func (e *proposalEngine) appendEvent(ev proposallog.Event) error {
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
	_, ok := e.ignored[proposallog.IgnoreKey(scope, key)]
	return ok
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

func (e *proposalEngine) rowRevision(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope stateio.BrokerScope, p rpc.TradeProposal, previous rpc.TradeProposalSnapshot) string {
	revision := proposalrow.RowRevision(policy, sources, scope, p)
	if e == nil || p.Bucket != rpc.TradeProposalBucketMandateReduction || p.Mandate == nil {
		return revision
	}
	// Upgrading the revision format is not a new order. Keep the existing
	// record's identity until the saved proposal proves its holding changed.
	// Without that baseline, keep the old outcome rather than infer a fill.
	legacy := proposalrow.NewRevisionBasis(policy, sources, scope)
	legacy.Row = slices.DeleteFunc(proposalrow.RevisionTerms(p), func(term string) bool {
		return strings.HasPrefix(term, "mandate-position:")
	})
	legacyRevision := legacy.Hash()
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
		if prior, ok := proposalrow.Served(previous, p.Key); ok {
			if prior.Revision != legacyRevision || prior.PositionQuantity != p.PositionQuantity {
				return revision
			}
		}
	}
	return legacyRevision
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

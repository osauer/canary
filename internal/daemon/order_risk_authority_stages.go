// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The stages of bindPreviewOrderRiskAuthority, in the order it runs them.
// Each refuses drift or control violations before any broker order ID is
// reserved or preview token is consumed.

// bindRiskPrechecks enforces the pre-portfolio admission gates: pending
// option-exercise conflict, staged-order interference on hand-placed/strategy
// drafts, a valid transaction binding on the broker session the token was
// reviewed on, unchanged trading-control generation
// across preview and admission, and no concurrent open order on the same
// strategy group.
func (s *Server) bindRiskPrechecks(ctx context.Context, ra *riskAuthorityBindRun) error {
	if err := s.pendingExerciseOrderBlocker(ctx, ra.status, ra.draft); err != nil {
		return err
	}
	if stagedRefusalApplies(ra.payload.HandPlaced, ra.payload.Scope, ra.draft.Source) {
		// An order staged on the underlying between this review and its
		// send is caught here (handPlacedStagedRefusal).
		if err := s.handPlacedStagedRefusal(ra.draft, ra.payload.Scope, ra.payload.Replace.Quantity); err != nil {
			return fmt.Errorf("%w: %v", ErrTradingDisabled, err)
		}
	}
	if ra.binding == nil {
		return brokerWriteTransactionDriftError()
	}
	if err := tokenSessionRefusal(ra.payload, ra.binding); err != nil {
		return err
	}
	_, controlGeneration := s.effectiveTradingControlSnapshot()
	if controlGeneration != ra.binding.tradingControlGeneration || controlGeneration != ra.payload.TradingControlGeneration {
		return fmt.Errorf("%w: trading controls changed after preview; preview again", ErrTradingDisabled)
	}
	if ra.draft.StrategyGroup != nil {
		if err := s.ensureNoOtherOpenStrategyOrder(ra.status, ra.draft.StrategyGroup.StrategyID, ra.draft.OrderRef); err != nil {
			return err
		}
	}
	return nil
}

// bindRiskPositionAuthority recaptures position authority on the bound broker
// session (or synthesizes test-only authority when running under an isolated
// unit-test binding) and refuses any drift in portfolio generation, account,
// before/after impact, or proven base currency since the preview token was
// signed.
func (s *Server) bindRiskPositionAuthority(ctx context.Context, ra *riskAuthorityBindRun) error {
	var err error
	if ra.binding.testOnly && s.testSeams.orderRiskAuthorityForTest == nil && s.testSeams.orderPreviewPositionImpact == nil {
		ra.current = orderPositionAuthority{
			Impact: ra.payload.Position, Generation: ra.payload.PortfolioGeneration,
			Health:                 ibkrlib.PortfolioStreamHealth{Account: ra.payload.PortfolioAccount, ProjectionGeneration: ra.payload.PortfolioGeneration},
			EvidenceAt:             ra.payload.PortfolioEvidenceAt,
			BaseCurrency:           ra.payload.BaseCurrency,
			TestOnly:               true,
			BaseCurrencyProvenance: ra.payload.BaseCurrencyProvenance,
		}
		if ra.current.Generation == 0 {
			ra.current.Generation = 1
			ra.current.Health.ProjectionGeneration = 1
		}
		if ra.current.Health.Account == "" {
			ra.current.Health.Account = ra.status.Account
		}
		if ra.current.BaseCurrency == "" {
			ra.current.BaseCurrency = strings.ToUpper(strings.TrimSpace(ra.draft.Contract.Currency))
			ra.current.BaseCurrencyProvenance = ibkrlib.AccountBaseCurrencyExplicitTag
		}
	} else if ra.draft.Roll != nil {
		ra.current, err = s.captureBoundRollPositionAuthority(ctx, ra.binding.connector, ra.binding.session, ra.status, *ra.draft.Roll)
		if err != nil {
			return err
		}
	} else if ra.draft.StrategyGroup != nil {
		ra.current, err = s.captureBoundStrategyPositionAuthority(ctx, ra.binding.connector, ra.binding.session, ra.status, *ra.draft.StrategyGroup)
		if err != nil {
			return err
		}
	} else {
		ra.current, err = s.captureBoundOrderPositionAuthority(ctx, ra.binding.connector, ra.binding.session, ra.status, ra.draft.Contract, ra.draft.Action, ra.draft.Quantity)
		if err != nil {
			return err
		}
	}
	expectedGeneration := ra.payload.PortfolioGeneration
	expectedAccount := ra.payload.PortfolioAccount
	expectedBase := ra.payload.BaseCurrency
	expectedBaseProvenance := ra.payload.BaseCurrencyProvenance
	expectedImpact := ra.payload.Position
	// Focused test fixtures that mint payloads directly predate the v4
	// authority fields. Production v4 tokens are minted only by previewOrder
	// and always carry all three; this compatibility branch is reachable only
	// through an explicit in-process position seam.
	if ra.current.TestOnly && expectedGeneration == 0 && expectedAccount == "" && expectedBase == "" {
		expectedGeneration = ra.current.Generation
		expectedAccount = ra.current.Health.Account
		expectedBase = ra.current.BaseCurrency
		expectedBaseProvenance = ra.current.BaseCurrencyProvenance
		expectedImpact = ra.current.Impact
	}
	if !sameOrderPositionAuthority(ra.current, expectedGeneration, expectedAccount, expectedImpact, expectedBase, expectedBaseProvenance) {
		return positionAuthorityError(ra.current, expectedAccount, expectedImpact, expectedBase, expectedBaseProvenance,
			fmt.Errorf("%w: portfolio risk authority changed after preview; preview again", ErrTradingDisabled))
	}
	return nil
}

// portfolioMovedError is the refusal of an order whose own line, account,
// currency and session stand as reviewed while another line of the portfolio
// changed, or the broker reported on some order meanwhile. It names the cause
// alone: whether anything was sent is for the send's own evidence
// (placeRefusal).
type portfolioMovedError struct{ err error }

func (e *portfolioMovedError) Error() string { return e.err.Error() }
func (e *portfolioMovedError) Unwrap() error { return e.err }

// positionAuthorityError returns err, the refusal of an order whose position
// evidence is no longer the reviewed one, as a portfolioMovedError when only
// the portfolio's generation differs.
func positionAuthorityError(current orderPositionAuthority, account string, impact rpc.OrderPositionImpact, base string, provenance ibkrlib.AccountBaseCurrencyProvenance, err error) error {
	if sameOrderPositionAuthority(current, current.Generation, account, impact, base, provenance) {
		return &portfolioMovedError{err: err}
	}
	return err
}

// bindRiskOptionExitEvidence verifies that a signed directional option-exit
// token still matches the bound session's portfolio projection, terminal
// exposure fingerprint, and bounded collection lifetime, recording its expiry
// and terminal fingerprint for the first-byte wire guard.
func (s *Server) bindRiskOptionExitEvidence(ra *riskAuthorityBindRun) error {
	if ra.payload.OptionExitEconomics == nil {
		return nil
	}
	if ra.binding.connector == nil {
		return brokerWriteTransactionDriftError()
	}
	projection, ok := ra.binding.connector.CapturePortfolioProjectionForSession(ra.binding.session)
	if !ok || projection.Generation != ra.current.Generation {
		return brokerWriteTransactionDriftError()
	}
	terminal := s.optionExitTerminalEvidence(projection.Positions, s.orderNow())
	if optionexit.EvidenceHash(terminal) != ra.payload.OptionExitEconomics.TerminalFingerprint {
		return fmt.Errorf("%w: terminal exposure authority changed", ErrTradingDisabled)
	}
	scope := optionExitBookScope{
		Scope:        ra.binding.scope,
		Session:      fmt.Sprintf("%p/%d/%v", ra.binding.connector, ra.binding.connectorEpoch, ra.binding.session),
		Generation:   ra.current.Generation,
		BaseCurrency: ra.current.BaseCurrency,
		Terminal:     terminal,
	}
	if err := validateOptionExitTokenEvidence(ra.payload.OptionExitEconomics, optionExitScopeHash(scope), ra.current.Generation, s.orderNow()); err != nil {
		return err
	}
	ra.binding.optionExitExpiresAt = ra.payload.OptionExitEconomics.AsOf.Add(optionexit.EvidenceBudget)
	ra.binding.optionExitTerminalFingerprint = ra.payload.OptionExitEconomics.TerminalFingerprint
	return nil
}

// bindRiskNotionalAndLimits re-reads protective-exit and delta-reduction
// exemption evidence, fetches current base-currency FX notional on the bound
// session, and validates the order limits against both the signed notional and
// the current FX notional.
func (s *Server) bindRiskNotionalAndLimits(ctx context.Context, ra *riskAuthorityBindRun) error {
	signedNotional := ra.payload.NotionalAuthority
	if ra.current.TestOnly && signedNotional.QuoteNotional == 0 {
		signedNotional = orderNotionalAuthority{
			QuoteNotional: ra.payload.Notional, ContractCurrency: ra.draft.Contract.Currency,
			BaseNotional: ra.payload.Notional, BaseCurrency: ra.current.BaseCurrency, BasePerContract: 1,
			EvidenceAt: s.orderNow(), Source: orderFXSourceIdentity,
		}
	}
	// The exemptions read their evidence again at admission: a hand order
	// entered after the preview withdraws the protective exit or the
	// delta-reducing exit, and the underlying's delta is measured from the
	// positions as they are now. A modify excludes its own target order.
	// The delta is read against the larger of the signed and the current
	// notional, so a cap that binds only after FX drift still finds its
	// measurement.
	ra.exitInventory = s.captureProtectiveExitInventory(ctx, ra.status, ra.draft, ra.current.Impact, ra.payload.Replace)
	ra.limits = s.orderLimitsInForce(ra.current.BaseCurrency)
	var fxAuthority *orderPreviewBrokerAuthority
	if !ra.binding.testOnly {
		fxAuthority = &orderPreviewBrokerAuthority{
			connector: ra.binding.connector, connectorEpoch: ra.binding.connectorEpoch, session: ra.binding.session,
		}
	}
	if err := s.admitBuyBack(ctx, ra); err != nil {
		return err
	}
	if err := s.admitRoll(ctx, ra); err != nil {
		return err
	}
	var err error
	ra.currentNotional, err = s.captureOrderNotionalAuthority(ctx, fxAuthority, signedNotional.QuoteNotional, ra.draft.Contract.Currency, ra.current.BaseCurrency, orderFXQuoteBudget)
	if err != nil {
		return err
	}
	bindNotional := signedNotional
	if ra.currentNotional.BaseNotional > signedNotional.BaseNotional {
		bindNotional = ra.currentNotional
	}
	ra.deltaEvidence = s.captureDeltaReductionEvidence(ctx, ra.status, ra.draft, ra.current.Impact, ra.limits, bindNotional)
	limits := s.buyBackOrderCaps(ra.limits, bindNotional.BaseNotional, ra.draft, ra.current.Impact, ra.payload.Scope == rpc.OrderTokenScopeStage)
	if err := validateOrderRiskAuthority(limits, ra.draft, ra.current.Impact, signedNotional, ra.current.BaseCurrency, ra.exitInventory, ra.deltaEvidence); err != nil {
		return fmt.Errorf("%w: signed preview risk authority is invalid: %v", ErrTradingDisabled, err)
	}
	if err := validateOrderRiskAuthority(limits, ra.draft, ra.current.Impact, ra.currentNotional, ra.current.BaseCurrency, ra.exitInventory, ra.deltaEvidence); err != nil {
		return fmt.Errorf("%w: current trading controls reject the order: %v", ErrTradingDisabled, err)
	}
	return nil
}

// bindRiskPolicyAndMandateGates checks mandate option-premium limits (binding
// correlated fill evidence when returned), the drawdown brake, and the mandate
// budget gate.
func (s *Server) bindRiskPolicyAndMandateGates(ctx context.Context, ra *riskAuthorityBindRun) error {
	premiumFillBinding, err := s.prepareMandatePremium(ctx, ra.draft, ra.current.Impact)
	if err != nil {
		return fmt.Errorf("%w: Mandate premium: %v", ErrTradingDisabled, err)
	}
	if premiumFillBinding != nil {
		ra.binding.reduceFillEvidence = premiumFillBinding
	}
	staging := ra.payload.Scope == rpc.OrderTokenScopeStage
	rollPasses := s.stagedRollPasses(ra.draft, ra.limits, max(ra.payload.NotionalAuthority.BaseNotional, ra.currentNotional.BaseNotional), staging)
	if err := s.riskPolicyBrakeErrorFor(ra.draft, ra.current.Impact, staging, rollPasses); err != nil {
		return err
	}
	return s.mandateBudgetGateError(ra.draft, ra.current.Impact)
}

// bindRiskSpecialAuthorities revalidates stock-entry Add admission and
// whole-book index-future hedge authority when the draft requires them.
func (s *Server) bindRiskSpecialAuthorities(ctx context.Context, ra *riskAuthorityBindRun) error {
	if s.stockAddRequired(ra.draft, ra.current.Impact) {
		if ra.draft.Add == nil {
			return fmt.Errorf("%w: equity Add policy now applies; preview again", ErrTradingDisabled)
		}
		// A staging review attaches the Add review as a placing review does
		// (order_preview.go), so the stage step admits it on the same evidence
		// rather than refusing every staged stock buy on a policy with
		// stock-entry admission (TestStagedStockBuyUnderStockEntryAdmission).
		if ra.payload.Scope != rpc.OrderTokenScopePlace && ra.payload.Scope != rpc.OrderTokenScopeProtectedAdd && ra.payload.Scope != rpc.OrderTokenScopeStage {
			return fmt.Errorf("%w: Add modification needs a new review", ErrTradingDisabled)
		}
		addEvidence, addErr := s.validateStockAddDraft(ctx, ra.draft, ra.payload.WhatIf)
		if addErr != nil {
			return fmt.Errorf("%w: Add held: %v", ErrTradingDisabled, addErr)
		}
		if addEvidence.input.CurrentQuantity != ra.current.Impact.Before || addEvidence.portfolioGeneration != ra.current.Generation && !ra.current.TestOnly {
			return fmt.Errorf("%w: portfolio changed during Add admission", ErrTradingDisabled)
		}
		ra.binding.stockAddReview = &addEvidence.review
		ra.binding.stockAddQueueAdmission = addEvidence.queueAdmission
		ra.binding.stockAddOrdersGeneration = addEvidence.ordersGeneration
		ra.binding.stockAddAccount = addEvidence.account
	}
	if ra.draft.Source == hedgeOrderSource && bookdelta.IsIndexFutureContract(ra.draft.Contract) {
		ra.binding.riskBaseCurrency = ra.current.BaseCurrency
		hedge, err := s.prepareIndexHedgeAuthority(ctx, *ra.binding, ra.draft, ra.current.Generation)
		if err != nil {
			return fmt.Errorf("%w: hedge admission: %v", ErrTradingDisabled, err)
		}
		ra.binding.indexHedge = hedge
	}
	return nil
}

// bindRiskCommit records the validated draft, position, notional, and
// exemption authorities onto the transaction binding for brokerWireGuard.
func (s *Server) bindRiskCommit(ra *riskAuthorityBindRun) {
	ra.binding.riskBound = true
	ra.binding.riskDraft = ra.draft
	ra.binding.riskPosition = ra.current.Impact
	ra.binding.riskPortfolioGeneration = ra.current.Generation
	ra.binding.riskPortfolioAccount = ra.current.Health.Account
	ra.binding.riskBaseCurrency = ra.current.BaseCurrency
	ra.binding.riskBaseCurrencyProvenance = ra.current.BaseCurrencyProvenance
	ra.binding.riskNotional = ra.currentNotional
	ra.binding.riskProtectiveExit = ra.exitInventory
	ra.binding.riskDeltaReduction = ra.deltaEvidence
}

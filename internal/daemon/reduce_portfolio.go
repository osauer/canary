// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/reduction"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

// maxBasketLegs bounds how many real orders one portfolio sweep can fan out
// to. A book whose sweep would touch more eligible positions than this
// returns a basket-level blocker and places nothing — a sanity backstop
// against a runaway one-tap action. Disclosure-only rows (delta_unavailable)
// never count toward this cap.
const maxBasketLegs = 25

// 0.1% of NLV

// legContext bounds one leg's quote/WhatIf/place so a single stuck leg cannot
// drain the basket budget; it never exceeds the parent deadline.
func legContext(parent context.Context, timeoutMs int) (context.Context, context.CancelFunc) {
	budget := max(time.Duration(timeoutMs)*time.Millisecond, 15*time.Second)
	budget = min(budget, 30*time.Second)
	if dl, ok := parent.Deadline(); ok {
		budget = min(budget, time.Until(dl)-basketAnswerReserve)
	}
	if budget <= 0 {
		ctx, cancel := context.WithCancel(parent)
		cancel()
		return ctx, cancel
	}
	return context.WithTimeout(parent, budget)
}

// basketAnswerReserve is the end of the basket's time kept for its answer: no
// leg works in it.
const basketAnswerReserve = 500 * time.Millisecond

// basketTimeUp reports a basket with no time left for a leg.
func basketTimeUp(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() != nil || ok && time.Until(deadline) <= basketAnswerReserve
}

// basketTimeUpBlocker is the refusal of a leg the basket had no time for. It
// is only for a leg whose order was never handed to the broker write path.
func basketTimeUpBlocker() rpc.TradingBlocker {
	return rpc.TradingBlocker{Code: "basket_time_up", Message: "the basket's time ran out before this leg's turn; nothing was sent for it", Action: "Preview the legs that are left and submit them again."}
}

// basketTimeNote names the basket's end as the cause of a leg refused under
// way, whose check then failed on whatever it was waiting for. The refusal
// keeps its code, and an order that may have reached the broker its words.
func basketTimeNote(ctx context.Context, b rpc.TradingBlocker) rpc.TradingBlocker {
	if basketTimeUp(ctx) && (b.Code == "preview_failed" || b.Code == "submit_failed") {
		b.Message = "the basket's time ran out during this leg; its order was not sent: " + b.Message
	}
	return b
}

// basketRules is the Rulebook evaluation the legs of one basket share: read
// when the first leg needs it, once, within one leg's time. Every fill makes
// the kept evaluation obsolete, and each leg evaluated the whole book again
// for warnings that never refuse an order.
func (s *Server) basketRules(ctx context.Context, timeoutMs int) func() *rpc.RulesResult {
	return sync.OnceValue(func() *rpc.RulesResult {
		rulesCtx, cancel := legContext(ctx, timeoutMs)
		defer cancel()
		return s.rulesForPreview(rulesCtx)
	})
}

// reduceLegPrepare sizes and previews one candidate through the gated order
// path. It returns the leg (with disclosure + per-leg blockers) and, when the
// leg is submit-eligible, the raw preview so the caller can redeem its token.
// A nil preview means the leg is terminal (blocked/not eligible) — never
// placed. rules is the basket's shared Rulebook evaluation (basketRules).
func (s *Server) reduceLegPrepare(ctx context.Context, c reduction.Candidate, timeoutMs int, adaptive string, rules func() *rpc.RulesResult) (rpc.TradeProposalReduceLeg, *rpc.OrderPreviewResult) {
	leg := reduction.LegBase(c)
	if len(c.Blockers) > 0 {
		leg.Blockers = c.Blockers
		return leg, nil
	}
	if basketTimeUp(ctx) {
		leg.Blockers = []rpc.TradingBlocker{basketTimeUpBlocker()}
		return leg, nil
	}
	// A leg never sells beyond what Canary's own working orders leave of the
	// line.
	qty := c.Qty
	if reduction.Eligible(c.Row) {
		action := rpc.OrderActionSell
		if c.Row.Quantity < 0 {
			action = rpc.OrderActionBuy
		}
		committed, blockers := s.reduceCommittedSales(orderbook.HeldContract(c.Row, orderbook.WireSecType(c.Row.SecType)), action)
		var free float64
		if len(blockers) == 0 {
			free, blockers = reduceFreeQuantity(c.Row.Quantity, committed, c.Row.Symbol)
		}
		if len(blockers) > 0 {
			leg.Blockers = blockers
			return leg, nil
		}
		freeAbs, _ := orderbook.CloseQuantity(free)
		qty = min(qty, freeAbs)
		leg.CommittedQuantity = committed
	}
	prep, blockers := reduction.PrepareQuantity(c.Row, qty, timeoutMs, adaptive, s.reduceOrderLimits())
	if len(blockers) > 0 {
		leg.Blockers = blockers
		return leg, nil
	}
	leg.Action = prep.Action
	leg.ReduceQuantity = prep.Qty
	// Working orders can leave less capacity than the selected allocation.
	// Report only the relief of the quantity this preview will actually trade.
	if c.Qty > 0 {
		leg.RiskContributionCut *= float64(prep.Qty) / float64(c.Qty)
	}
	legCtx, cancel := legContext(ctx, timeoutMs)
	defer cancel()
	preview, err := s.previewOrderFor(legCtx, prep.Params, previewBasis{rules: rules})
	if err != nil {
		leg.Blockers = []rpc.TradingBlocker{basketTimeNote(ctx, rpc.TradingBlocker{Code: "preview_failed", Message: err.Error(), Action: "Refresh positions and preview again."})}
		return leg, nil
	}
	leg.Notional = preview.Notional
	leg.NotionalCurrency = preview.Draft.Contract.Currency
	if c.Row.FXRate != nil && *c.Row.FXRate > 0 {
		base := preview.Notional * *c.Row.FXRate
		leg.NotionalBase = &base
	}
	leg.PreviewTokenID = preview.PreviewTokenID
	leg.SubmitEligible = preview.SubmitEligible
	leg.Preview = sanitizeProposalPreviewForProposal(preview, rpc.TradeProposal{})
	leg.Terms = reduction.TermsFor(preview.Draft, preview.Quote, preview.PreviewTokenID, preview.PreviewTokenExpiresAt, prep.AlgoNote)
	if b := reduceCloseReduceBlockers(preview); len(b) > 0 {
		leg.Blockers = b
		return leg, nil
	}
	if !preview.SubmitEligible {
		leg.Blockers = previewNotSubmitEligibleBlockers(preview)
		return leg, nil
	}
	return leg, preview
}

func (s *Server) reduceLegSubmit(ctx context.Context, c reduction.Candidate, timeoutMs int, origin, adaptive string, rules func() *rpc.RulesResult) rpc.TradeProposalReduceLeg {
	leg, preview := s.reduceLegPrepare(ctx, c, timeoutMs, adaptive, rules)
	if preview == nil {
		return leg // terminal: blocked or not submit-eligible; nothing placed
	}
	if basketTimeUp(ctx) {
		leg.Blockers = []rpc.TradingBlocker{basketTimeUpBlocker()}
		return leg
	}
	legCtx, cancel := legContext(ctx, timeoutMs)
	defer cancel()
	place, err := s.proposalPlaceOrder(legCtx, rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken, TimeoutMs: timeoutMs, Origin: origin})
	if err != nil {
		leg.Blockers = []rpc.TradingBlocker{basketTimeNote(ctx, reducePlaceBlocker(err))}
		return leg
	}
	leg.Placed = place.Accepted
	leg.Place = place
	leg.OrderRef = place.OrderRef
	leg.Message = place.Message
	return leg
}

func (s *Server) reducePortfolioPreview(ctx context.Context, p rpc.TradeProposalReducePortfolioParams) (*rpc.TradeProposalReducePortfolioResult, error) {
	if len(p.ProposalKeys) > 0 || p.Mode == rpc.ReduceModeProposals {
		return s.reduceProposalsPlan(ctx, p), nil
	}
	if p.Mode == rpc.ReduceModeHedge {
		return s.reduceHedgePlan(ctx, p), nil
	}
	now := s.reduceClock()
	res := &rpc.TradeProposalReducePortfolioResult{Percent: p.Percent, AsOf: now}
	cands, pos, adaptive, ok, err := s.prepareReducePortfolioBasket(ctx, p, res)
	if err != nil || !ok {
		return res, err
	}
	rules := s.basketRules(ctx, p.TimeoutMs)
	for _, c := range cands {
		if p.PlanOnly {
			res.Legs = append(res.Legs, reduction.PlanLeg(c))
			continue
		}
		leg, preview := s.reduceLegPrepare(ctx, c, p.TimeoutMs, adaptive, rules)
		if preview != nil {
			// The signed token leaves with the preview so the exact leg can
			// be submitted later; a leg that is not submit-eligible has none.
			leg.PreviewToken = preview.PreviewToken
		}
		res.Legs = append(res.Legs, leg)
	}
	s.reduceMandateScores(ctx, res, reduction.TradeChanges(res.Legs))
	res.TradeCostBase, res.TradeCostUnknown = s.reduceTradeCost(ctx, res.Legs, pos)
	reduction.Aggregate(res, false)
	if res.Mode == rpc.ReduceModeNet && !p.PlanOnly {
		reduction.Review(res, pos, cands)
	}
	if p.PlanOnly {
		// A plan is never a basket to submit: its legs are planned or
		// blocked, and its total is the planned legs' marks.
		res.PlanOnly, res.Accepted, res.EligibleCount, res.BlockedCount, res.TotalNotional = true, false, 0, 0, 0
		for i, leg := range res.Legs {
			res.Legs[i].SubmitEligible = false
			if len(leg.Blockers) > 0 {
				res.BlockedCount++
			} else if leg.NotionalBase != nil {
				res.TotalNotional += *leg.NotionalBase
			}
		}
		res.Message = fmt.Sprintf("%d planned · %d blocked of %d legs", res.LegCount-res.BlockedCount, res.BlockedCount, res.LegCount)
	}
	return res, nil
}

// reducePortfolioSelect reads the keep list, takes the locked lines out of
// the book, and selects the legs for the requested mode. An unreadable keep
// list blocks the sweep: it never runs as if nothing were locked.
func (s *Server) reducePortfolioSelect(ctx context.Context, p rpc.TradeProposalReducePortfolioParams, pos *rpc.PositionsResult, res *rpc.TradeProposalReducePortfolioResult) ([]reduction.Candidate, []rpc.TradingBlocker) {
	locks, err := s.holdingLocks(ctx)
	if err != nil {
		return nil, []rpc.TradingBlocker{{Code: "locks_unavailable", Message: "the locked holdings could not be read: " + err.Error(), Action: "Retry; nothing is reduced while the keep list is unknown."}}
	}
	coverPos, cerr := s.positionsWithPendingSoldCalls(ctx, pos, s.currentBrokerStateScope(), nil)
	if cerr != nil {
		return nil, []rpc.TradingBlocker{{
			Code:    previewUncoveredShortCode,
			Message: "Canary cannot tell whether this sweep takes the cover from a pending short call: " + cerr.Error() + "; preview again",
			Action:  "Refresh open orders and preview the sweep again; nothing was sent.",
		}}
	}
	book, kept := reduction.UnlockedBook(pos, locks)
	if coverPos == nil {
		coverPos = book
	}
	covered := func(row rpc.PositionView) float64 { return bookdelta.SharesCoveringShortOptions(coverPos, row) }
	res.Mode = p.Mode
	switch p.Mode {
	case "", rpc.ReduceModeNet:
		res.Mode = rpc.ReduceModeNet
		if len(p.Sectors) > 0 || p.MinBeta > 0 {
			return nil, []rpc.TradingBlocker{{Code: "bad_request", Message: "sectors and min_beta narrow a longs or all sweep, not a net one", Action: "Choose mode longs or all."}}
		}
		cands, netDelta, netComplete, target, blockers := reduction.NetSweep(book, reduction.ExposureBook(pos, locks), p.Percent, covered)
		res.NetDollarDeltaBefore, res.NetDeltaIncomplete, res.TargetDollarDelta, res.Kept = netDelta, !netComplete, target, kept
		return cands, blockers
	case rpc.ReduceModeLongs, rpc.ReduceModeAll:
		if p.MinBeta < 0 {
			return nil, []rpc.TradingBlocker{{Code: "bad_request", Message: "min_beta cannot be negative", Action: "Choose a beta of zero or more."}}
		}
		cands, scoped := reduction.ScopedSweep(book, p, s.reduceScopeFacts(ctx, book, p), covered)
		res.Kept = append(kept, scoped...)
		return cands, nil
	default:
		return nil, []rpc.TradingBlocker{{Code: "bad_request", Message: fmt.Sprintf("unknown reduce mode %q", p.Mode), Action: "Choose net, longs or all."}}
	}
}

func (s *Server) reducePortfolioSubmit(ctx context.Context, p rpc.TradeProposalReducePortfolioParams) (*rpc.TradeProposalReducePortfolioResult, error) {
	now := s.reduceClock()
	res := &rpc.TradeProposalReducePortfolioResult{Percent: p.Percent, AsOf: now}
	// Write gate before the dedupe replay: a freeze engaged between the
	// original call and a RequestRef retry must surface as a blocker, not
	// replay a pre-freeze "ok" result.
	if blockers := s.proposalSubmitWriteBlockers(p.Origin); len(blockers) > 0 {
		res.Blockers = blockers
		return res, nil
	}
	if e, ok := s.reduceReplay(p.RequestRef); ok && e.basket != nil {
		clone := *e.basket
		clone.Replayed = true
		return &clone, nil
	}
	if p.PlanOnly || len(p.ProposalKeys) > 0 || p.Mode == rpc.ReduceModeHedge && len(p.PreviewTokens) == 0 {
		res.Blockers = []rpc.TradingBlocker{{Code: "bad_request", Message: "a plan is preview-only, and a hedge is placed from its previewed token", Action: "Preview the basket, then submit its tokens; nothing was sent."}}
		return res, nil
	}
	if len(p.PreviewTokens) > 0 {
		// The tokens carry the legs' terms; the percent is a preview input.
		return s.reducePortfolioSubmitTokens(ctx, p, res)
	}
	cands, _, adaptive, ok, err := s.prepareReducePortfolioBasket(ctx, p, res)
	if err != nil {
		return nil, err
	}
	if !ok {
		return res, nil
	}
	rules := s.basketRules(ctx, p.TimeoutMs)
	for _, c := range cands {
		res.Legs = append(res.Legs, s.reduceLegSubmit(ctx, c, p.TimeoutMs, p.Origin, adaptive, rules))
	}
	reduction.Aggregate(res, true)
	res.RequestRef = strings.TrimSpace(p.RequestRef)
	s.reduceRemember(p.RequestRef, reduceDedupeEntry{basket: res})
	return res, nil
}

// prepareReducePortfolioBasket validates percent bounds and adaptive priority,
// reads positions, selects candidate legs, enforces maxBasketLegs, and stamps
// BaseCurrency on res. When err != nil, callers return (nil, err).
func (s *Server) prepareReducePortfolioBasket(ctx context.Context, p rpc.TradeProposalReducePortfolioParams, res *rpc.TradeProposalReducePortfolioResult) ([]reduction.Candidate, *rpc.PositionsResult, string, bool, error) {
	if p.Percent <= 0 || p.Percent > 100 {
		res.Blockers = []rpc.TradingBlocker{{Code: "bad_request", Message: fmt.Sprintf("percent %d must be between 1 and 100", p.Percent), Action: "Choose 25, 50, 75, or 100."}}
		return nil, nil, "", false, nil
	}
	adaptive, blockers := reduction.AdaptivePriority(p.AdaptivePriority)
	if len(blockers) > 0 {
		res.Blockers = blockers
		return nil, nil, "", false, nil
	}
	pos, err := s.reducePositions(ctx)
	if err != nil {
		return nil, nil, "", false, err
	}
	cands, blockers := s.reducePortfolioSelect(ctx, p, pos, res)
	if len(blockers) > 0 {
		res.Blockers = blockers
		return nil, nil, "", false, nil
	}
	if actionable := reduction.Actionable(cands); actionable > maxBasketLegs {
		res.Blockers = []rpc.TradingBlocker{{Code: "too_many_legs", Message: fmt.Sprintf("portfolio sweep would place %d orders, above the %d-leg cap", actionable, maxBasketLegs), Action: "Trim individual holdings instead."}}
		return nil, nil, "", false, nil
	}
	if pos.Portfolio != nil {
		res.BaseCurrency = pos.Portfolio.BaseCurrency
	}
	return cands, pos, adaptive, true, nil
}

// reducePortfolioSubmitTokens places the legs of a reviewed basket at exactly
// their reviewed terms: each token is taken through the reduce submit checks
// and placed on its own, so one refused leg never holds another, and the
// whole basket is remembered under its RequestRef. A leg that an earlier fill
// overtook before its order went out is checked afresh and sent at the same
// terms, or not at all (reduceRecheckLeg). The write gate and the replay have
// already run.
func (s *Server) reducePortfolioSubmitTokens(ctx context.Context, p rpc.TradeProposalReducePortfolioParams, res *rpc.TradeProposalReducePortfolioResult) (*rpc.TradeProposalReducePortfolioResult, error) {
	res.RequestRef = strings.TrimSpace(p.RequestRef)
	if len(p.PreviewTokens) > maxBasketLegs {
		res.Blockers = []rpc.TradingBlocker{{Code: "too_many_legs", Message: fmt.Sprintf("the basket names %d legs, above the %d-leg cap", len(p.PreviewTokens), maxBasketLegs), Action: "Submit fewer legs; nothing was sent."}}
		return res, nil
	}
	pos, err := s.reducePositions(ctx)
	if err != nil {
		res.Blockers = []rpc.TradingBlocker{{Code: "positions_unavailable", Message: err.Error(), Action: "Retry once the daemon has refreshed positions; nothing was sent."}}
		return res, nil
	}
	if pos != nil && pos.Portfolio != nil {
		res.BaseCurrency = pos.Portfolio.BaseCurrency
	}
	locks, err := s.holdingLocks(ctx)
	if err != nil {
		res.Blockers = []rpc.TradingBlocker{{Code: "locks_unavailable", Message: "the locked holdings could not be read: " + err.Error(), Action: "Retry; nothing was sent."}}
		return res, nil
	}
	rules := s.basketRules(ctx, p.TimeoutMs)
	seen := make(map[string]struct{}, len(p.PreviewTokens))
	for _, token := range p.PreviewTokens {
		token = strings.TrimSpace(token)
		if _, dup := seen[token]; dup {
			res.Legs = append(res.Legs, rpc.TradeProposalReduceLeg{Blockers: []rpc.TradingBlocker{{Code: "token_duplicate", Message: "this leg's token appears twice in the basket", Action: "Submit each leg once; the repeat was not sent."}}})
			continue
		}
		seen[token] = struct{}{}
		if basketTimeUp(ctx) {
			payload, blockers := s.reduceVerifyToken(token)
			res.Legs = append(res.Legs, reduceLegFromTokenOutcome(reduceTokenOutcome{payload: payload, verified: len(blockers) == 0, blockers: []rpc.TradingBlocker{basketTimeUpBlocker()}}))
			continue
		}
		out := s.reduceTokenLeg(ctx, token, pos, p.TimeoutMs, p.Origin, locks.Resolve(pos).Locked)
		if out.moved {
			out = s.reduceRecheckLeg(ctx, out, p.TimeoutMs, p.Origin, rules)
		}
		res.Legs = append(res.Legs, reduceLegFromTokenOutcome(out))
	}
	reduction.Aggregate(res, true)
	s.reduceRemember(p.RequestRef, reduceDedupeEntry{basket: res})
	return res, nil
}

// failedAttempt is what the refused send of a leg left behind.
type failedAttempt struct {
	// consumed is true when the refusal came at the wire, after the token was
	// spent on it.
	consumed bool
	// stopLeft says what the holding is left with when one of Canary's own
	// stops was changed for the sale; empty when none was.
	stopLeft string
}

func failedAttemptOf(err error) (a failedAttempt) {
	_, a.consumed = errors.AsType[*orderTransmitError](err)
	if stop, changed := errors.AsType[*stopChangedError](err); changed {
		a.stopLeft = "; " + stop.left
	}
	return a
}

// reduceRecheckLeg places a reviewed basket leg whose order was refused because
// another line of the portfolio changed, as the fill of an earlier leg changes
// it: its token no longer bound, or the fill arrived between that and the
// order's first byte. Only a leg whose order provably never reached the broker
// comes here (placeRefusal). The token is not brought up to date: it is spent,
// and the same order goes through the whole preview again, every gate and a
// fresh WhatIf included, at the limit that was reviewed. It is placed on that
// fresh preview only when everything the person confirmed is as it was
// (recheckChange).
//
// A leg gets one such check. One that is itself overtaken by a fill, refused or
// changed is not sent, and one whose send is unclear is never sent again. The
// review's own expiry still ends it.
//
// The first try may have changed Canary's own stop for the sale. The stop then
// already fits what the sale leaves, and stays so when the leg goes out; a leg
// that finally does not says what the holding is left with.
func (s *Server) reduceRecheckLeg(ctx context.Context, reviewed reduceTokenOutcome, timeoutMs int, origin string, rules func() *rpc.RulesResult) (out reduceTokenOutcome) {
	payload := reviewed.payload
	if payload.Draft.Source != orderbook.SourceReduction {
		return reviewed // a hedge sale opens a short: its token is good as reviewed or not at all
	}
	out = reviewed
	defer func() {
		if len(out.blockers) > 0 {
			out.blockers = slices.Clone(out.blockers)
			out.blockers[0].Message += reviewed.attempt.stopLeft
		}
	}()
	refuse := func(code, message string) reduceTokenOutcome {
		out.blockers = []rpc.TradingBlocker{{Code: code, Message: message, Action: "Preview the legs that are left and submit them again; nothing was sent for this one."}}
		return out
	}
	expired := func() bool { return !s.reduceClock().Before(payload.ExpiresAt) }
	if basketTimeUp(ctx) {
		out.blockers = []rpc.TradingBlocker{basketTimeUpBlocker()}
		return out
	}
	if expired() {
		return refuse("token_expired", "the review expired before this leg's turn")
	}
	if err := s.spendReviewedToken(ctx, payload, reviewed.attempt.consumed); err != nil {
		if errors.Is(err, orderbook.ErrOrderPreviewTokenAlreadyUsed) {
			out.blockers = []rpc.TradingBlocker{reducePlaceBlocker(err)}
			return out
		}
		return refuse("recheck_unavailable", "the reviewed token could not be retired before a fresh check: "+err.Error())
	}

	draft := payload.Draft
	params := rpc.OrderPreviewParams{
		Action: draft.Action, Contract: draft.Contract, Quantity: draft.Quantity, OrderType: draft.OrderType, TIF: draft.TIF,
		Strategy: draft.Strategy, Allowance: draft.Allowance, TriggerMethod: draft.TriggerMethod, OutsideRTH: draft.OutsideRTH,
		AdaptivePriority: draft.AdaptivePriority, Source: draft.Source, RegisterEntry: draft.RegisterEntry, HandPlaced: payload.HandPlaced, TimeoutMs: timeoutMs,
	}
	checkCtx, cancel := legContext(ctx, timeoutMs)
	defer cancel()
	preview, err := s.previewOrderFor(checkCtx, params, previewBasis{rules: rules, reviewed: &draft})
	if err != nil {
		return refuse("recheck_refused", "checked again after an earlier fill, the leg is refused: "+err.Error())
	}
	if !preview.SubmitEligible {
		out.blockers = previewNotSubmitEligibleBlockers(preview)
		return out
	}
	fresh, err := s.orders.orderTokens.verify(preview.PreviewToken)
	if err != nil {
		return refuse("recheck_refused", "the fresh check cannot be read back: "+err.Error())
	}
	if change := recheckChange(payload, fresh); change != "" {
		return refuse("recheck_changed", "checked again after an earlier fill, the leg is not what was reviewed: "+change)
	}
	switch {
	case expired():
		return refuse("token_expired", "the review expired while this leg was checked again")
	case basketTimeUp(ctx):
		out.blockers = []rpc.TradingBlocker{basketTimeUpBlocker()}
		return out
	}

	placeCtx, stop := legContext(ctx, timeoutMs)
	defer stop()
	place, err := s.proposalPlaceOrder(placeCtx, rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken, TimeoutMs: timeoutMs, Origin: origin})
	if err != nil {
		refusal, moved := s.placeRefusal(fresh.TokenID, err)
		if moved {
			return refuse("recheck_overtaken", "another fill changed the portfolio while this leg was checked again; it is checked once and was not sent"+failedAttemptOf(err).stopLeft)
		}
		out.blockers = []rpc.TradingBlocker{basketTimeNote(ctx, refusal)}
		if out.blockers[0].Code == "submit_unclear" {
			out.sentOn = rpc.ReduceSentOnRecheck
		}
		return out
	}
	if reviewed.attempt.stopLeft != "" {
		s.infof("reviewed basket: %s was sent after its recheck; Canary's own stop, changed for its first try, fits what the sale leaves", place.OrderRef)
	}
	out.place, out.sentOn, out.blockers = place, rpc.ReduceSentOnRecheck, nil
	return out
}

// spendReviewedToken retires a reviewed token before its leg is checked again,
// so that it can never send that order too. A token that already sent one, or
// was retired before, is refused. The caller holds brokerWriteMu.
//
// Remembering it in memory is enough. The place path refuses a remembered token
// (placeReserveLinkAndStage) for as long as the daemon runs, and the token is
// good on no other session, one after a restart included (token_session.go).
//
// consumed is for the token whose own attempt was refused at the wire: that
// attempt used it, and sent nothing.
func (s *Server) spendReviewedToken(ctx context.Context, payload orderPreviewTokenPayload, consumed bool) error {
	if s.orders.orderJournal == nil {
		return fmt.Errorf("the order journal is unavailable")
	}
	store, err := s.orders.orderJournal.CoreStore()
	if err != nil {
		return err
	}
	used, err := store.PreviewTokenConsumed(ctx, corestore.HashPreviewTokenID(payload.TokenID))
	if err != nil {
		return err
	}
	now := s.reduceClock()
	maps.DeleteFunc(s.brokerWrites.reduceRechecked, func(_ string, expires time.Time) bool { return !now.Before(expires) })
	if _, retired := s.brokerWrites.reduceRechecked[payload.TokenID]; used != consumed || retired {
		return fmt.Errorf("%w: this leg was already sent or checked again", orderbook.ErrOrderPreviewTokenAlreadyUsed)
	}
	if s.brokerWrites.reduceRechecked == nil {
		s.brokerWrites.reduceRechecked = make(map[string]time.Time)
	}
	s.brokerWrites.reduceRechecked[payload.TokenID] = payload.ExpiresAt
	return nil
}

// recheckChange names what a fresh check of a reviewed leg changed, or "". The
// two signed drafts are compared field by field and whole, so that a field
// added later counts by default; only the reference, which every preview makes
// anew, may differ. Of the evidence around them, the line's own position, the
// account, the session and the trading controls must be the reviewed ones. The
// token, its times, the quote, the notional and the portfolio generation are
// the fresh check's own.
func recheckChange(reviewed, fresh orderPreviewTokenPayload) string {
	if !sameOrderPositionImpact(reviewed.Position, fresh.Position) {
		return fmt.Sprintf("%s was held as %s and is now %s", reviewed.Draft.Contract.Symbol, formatPositionQuantity(reviewed.Position.Before), formatPositionQuantity(fresh.Position.Before))
	}
	was, is := reviewed.Draft, fresh.Draft
	was.OrderRef, is.OrderRef = "", ""
	var changed []string
	a, b := reflect.ValueOf(was), reflect.ValueOf(is)
	for i := range a.NumField() {
		if !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
			changed = append(changed, a.Type().Field(i).Name)
		}
	}
	if len(changed) > 0 {
		return "the order's " + strings.Join(changed, ", ") + " changed"
	}
	switch {
	case reviewed.Scope != fresh.Scope || reviewed.HandPlaced != fresh.HandPlaced:
		return "the kind of order changed"
	case reviewed.Account != fresh.Account || reviewed.Mode != fresh.Mode || reviewed.Endpoint != fresh.Endpoint || reviewed.ClientID != fresh.ClientID ||
		reviewed.PortfolioAccount != fresh.PortfolioAccount || reviewed.BaseCurrency != fresh.BaseCurrency || reviewed.BaseCurrencyProvenance != fresh.BaseCurrencyProvenance:
		return "the account changed"
	case reviewed.BrokerSession != fresh.BrokerSession:
		return "the broker session changed"
	case reviewed.AuthorityEpoch != fresh.AuthorityEpoch || reviewed.SignerGeneration != fresh.SignerGeneration || reviewed.TradingControlGeneration != fresh.TradingControlGeneration:
		return "the trading controls changed"
	}
	return ""
}

// reviewedLimitStands holds a reviewed limit to today's quote and returns the
// allowance it was priced with. The quote must be one a new limit could be
// priced from, and the market not already beyond the reviewed worst price.
func reviewedLimitStands(reviewed rpc.OrderDraft, contract rpc.ContractParams, quote rpc.OrderQuoteSnapshot) (*rpc.OrderAllowanceLimit, error) {
	if reviewed.Allowance == nil || reviewed.Strategy != rpc.OrderStrategyAllowanceLimit {
		return nil, errBadRequest("only a reduction priced within an allowance is checked again")
	}
	if _, _, err := allowanceLimitPrice(reviewed.Action, reviewed.Allowance, nil, contract, quote); err != nil {
		return nil, err
	}
	if _, blockers := reducePriceBoundCheck(reviewed, quote, quote); len(blockers) > 0 {
		return nil, refusePreview(errBadRequest(blockers[0].Message), blockers[0])
	}
	allowance := *reviewed.Allowance
	return &allowance, nil
}

// reduceLegFromTokenOutcome writes a token outcome into a basket leg: the
// reviewed terms, the position the leg was checked against, and the place
// outcome or the blockers. The risk-contribution fields stay zero: a
// tokened basket reports what was sent, not a fresh delta allocation.
func reduceLegFromTokenOutcome(out reduceTokenOutcome) rpc.TradeProposalReduceLeg {
	leg := rpc.TradeProposalReduceLeg{SentOn: out.sentOn}
	if out.verified {
		draft := out.payload.Draft
		leg.ConID = draft.Contract.ConID
		leg.Symbol = strings.ToUpper(strings.TrimSpace(draft.Contract.Symbol))
		leg.SecType = draft.Contract.SecType
		leg.Action = draft.Action
		leg.ReduceQuantity = draft.Quantity
		leg.PreviewTokenID = out.payload.TokenID
		leg.SubmitEligible = true
		leg.Terms = reduction.TermsFor(draft, out.payload.Quote, out.payload.TokenID, out.payload.ExpiresAt, reduction.AlgoNoteFor(draft))
		leg.Notional = float64(draft.Quantity) * draft.LimitPrice * float64(orderbook.ContractMultiplier(draft.Contract))
		leg.NotionalCurrency = draft.Contract.Currency
	}
	if out.rowFound {
		leg.PositionQuantity = out.row.Quantity
		leg.PositionUnrealizedPnL = out.row.UnrealizedPnL
		if out.row.UnrealizedPnLBase != nil {
			v := *out.row.UnrealizedPnLBase
			leg.PositionUnrealizedPnLBase = &v
		}
		if out.verified && out.row.FXRate != nil && *out.row.FXRate > 0 {
			base := leg.Notional * *out.row.FXRate
			leg.NotionalBase = &base
		}
	}
	if len(out.blockers) > 0 {
		leg.Blockers = out.blockers
		return leg
	}
	leg.Placed = out.place.Accepted
	leg.Place = out.place
	leg.OrderRef = out.place.OrderRef
	leg.Message = out.place.Message
	return leg
}

func (s *Server) handleTradeProposalsReducePortfolioPreview(ctx context.Context, req *rpc.Request) (*rpc.TradeProposalReducePortfolioResult, error) {
	var p rpc.TradeProposalReducePortfolioParams
	if err := decodeFor(api.TradeProposalsReducePortfolioPreview, req.Params, &p); err != nil {
		return nil, err
	}
	return s.reducePortfolioPreview(ctx, p)
}

func (s *Server) handleTradeProposalsReducePortfolioSubmit(ctx context.Context, req *rpc.Request) (*rpc.TradeProposalReducePortfolioResult, error) {
	var p rpc.TradeProposalReducePortfolioParams
	if err := decodeFor(api.TradeProposalsReducePortfolioSubmit, req.Params, &p); err != nil {
		return nil, err
	}
	// Serialize the whole basket against every other broker writer that
	// takes brokerWriteMu (R1): one lock around all legs, matching
	// handleTradeProposalsSubmit's discipline. handleOrderCancel stays
	// outside it.
	s.brokerWrites.brokerWriteMu.Lock()
	defer s.brokerWrites.brokerWriteMu.Unlock()
	return s.reducePortfolioSubmit(ctx, p)
}

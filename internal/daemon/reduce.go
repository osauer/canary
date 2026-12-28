// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/reduction"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A percent reduction is priced as a worst price (not a band around the
// reviewed mid): its limit sits the policy's allowance beyond the touch
// (risk-policy.toml [order_limits] reduce_allowance_pct, and
// reduce_option_allowance_pct with at least one tick), so it can fill at once
// in a fast market while the broker fills it at the best price available
// and Adaptive, where the order carries it, works toward the mid first. The
// limit the owner confirmed never moves. A tokened submit refuses only when
// the market is already beyond it (beyond_worst_price); a market that moved
// the other way is no reason to refuse.

// reduceDedupeTTL is how long a submit RequestRef is remembered so a
// double-tap or client retry replays the prior result instead of placing again.
const reduceDedupeTTL = 90 * time.Second

// reduceDedupeEntry is one remembered reduce submit, single or basket.
type reduceDedupeEntry struct {
	at     time.Time
	single *rpc.TradeProposalReduceResult
	basket *rpc.TradeProposalReducePortfolioResult
}

// prepareReduce resolves the holding for a single-position trim and delegates to
// prepareReduceForRow. Any returned blockers are terminal (no token minted) and
// carry remediation. It performs no broker write — the caller routes the result
// through previewOrder/placeOrder.
func (s *Server) prepareReduce(ctx context.Context, p rpc.TradeProposalReduceParams) (reduction.Prepared, []rpc.TradingBlocker, error) {
	posResult, err := s.reducePositions(ctx)
	if err != nil {
		return reduction.Prepared{}, nil, err
	}
	coverPos, cerr := s.positionsWithPendingSoldCalls(ctx, posResult, s.currentBrokerStateScope(), nil)
	if cerr != nil {
		return reduction.Prepared{}, []rpc.TradingBlocker{{
			Code:    previewUncoveredShortCode,
			Message: "Canary cannot tell whether this reduction takes the cover from a pending short call: " + cerr.Error() + "; preview again",
			Action:  "Refresh open orders and preview the reduction again; nothing was sent.",
		}}, nil
	}
	row, blockers := reduceTargetRowWithCover(posResult, coverPos, p.ConID, p.Symbol)
	if len(blockers) > 0 {
		return reduction.Prepared{Row: row}, blockers, nil
	}
	free := row.Quantity
	if reduceSingleEligible(row) {
		action := rpc.OrderActionSell
		if row.Quantity < 0 {
			action = rpc.OrderActionBuy
		}
		committed, blockers := s.reduceCommittedSales(orderbook.HeldContract(row, orderbook.WireSecType(row.SecType)), action)
		if len(blockers) == 0 {
			free, blockers = reduceFreeQuantity(row.Quantity, committed, row.Symbol)
		}
		if len(blockers) > 0 {
			return reduction.Prepared{Row: row, Hedge: reduction.ProtectiveShort(row)}, blockers, nil
		}
	}
	prep, blockers := prepareReduceForRow(row, p, s.reduceOrderLimits(), free)
	prep.Committed = math.Abs(row.Quantity) - math.Abs(free)
	return prep, blockers, nil
}

func reduceTargetRowWithCover(pos, coverPos *rpc.PositionsResult, conID int, symbol string) (rpc.PositionView, []rpc.TradingBlocker) {
	row, blockers := reduction.Find(pos, conID, symbol)
	if len(blockers) > 0 {
		return rpc.PositionView{}, blockers
	}
	// A contract a strategy also holds reduces only its own line, the
	// contracts outside the strategy (strategy_line.go).
	line, b := strategyFreeLine(pos, row)
	if b != nil {
		return row, []rpc.TradingBlocker{*b}
	}
	row.Quantity = line
	if bookdelta.IsStockType(row.SecType) {
		if coverPos == nil {
			coverPos = pos
		}
		if covered := bookdelta.SharesCoveringShortOptions(coverPos, row); covered > 0 {
			free := max(0, math.Abs(row.Quantity)-covered)
			if free < 1 {
				return row, []rpc.TradingBlocker{{
					Code:    previewUncoveredShortCode,
					Message: fmt.Sprintf("all shares of %s cover short options; reducing them would leave short options uncovered", strings.ToUpper(strings.TrimSpace(row.Symbol))),
					Action:  "Close the short options first or close both legs together.",
				}}
			}
			if row.Quantity < 0 {
				row.Quantity = -free
			} else {
				row.Quantity = free
			}
		}
	}
	return row, nil
}

// reduceOrderLimits is the loaded policy's [order_limits] table, nil when no
// policy is loaded; a reduction then cannot be priced and says so.
func (s *Server) reduceOrderLimits() *risk.ConstitutionOrderLimits {
	if s == nil {
		return nil
	}
	if snap := s.policies.riskPolicies.snapshot(); snap.policy != nil {
		return snap.policy.OrderLimits
	}
	return nil
}

// reducePositions is the one positions read behind a reduce preview, sweep
// and tokened submit; tests replace it through positionsForTest.
func (s *Server) reducePositions(ctx context.Context) (*rpc.PositionsResult, error) {
	var pos *rpc.PositionsResult
	var err error
	if s.testSeams.positionsForTest != nil {
		pos, err = s.testSeams.positionsForTest(ctx)
	} else {
		pos, err = s.handlePositionsList(ctx, &rpc.Request{})
	}
	if err != nil || pos == nil {
		return pos, err
	}
	var held []reduceHeldPosition
	for _, rows := range [][]rpc.PositionView{pos.Stocks, pos.Options} {
		for _, row := range rows {
			if reduceSingleEligible(row) {
				held = append(held, reduceHeldPosition{orderbook.HeldContract(row, orderbook.WireSecType(row.SecType)), row.Quantity})
			}
		}
	}
	if _, err := s.ensureReduceFillCoherence(ctx, held, 0); err != nil {
		return nil, err
	}
	return pos, nil
}

// prepareReduceForRow applies the hedge exclusion, sizes the order, and builds
// the gated preview params for an already-resolved position row. It is the
// single-position trim's primitive: it never reads positions or writes to the
// broker. Terminal blockers (not_reducible, hedge_excluded, percent_too_small,
// ...) come back with the row echoed so callers can disclose what was acted on.
// free is the part of the line Canary's own working orders do not already
// sell; the percentage applies to it.
func prepareReduceForRow(row rpc.PositionView, p rpc.TradeProposalReduceParams, limits *risk.ConstitutionOrderLimits, free float64) (reduction.Prepared, []rpc.TradingBlocker) {
	hedge := reduction.ProtectiveShort(row)
	if !reduceSingleEligible(row) {
		return reduction.Prepared{Row: row, Hedge: hedge}, []rpc.TradingBlocker{{Code: "not_reducible", Message: fmt.Sprintf("%s %s is not eligible for a percentage reduce", row.Symbol, orderbook.WireSecType(row.SecType)), Action: "The reduce action covers stocks/ETFs, long options and a held short index hedge."}}
	}
	if hedge && !p.IncludeHedges {
		return reduction.Prepared{Row: row, Hedge: hedge}, []rpc.TradingBlocker{{Code: "hedge_excluded", Message: fmt.Sprintf("%s is a protective short (hedge) and is excluded from the reduce workflow", row.Symbol), Action: "Set include_hedges to trim this hedge deliberately."}}
	}
	adaptive, blockers := reduction.AdaptivePriority(p.AdaptivePriority)
	if len(blockers) > 0 {
		return reduction.Prepared{Row: row, Hedge: hedge}, blockers
	}
	qty, blockers := reduction.QuantityForPercent(free, p.Percent)
	if len(blockers) > 0 {
		return reduction.Prepared{Row: row, Hedge: hedge}, blockers
	}
	allowance, blockers := reduction.AllowanceFor(limits, row)
	if len(blockers) > 0 {
		return reduction.Prepared{Row: row, Hedge: hedge}, blockers
	}
	prep := reduction.Prepare(row, qty, p.TimeoutMs, adaptive, allowance)
	prep.Hedge = hedge
	return prep, nil
}

// reduceClock returns the daemon clock, honoring the test override.
func (s *Server) reduceClock() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// orderTransmitError is a place error raised after the attempt was journaled
// and the transmit began: unless the transport proves nothing was written,
// the order may be at the broker.
type orderTransmitError struct{ err error }

func (e *orderTransmitError) Error() string { return e.err.Error() }
func (e *orderTransmitError) Unwrap() error { return e.err }

// reducePlaceBlocker is a reduction's refusal for a place error: a transmit
// that may have reached the broker is submit_unclear, never a refusal that
// reads as "nothing was sent"; a consumed token and every error before the
// transmit keep their codes.
func reducePlaceBlocker(err error) rpc.TradingBlocker {
	if errors.Is(err, orderbook.ErrOrderPreviewTokenAlreadyUsed) {
		return rpc.TradingBlocker{Code: "token_consumed", Message: err.Error(), Action: "This token was already submitted; check open orders, then preview again for a further reduction."}
	}
	if _, ok := errors.AsType[*orderTransmitError](err); ok && ibkrlib.SendDispositionOf(err) != ibkrlib.SendDispositionDefinitelyUnsent {
		return rpc.TradingBlocker{Code: "submit_unclear", Message: err.Error(), Action: "The order may have reached the broker; check open orders before another reduction."}
	}
	return rpc.TradingBlocker{Code: "submit_failed", Message: err.Error(), Action: "Reconcile open orders before retrying."}
}

// placeRefusal is reducePlaceBlocker for a reviewed leg. overtaken is true
// when the leg was refused only because the portfolio moved, or the broker
// reported on another order, and its order provably never reached the broker:
// it was refused before anything was sent, or the transport proves that no
// byte was written and the order journal holds the attempt as unsent. Doubt
// between the two leaves the send unclear.
func (s *Server) placeRefusal(tokenID string, err error) (b rpc.TradingBlocker, overtaken bool) {
	b = reducePlaceBlocker(err)
	if _, moved := errors.AsType[*portfolioMovedError](err); !moved || b.Code != "submit_failed" {
		return b, false
	}
	if _, transmitted := errors.AsType[*orderTransmitError](err); !transmitted {
		return b, true
	}
	if s.reviewedSendOutcome(tokenID) != orderbook.OrderSendFailedUnsent {
		return rpc.TradingBlocker{Code: "submit_unclear", Message: "the order journal does not confirm that nothing was sent: " + b.Message, Action: "The order may have reached the broker; check open orders before another reduction."}, false
	}
	return b, true
}

// reviewedSendOutcome is what the order journal proves about the send of a
// reviewed token; unclear when it cannot be read.
func (s *Server) reviewedSendOutcome(tokenID string) orderbook.OrderSendOutcome {
	journal, err := s.readOrderJournal()
	if err != nil {
		return orderbook.OrderSendUnclear
	}
	var events []orderbook.OrderJournalEvent
	for ev := range journal.Rows.All() {
		if ev.PreviewTokenID == tokenID {
			events = append(events, ev)
		}
	}
	outcome, _ := orderbook.OrderJournalSendOutcome(events, tokenID)
	return outcome
}

// reduceCommittedSales is what Canary's own working orders already sell (or
// buy, for a short) of the holding: the remaining quantity of every open
// order Canary placed on the exact contract in the reduction's direction,
// including the remaining contracts sold by each working combo leg,
// its own stops aside, which the one-cancels-all link and the stop guard
// keep within the line. Hand orders in TWS are the owner's and do not count.
func (s *Server) reduceCommittedSales(contract rpc.ContractParams, action string) (float64, []rpc.TradingBlocker) {
	inventory, ok := s.journalOrderViewsForInventory()
	if !ok {
		return 0, []rpc.TradingBlocker{{Code: "orders_unavailable", Message: "Canary's order journal cannot be read, so its working reductions of this holding are unknown", Action: "Retry once the journal reads; nothing was sent."}}
	}
	scope := s.currentBrokerStateScope()
	committed := 0.0
	for i := range inventory.views {
		v := &inventory.views[i]
		if !protectiveStopGuardCanaryPlaced(v, scope) || isProtectiveStopOrderType(v.OrderType) {
			continue
		}
		order := journalOrderIdentity(*v)
		order.Remaining = orderbook.Remaining(*v)
		order.Legs = inventory.legsOf(v)
		quantity := order.competesWith(contract, action)
		if math.IsNaN(quantity) || math.IsInf(quantity, 0) {
			return 0, []rpc.TradingBlocker{{Code: "orders_unavailable", Message: "Canary cannot determine how much a working combo would trade of this holding", Action: "Reconcile the working combo in Orders, then preview again; nothing was sent."}}
		}
		committed += quantity
	}
	return committed, nil
}

// reduceFreeQuantity is the part of a held line Canary's own working orders
// do not already sell, or the blocker when nothing is left.
func reduceFreeQuantity(held float64, committed float64, symbol string) (float64, []rpc.TradingBlocker) {
	free := math.Abs(held) - committed
	if math.Floor(free+1e-9) < 1 {
		return 0, []rpc.TradingBlocker{{Code: "reduce_already_working", Message: fmt.Sprintf("Canary's working orders already sell %s of the %s held of %s", formatPositionQuantity(committed), formatPositionQuantity(math.Abs(held)), strings.ToUpper(strings.TrimSpace(symbol))), Action: "Wait for the working reduction, or cancel it in Orders and reduce again; nothing was sent."}}
	}
	if held < 0 {
		return -free, nil
	}
	return free, nil
}

// reducePriceBoundCheck holds the market to the reviewed worst price: a sale
// is refused when the current bid is already below its limit, a purchase
// when the ask is above it. The reviewed limit is never re-priced.
func reducePriceBoundCheck(draft rpc.OrderDraft, reviewed, current rpc.OrderQuoteSnapshot) (rpc.TradeProposalReducePriceBound, []rpc.TradingBlocker) {
	bound, ok := reduction.PriceBound(draft, reviewed)
	if !ok {
		return bound, []rpc.TradingBlocker{{Code: "price_bound_unavailable", Message: "the reviewed terms state no worst price", Action: "Preview again; nothing was sent."}}
	}
	touch := current.Bid
	if bound.Side == "ask" {
		touch = current.Ask
	}
	if touch == nil || !positiveFinite(*touch) {
		return bound, []rpc.TradingBlocker{{Code: "quote_unavailable", Message: "no current " + bound.Side + " to check the reviewed worst price against", Action: "Preview again once a live quote is available; nothing was sent."}}
	}
	if (bound.Side == "bid" && *touch < bound.WorstPrice-1e-9) || (bound.Side == "ask" && *touch > bound.WorstPrice+1e-9) {
		where := "below"
		if bound.Side == "ask" {
			where = "above"
		}
		return bound, []rpc.TradingBlocker{{Code: "beyond_worst_price", Message: fmt.Sprintf("the %s is %.4f, %s the reviewed worst price %.4f (%.2f%% beyond the reviewed %s %.4f)", bound.Side, *touch, where, bound.WorstPrice, bound.AllowancePct, bound.Side, bound.Reference), Action: "Preview again at the current market; the reviewed limit was not sent."}}
	}
	return bound, nil
}

// reduceAttachPreview fills the token, terms and sanitized preview of one
// minted reduce preview into the result.
func reduceAttachPreview(res *rpc.TradeProposalReduceResult, preview *rpc.OrderPreviewResult, algoNote string) {
	res.PreviewToken = preview.PreviewToken
	res.PreviewTokenID = preview.PreviewTokenID
	res.PreviewTokenExpiresAt = preview.PreviewTokenExpiresAt
	res.SubmitEligible = preview.SubmitEligible
	res.Preview = sanitizeProposalPreviewForProposal(preview, rpc.TradeProposal{})
	res.Terms = reduction.TermsFor(preview.Draft, preview.Quote, preview.PreviewTokenID, preview.PreviewTokenExpiresAt, algoNote)
}

func (s *Server) tradeProposalReducePreview(ctx context.Context, p rpc.TradeProposalReduceParams) (*rpc.TradeProposalReduceResult, error) {
	now := s.reduceClock()
	prep, blockers, err := s.prepareReduce(ctx, p)
	if err != nil {
		return nil, err
	}
	if len(blockers) > 0 {
		res := reduction.ResultBase(prep, p.Percent, now)
		res.Blockers = blockers
		return &res, nil
	}
	preview, err := s.previewOrder(ctx, prep.Params)
	if err != nil {
		res := reduction.ResultBase(prep, p.Percent, now)
		res.Blockers = []rpc.TradingBlocker{{Code: "preview_failed", Message: err.Error(), Action: "Refresh positions and preview again."}}
		return &res, nil
	}
	res := reduction.ResultBase(prep, p.Percent, now)
	if blockers := reduceCloseReduceBlockers(preview); len(blockers) > 0 {
		res.Blockers = blockers
		return &res, nil
	}
	reduceAttachPreview(&res, preview, prep.AlgoNote)
	if !preview.SubmitEligible {
		res.PreviewToken = ""
		res.Blockers = previewNotSubmitEligibleBlockers(preview)
		return &res, nil
	}
	res.Accepted = true
	return &res, nil
}

func (s *Server) tradeProposalReduceSubmit(ctx context.Context, p rpc.TradeProposalReduceParams) (*rpc.TradeProposalReduceResult, error) {
	now := s.reduceClock()
	// Write gate before the dedupe replay: a freeze engaged between the
	// original call and a RequestRef retry must surface as a blocker, not
	// replay a pre-freeze result.
	if blockers := s.proposalSubmitWriteBlockers(p.Origin); len(blockers) > 0 {
		res := rpc.TradeProposalReduceResult{ConID: p.ConID, Percent: p.Percent, Blockers: blockers, AsOf: now}
		return &res, nil
	}
	if e, ok := s.reduceReplay(p.RequestRef); ok && e.single != nil {
		clone := *e.single
		clone.Replayed = true
		return &clone, nil
	}
	if strings.TrimSpace(p.PreviewToken) != "" {
		res, err := s.reduceSubmitToken(ctx, p, now)
		if err != nil {
			return nil, err
		}
		s.reduceRemember(p.RequestRef, reduceDedupeEntry{single: res})
		return res, nil
	}
	prep, blockers, err := s.prepareReduce(ctx, p)
	if err != nil {
		return nil, err
	}
	if len(blockers) > 0 {
		res := reduction.ResultBase(prep, p.Percent, now)
		res.Blockers = blockers
		return &res, nil
	}
	preview, err := s.previewOrder(ctx, prep.Params)
	if err != nil {
		res := reduction.ResultBase(prep, p.Percent, now)
		res.Blockers = []rpc.TradingBlocker{{Code: "preview_failed", Message: err.Error(), Action: "Refresh positions and preview again."}}
		return &res, nil
	}
	res := reduction.ResultBase(prep, p.Percent, now)
	reduceAttachPreview(&res, preview, prep.AlgoNote)
	res.PreviewToken = "" // consumed below; a submit never hands the token out
	if blockers := reduceCloseReduceBlockers(preview); len(blockers) > 0 {
		res.Blockers = blockers
		return &res, nil
	}
	if !preview.SubmitEligible {
		res.Blockers = previewNotSubmitEligibleBlockers(preview)
		return &res, nil
	}
	place, err := s.proposalPlaceOrder(ctx, rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken, TimeoutMs: p.TimeoutMs, Origin: p.Origin})
	if err != nil {
		res.Blockers = []rpc.TradingBlocker{reducePlaceBlocker(err)}
		return &res, nil
	}
	res.Accepted = place.Accepted
	res.Place = place
	res.OrderRef = place.OrderRef
	res.Message = place.Message
	res.RequestRef = strings.TrimSpace(p.RequestRef)
	s.reduceRemember(p.RequestRef, reduceDedupeEntry{single: &res})
	return &res, nil
}

// reduceTokenOutcome is one reduce token taken through the submit checks:
// the verified payload and the current row when the token read, the bound
// the market was held to, and either the place result or the blockers that
// stopped it. Nothing is sent when blockers is non-empty.
type reduceTokenOutcome struct {
	tokenID  string
	payload  orderPreviewTokenPayload
	verified bool
	row      rpc.PositionView
	rowFound bool
	bound    rpc.TradeProposalReducePriceBound
	place    *rpc.OrderPlaceResult
	blockers []rpc.TradingBlocker
	// moved is true when the order was refused only because the portfolio
	// moved and provably never reached the broker (placeRefusal).
	moved   bool
	attempt failedAttempt
	// sentOn is what the order went to the broker on, or may have: the
	// reviewed token or a fresh check. Empty when none was sent.
	sentOn string
}

// reduceVerifyToken checks that a token is a current, submit-eligible reduce
// preview of this daemon's gate: the signature, authority epoch, expiry,
// mode, account and endpoint are the order path's own checks; the source
// keeps an ordinary order preview out of the reduce path, whose further
// checks assume a reduction of a held position.
func (s *Server) reduceVerifyToken(token string) (orderPreviewTokenPayload, []rpc.TradingBlocker) {
	payload, err := s.verifyPreviewTokenForPlace(token)
	if err != nil {
		code := "token_invalid"
		if errors.Is(err, errPreviewTokenExpired) {
			code = "token_expired"
		}
		return orderPreviewTokenPayload{}, []rpc.TradingBlocker{{Code: code, Message: err.Error(), Action: "Preview the reduction again and submit the new token; nothing was sent."}}
	}
	if payload.Draft.Source != orderbook.SourceReduction && payload.Draft.Source != hedgeOrderSource {
		return orderPreviewTokenPayload{}, []rpc.TradingBlocker{{Code: "token_not_reduce", Message: "the preview token is not a reduce preview", Action: "Submit a token from `proposals reduce`; an order preview goes through `order place`."}}
	}
	return payload, nil
}

// reduceTokenPositionCheck holds the reviewed quantity to the position as it
// is now: the holding must still be there on the reviewed side, and the
// reviewed reduction may not exceed what is held (a sale of at most the
// confirmed long is admitted). A changed
// position refuses in plain words; the quantity is never resized.
func reduceTokenPositionCheck(pos *rpc.PositionsResult, draft rpc.OrderDraft) (rpc.PositionView, []rpc.TradingBlocker) {
	row, blockers := reduction.Find(pos, draft.Contract.ConID, "")
	if len(blockers) > 0 {
		for i := range blockers {
			if blockers[i].Code == "position_not_found" {
				blockers[i] = rpc.TradingBlocker{Code: "position_changed", Message: fmt.Sprintf("%s is no longer held; the reviewed reduction of %d cannot be sent", strings.ToUpper(strings.TrimSpace(draft.Contract.Symbol)), draft.Quantity), Action: "Refresh positions; nothing was sent."}
			}
		}
		return rpc.PositionView{}, blockers
	}
	sell := strings.EqualFold(draft.Action, rpc.OrderActionSell)
	if (sell && row.Quantity <= 0) || (!sell && row.Quantity >= 0) {
		return row, []rpc.TradingBlocker{{Code: "position_changed", Message: fmt.Sprintf("%s is now %s, not on the reviewed side", strings.ToUpper(strings.TrimSpace(row.Symbol)), formatPositionQuantity(row.Quantity)), Action: "Preview the reduction again; nothing was sent."}}
	}
	// A short option opened against the line since the review makes it a leg.
	if sell {
		line, b := strategyFreeLine(pos, row)
		if b != nil {
			return row, []rpc.TradingBlocker{*b}
		}
		row.Quantity = line
	}
	held, _ := orderbook.CloseQuantity(row.Quantity)
	if draft.Quantity > held {
		return row, []rpc.TradingBlocker{{Code: "position_changed", Message: fmt.Sprintf("%s is now %s held; the reviewed reduction of %d exceeds it", strings.ToUpper(strings.TrimSpace(row.Symbol)), formatPositionQuantity(row.Quantity), draft.Quantity), Action: "Preview the reduction again at the current position; nothing was sent."}}
	}
	return row, nil
}

// reduceHeldRow is the held row of a contract, when the book holds it.
func reduceHeldRow(pos *rpc.PositionsResult, conID int) (rpc.PositionView, bool) {
	if pos == nil || conID <= 0 {
		return rpc.PositionView{}, false
	}
	for _, rows := range [][]rpc.PositionView{pos.Stocks, pos.Options} {
		for _, row := range rows {
			if row.ConID == conID {
				return row, true
			}
		}
	}
	return rpc.PositionView{}, false
}

func formatPositionQuantity(q float64) string {
	if q == math.Trunc(q) {
		return fmt.Sprintf("%d", int64(q))
	}
	return fmt.Sprintf("%g", q)
}

// reduceTokenLeg takes one reduce token through every submit check and, when
// all pass, places exactly the token's draft. The checks stop at the first
// refusal; a refusal here sends nothing. pos is the positions read the
// caller made once for the whole request.
// locked, when set, refuses a line the owner locked after the review: a bulk
// basket never sells a locked holding.
func (s *Server) reduceTokenLeg(ctx context.Context, token string, pos *rpc.PositionsResult, timeoutMs int, origin string, locked func(conID int) bool) reduceTokenOutcome {
	var out reduceTokenOutcome
	payload, blockers := s.reduceVerifyToken(token)
	if len(blockers) > 0 {
		out.blockers = blockers
		return out
	}
	out.payload, out.verified, out.tokenID = payload, true, payload.TokenID
	if locked != nil && locked(payload.Draft.Contract.ConID) {
		out.blockers = []rpc.TradingBlocker{{Code: "holding_locked", Message: fmt.Sprintf("%s was locked after the review; a bulk reduction never sells a locked holding", strings.ToUpper(strings.TrimSpace(payload.Draft.Contract.Symbol))), Action: "Unlock it first, or reduce it on its own; nothing was sent."}}
		return out
	}
	if payload.Draft.Source == hedgeOrderSource {
		// A hedge sale opens or adds to a short: no held row is required,
		// and the whole book's short contracts stay within max_contracts.
		if row, ok := reduceHeldRow(pos, payload.Draft.Contract.ConID); ok {
			out.row, out.rowFound = row, true
		}
		if err := s.indexFutureSessionRefusal(s.orderNow()); err != nil {
			blockers = previewFailureBlockers(err)
		} else {
			blockers = s.indexHedgeCapRefusal(payload.Draft, indexHedgeShortHeld(pos))
		}
	} else {
		var row rpc.PositionView
		row, blockers = reduceTokenPositionCheck(pos, payload.Draft)
		out.row, out.rowFound = row, row.ConID != 0
		if len(blockers) == 0 {
			// Another of Canary's sales may have gone out since the review:
			// the reviewed size must still fit what they leave unsold.
			var committed float64
			committed, blockers = s.reduceCommittedSales(payload.Draft.Contract, payload.Draft.Action)
			if len(blockers) == 0 {
				var free float64
				if free, blockers = reduceFreeQuantity(row.Quantity, committed, row.Symbol); len(blockers) == 0 && float64(payload.Draft.Quantity) > math.Abs(free)+1e-9 {
					blockers = []rpc.TradingBlocker{{Code: "reduce_already_working", Message: fmt.Sprintf("Canary's working orders already sell %s of the %s held of %s; the reviewed %d would sell beyond the line", formatPositionQuantity(committed), formatPositionQuantity(math.Abs(row.Quantity)), strings.ToUpper(strings.TrimSpace(row.Symbol)), payload.Draft.Quantity), Action: "Preview again for what is left; nothing was sent."}}
				}
			}
		}
	}
	if len(blockers) > 0 {
		out.blockers = blockers
		return out
	}
	legCtx, cancel := legContext(ctx, timeoutMs)
	defer cancel()
	quote, err := s.fetchPreviewQuoteBound(legCtx, payload.Draft.Contract, orderPreviewTimeout(timeoutMs), nil)
	if err != nil {
		out.blockers = []rpc.TradingBlocker{{Code: "quote_unavailable", Message: err.Error(), Action: "Preview again once a live quote is available; nothing was sent."}}
		return out
	}
	out.bound, blockers = reducePriceBoundCheck(payload.Draft, payload.Quote, quote)
	if len(blockers) > 0 {
		out.blockers = blockers
		return out
	}
	place, err := s.proposalPlaceOrder(legCtx, rpc.OrderPlaceParams{PreviewToken: token, TimeoutMs: timeoutMs, Origin: origin})
	if err != nil {
		var refusal rpc.TradingBlocker
		refusal, out.moved = s.placeRefusal(payload.TokenID, err)
		out.blockers = []rpc.TradingBlocker{refusal}
		out.attempt = failedAttemptOf(err)
		if refusal.Code == "submit_unclear" {
			out.sentOn = rpc.ReduceSentOnReview
		}
		return out
	}
	out.place, out.sentOn = place, rpc.ReduceSentOnReview
	return out
}

// reduceSubmitToken places exactly the reviewed terms of one reduce token.
func (s *Server) reduceSubmitToken(ctx context.Context, p rpc.TradeProposalReduceParams, now time.Time) (*rpc.TradeProposalReduceResult, error) {
	res := &rpc.TradeProposalReduceResult{Percent: p.Percent, RequestRef: strings.TrimSpace(p.RequestRef), AsOf: now}
	pos, err := s.reducePositions(ctx)
	if err != nil {
		res.Blockers = []rpc.TradingBlocker{{Code: "positions_unavailable", Message: err.Error(), Action: "Retry once the daemon has refreshed positions; nothing was sent."}}
		return res, nil
	}
	out := s.reduceTokenLeg(ctx, strings.TrimSpace(p.PreviewToken), pos, p.TimeoutMs, p.Origin, nil)
	reduceApplyTokenOutcome(res, out)
	return res, nil
}

// reduceApplyTokenOutcome writes a token outcome into the single result: the
// terms the token bound, the position it was checked against, and the place
// outcome or the blockers.
func reduceApplyTokenOutcome(res *rpc.TradeProposalReduceResult, out reduceTokenOutcome) {
	if out.verified {
		draft := out.payload.Draft
		res.ConID = draft.Contract.ConID
		res.Symbol = strings.ToUpper(strings.TrimSpace(draft.Contract.Symbol))
		res.SecType = draft.Contract.SecType
		res.Action = draft.Action
		res.ReduceQuantity = draft.Quantity
		res.PreviewTokenID = out.payload.TokenID
		res.PreviewTokenExpiresAt = out.payload.ExpiresAt
		res.SubmitEligible = true
		res.Terms = reduction.TermsFor(draft, out.payload.Quote, out.payload.TokenID, out.payload.ExpiresAt, reduction.AlgoNoteFor(draft))
	}
	if out.rowFound {
		res.PositionQuantity = out.row.Quantity
		res.HedgeLike = reduction.ProtectiveShort(out.row)
	}
	if len(out.blockers) > 0 {
		res.Blockers = out.blockers
		return
	}
	res.Accepted = out.place.Accepted
	res.Place = out.place
	res.OrderRef = out.place.OrderRef
	res.Message = out.place.Message
}

// reduceReplay returns the remembered result for a repeated RequestRef, if
// the reference is within reduceDedupeTTL.
func (s *Server) reduceReplay(ref string) (reduceDedupeEntry, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return reduceDedupeEntry{}, false
	}
	s.brokerWrites.reduceDedupeMu.Lock()
	defer s.brokerWrites.reduceDedupeMu.Unlock()
	now := s.reduceClock()
	for k, e := range s.brokerWrites.reduceDedupe {
		if now.Sub(e.at) > reduceDedupeTTL {
			delete(s.brokerWrites.reduceDedupe, k)
		}
	}
	e, ok := s.brokerWrites.reduceDedupe[ref]
	return e, ok
}

func (s *Server) reduceRemember(ref string, e reduceDedupeEntry) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return
	}
	s.brokerWrites.reduceDedupeMu.Lock()
	defer s.brokerWrites.reduceDedupeMu.Unlock()
	if s.brokerWrites.reduceDedupe == nil {
		s.brokerWrites.reduceDedupe = make(map[string]reduceDedupeEntry)
	}
	e.at = s.reduceClock()
	s.brokerWrites.reduceDedupe[ref] = e
}

// reduceCloseReduceBlockers is the defense-in-depth gate: even though the size
// is floored to the held quantity, a stale-position broker preview that
// classifies the order as anything but close/reduce fails closed here, mirroring
// proposalPreviewSafetyBlockers for the proposal path.
func reduceCloseReduceBlockers(preview *rpc.OrderPreviewResult) []rpc.TradingBlocker {
	if preview == nil {
		return []rpc.TradingBlocker{{Code: "preview_missing", Message: "order preview result is unavailable", Action: "Preview the reduce again."}}
	}
	if !orderbook.IsRiskReducing(preview.Position.Effect) {
		return []rpc.TradingBlocker{{Code: "effect_not_close_reduce", Message: fmt.Sprintf("preview effect %q is not close/reduce", preview.Position.Effect), Action: "Refresh positions and preview again; the reduce never opens, increases, or flips exposure."}}
	}
	return nil
}

func (s *Server) handleTradeProposalsReducePreview(ctx context.Context, req *rpc.Request) (*rpc.TradeProposalReduceResult, error) {
	var p rpc.TradeProposalReduceParams
	if err := decodeFor(api.TradeProposalsReducePreview, req.Params, &p); err != nil {
		return nil, err
	}
	return s.tradeProposalReducePreview(ctx, p)
}

func (s *Server) handleTradeProposalsReduceSubmit(ctx context.Context, req *rpc.Request) (*rpc.TradeProposalReduceResult, error) {
	var p rpc.TradeProposalReduceParams
	if err := decodeFor(api.TradeProposalsReduceSubmit, req.Params, &p); err != nil {
		return nil, err
	}
	// Serialize the check-then-act broker write against every other writer,
	// matching handleTradeProposalsSubmit/handleOrderPlace. proposalPlaceOrder
	// -> placeOrder does not self-lock; the handler holds the mutex.
	s.brokerWrites.brokerWriteMu.Lock()
	defer s.brokerWrites.brokerWriteMu.Unlock()
	return s.tradeProposalReduceSubmit(ctx, p)
}

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The stages of prepareExitPlan, in the order it runs them. Each returns the
// blockers that refuse the plan, or none. The order is part of the contract:
// it decides which refusal the owner reads when several apply, and which
// broker requests have been made by then. Nothing is stored before
// exitPlanStore.

// exitPlanPrepareRun is one plan while its terms are being fixed.
type exitPlanPrepareRun struct {
	p    rpc.TradeProposalQueuePrepareParams
	plan *rpc.QueuedExitPlanParams
	now  time.Time

	// The signed validity: its form in the terms, how many sessions (0:
	// every one), and whether it carries past the first. A cut level lasts
	// its session.
	validity string
	sessions int
	carry    bool
	cut      bool

	scope      stateio.BrokerScope
	authority  *orderPreviewBrokerAuthority
	contract   rpc.ContractParams
	market     marketcal.Market
	underlying rpc.ContractParams

	// offset is the market's opening offset; start is when the trail begins
	// to watch and firstStart when the first sale may be sent.
	offset     time.Duration
	start      time.Time
	firstStart time.Time
	day        marketcal.Session
	trailEnd   time.Time

	version    int
	validUntil string
	resumeWait int
	held       float64
}

// exitPlanRequestBlockers checks the plan on its own terms, before any
// authority or market is read.
func exitPlanRequestBlockers(p rpc.TradeProposalQueuePrepareParams) []rpc.TradingBlocker {
	plan := p.ExitPlan
	if p.Order != nil || p.Key != "" || p.Revision != "" || p.FullPosition || p.Quantity != 0 || p.WorstPrice != 0 {
		return preparedBlocker("queue_request_invalid", "An exit plan cannot be combined with an order, a proposal or a full-position mandate.")
	}
	switch {
	case plan.Trail == nil:
		return preparedBlocker("queue_request_invalid", "An exit plan needs its trail on the stock.")
	case plan.Trail.CutPrice == 0 && (!positiveFinite(plan.Trail.TrailPercent) || plan.Trail.TrailPercent > queuedPlanMaxTrailPercent):
		return preparedBlocker("queue_request_invalid", fmt.Sprintf("The trail percent must be above 0 and at most %d.", queuedPlanMaxTrailPercent))
	case !positiveFinite(plan.Trail.InitialStopPrice):
		return preparedBlocker("queue_stop_missing", "The starting stop must be a positive stock price.")
	case plan.Trail.CutPrice != 0 && (!positiveFinite(plan.Trail.CutPrice) || plan.Trail.TrailPercent != 0 || plan.Trail.CutPrice <= plan.Trail.InitialStopPrice):
		return preparedBlocker("queue_request_invalid", "A cut level is a stock price above its stop level, and it takes no trail percent: neither level follows the stock.")
	case plan.FirstSale != nil && (plan.FirstSale.Quantity < 1 || plan.FirstSale.MinPrice != 0 && !positiveFinite(plan.FirstSale.MinPrice)):
		return preparedBlocker("queue_request_invalid", "The first sale needs a quantity of at least 1, and a minimum price that is positive or left out.")
	case plan.StartInMinutes != nil && (plan.WaitMinutes != 0 || *plan.StartInMinutes < 0 || *plan.StartInMinutes > queuedPlanMaxWaitMinutes):
		return preparedBlocker("queue_wait_invalid", fmt.Sprintf("A plan signed in the session starts now or within %d minutes, given as start_in_minutes alone.", queuedPlanMaxWaitMinutes))
	case plan.StartInMinutes == nil && (plan.WaitMinutes > queuedPlanMaxWaitMinutes || plan.WaitMinutes < 1):
		return preparedBlocker("queue_wait_invalid", fmt.Sprintf("The wait after the open must be between the market's opening offset and %d minutes.", queuedPlanMaxWaitMinutes))
	case plan.Contract.ConID <= 0 || !strings.EqualFold(strings.TrimSpace(plan.Contract.SecType), "OPT"):
		return preparedBlocker("queue_contract_inexact", "An exit plan needs the exact contract id of a held option.")
	}
	return nil
}

// exitPlanValidityTerms reads how long the plan lasts. A cut level is the
// low of one session's first hour; it means nothing on the next day, so it
// never carries over.
func (r *exitPlanPrepareRun) exitPlanValidityTerms() []rpc.TradingBlocker {
	var ok bool
	r.validity, r.sessions, r.carry, ok = exitPlanValidity(r.plan.Validity)
	if !ok {
		return preparedBlocker("queue_request_invalid", "The validity is day, a number of sessions such as 3d, or gtc (until cancelled).")
	}
	r.cut = r.plan.Trail.CutPrice != 0
	if r.cut && r.carry {
		return preparedBlocker("queue_request_invalid", "A plan with a cut level lasts its session; it cannot carry over.")
	}
	return nil
}

// exitPlanAuthority binds the plan to the connected account and mode the
// owner confirmed. It refuses while the queue is unavailable, while trading
// is frozen, and when the broker's identity cannot be verified.
func (e *proposalEngine) exitPlanAuthority(r *exitPlanPrepareRun) []rpc.TradingBlocker {
	s, p := e.server, r.p
	if !e.queued.attached() || s == nil || s.policies.protectionPolicies == nil {
		return preparedBlocker("queue_unavailable", "Queued authorisations are unavailable.")
	}
	r.scope = e.currentScope()
	if !brokerScopeConcrete(r.scope) || p.AccountID != r.scope.Account || p.AccountMode != r.scope.Mode {
		return preparedBlocker("queued_scope_mismatch", "Confirm the connected account and mode before queueing.")
	}
	if s.tradingFrozen() {
		return preparedBlocker(rpc.ReadinessTradingFrozen, tradingFrozenBlockerMessage)
	}
	var err error
	r.authority, err = s.captureOrderPreviewBrokerAuthority()
	if err != nil {
		return preparedBlocker(rpc.ReadinessBrokerUnavailable, "Broker identity could not be verified.")
	}
	return nil
}

// exitPlanContract resolves the option at the broker and refuses anything
// but a call on a stock.
func (s *Server) exitPlanContract(ctx context.Context, r *exitPlanPrepareRun) []rpc.TradingBlocker {
	contract, err := s.resolvePreviewOrderContract(ctx, r.authority, r.plan.Contract, orderPreviewDefaultWait)
	if err != nil {
		return preparedBlocker(previewContractUnresolvedCode, err.Error())
	}
	if contract.SecType != "OPT" || contract.ConID <= 0 {
		return preparedBlocker("queue_contract_inexact", "An exit plan covers one held single-leg option.")
	}
	// The trail sells when the stock falls to its line, which protects a
	// call; a put gains as the stock falls, so the same line would sell it
	// at its best, not protect it.
	if !strings.EqualFold(contract.Right, "C") {
		return preparedBlocker("queue_right_unsupported", "An exit plan's trail protects a long call; a put is not covered.")
	}
	if _, index := rpc.IndexUnderlyingContract(contract.Symbol); index {
		return preparedBlocker("queue_underlying_unsupported", "An exit plan trails a stock; this option's underlying is an index.")
	}
	r.contract = contract
	return nil
}

// exitPlanStart fixes when the plan begins on the trading calendar: the wait
// after the next regular open, or the minutes from now a plan signed during
// the session gives.
func (s *Server) exitPlanStart(r *exitPlanPrepareRun) []rpc.TradingBlocker {
	plan, now := r.plan, r.now
	market, known := quotes.SessionMarket(r.contract)
	session, ok := s.previewSession(market, now)
	if !known || !ok || session.State == marketcal.StateUnknown {
		return preparedBlocker("queue_session_unknown", "The current exchange session cannot be verified.")
	}
	offset, _ := s.readinessOpeningOffset(market, "owner_order", now)
	if plan.StartInMinutes == nil && time.Duration(plan.WaitMinutes)*time.Minute < offset {
		return preparedBlocker("queue_wait_invalid", fmt.Sprintf("The wait after the open must be at least the market's opening offset of %d minutes.", int(offset/time.Minute)))
	}
	if plan.StartInMinutes != nil && !session.IsOpen {
		return preparedBlocker("queue_wait_invalid", "start_in_minutes applies while the session is open; before the open the plan waits wait_minutes after it.")
	}
	var opens time.Time
	switch {
	case session.IsOpen && !session.Open.IsZero():
		opens = session.Open
	case session.NextOpen != nil:
		opens = *session.NextOpen
	default:
		return preparedBlocker("queue_session_unknown", "The trading calendar dates no next regular open for this market.")
	}
	start := opens.Add(time.Duration(plan.WaitMinutes) * time.Minute).UTC()
	switch {
	case plan.StartInMinutes != nil:
		// Signed during the session: it starts now or in a few minutes.
		start = now.Add(time.Duration(*plan.StartInMinutes) * time.Minute).UTC()
	case session.IsOpen && !now.Before(start):
		if plan.FirstSale != nil {
			return preparedBlocker("queue_not_offered", "The market is open past the plan's wait; give start_in_minutes to start the plan now or in a few minutes.")
		}
		start = now.UTC()
	}
	r.market, r.offset, r.start = market, offset, start
	// At a stress open (the latched regime stage reads confirmed stress when
	// the plan is signed) the first sale, a discretionary sale, waits the
	// longer of the plan's wait and the stress open's offset. The trail is a
	// protective exit: it starts at the plan's own wait, never later.
	// Once the session has been open longer than the stress offset, the
	// rule has nothing left to wait for.
	firstStart := start
	if stressStart := opens.Add(readinessStressOptionsOpeningOffset).UTC(); market == marketcal.MarketUSOptions && s.regimeStressOpen(now) && stressStart.After(firstStart) && now.Before(stressStart) {
		firstStart = stressStart
	}
	r.firstStart = firstStart
	return nil
}

// exitPlanWindow fixes the session the plan starts in and when its trail
// ends: the earlier close of the option's and the stock's markets, on the
// plan's day or, for a carry-over plan, on its last valid session. It
// resolves the underlying stock at the broker.
func (s *Server) exitPlanWindow(ctx context.Context, r *exitPlanPrepareRun) []rpc.TradingBlocker {
	contract, market, start := r.contract, r.market, r.start
	day, ok := s.previewSession(market, start)
	if !ok || !day.IsOpen || day.Close.IsZero() {
		return preparedBlocker("queue_session_unknown", "The trading calendar does not show the regular session open at the plan's start.")
	}
	underlying, err := s.resolvePreviewOrderContract(ctx, r.authority, mandateOptionUnderlyingContract(strings.ToUpper(strings.TrimSpace(contract.Symbol)), contract.Currency), orderPreviewDefaultWait)
	if err != nil || underlying.ConID <= 0 || underlying.SecType != "STK" {
		return preparedBlocker("queue_underlying_unresolved", "The option's underlying stock could not be resolved at the broker.")
	}
	stockMarket, known := quotes.SessionMarket(underlying)
	stockDay, ok := s.previewSession(stockMarket, start)
	if !known || !ok || !stockDay.IsOpen || stockDay.Close.IsZero() {
		return preparedBlocker("queue_session_unknown", "The stock's regular session cannot be verified for the plan's day.")
	}
	trailEnd := earlier(day.Close, stockDay.Close).UTC()
	if !trailEnd.After(start) || !trailEnd.After(r.now) {
		return preparedBlocker("queue_session_unknown", "The plan's window would be empty.")
	}
	r.day, r.underlying = day, underlying
	r.version = queuedPlanTermsVersion
	// A carry-over plan runs to the close of its last valid session, never
	// past the option's last trading day; on each later session the trail
	// waits the plan's wait after the open, at least the market's opening
	// offset, before it watches or sells.
	if r.carry {
		lastTrading := optionLastTradingDate(contract)
		if lastTrading == "" {
			return preparedBlocker("queue_contract_inexact", "The option's last trading day is not known, so a plan cannot carry over sessions.")
		}
		r.version, r.resumeWait = queuedPlanSessionsTermsVersion, max(r.plan.WaitMinutes, int(r.offset/time.Minute))
		r.validUntil, trailEnd = s.exitPlanLastSession(market, stockMarket, day, stockDay, r.sessions, lastTrading)
	}
	if r.cut {
		r.version = queuedPlanCutTermsVersion
	}
	r.trailEnd = trailEnd
	return nil
}

// exitPlanHeldLine reads the option's line: what is held outside any
// strategy that sells against it (strategy_line.go), never a spread's bought
// leg. The plan needs whole contracts, more of them than the first sale
// sells.
func (s *Server) exitPlanHeldLine(ctx context.Context, r *exitPlanPrepareRun) []rpc.TradingBlocker {
	contract, plan := r.contract, r.plan
	position, err := s.captureOptionLinePosition(ctx, contract, rpc.OrderActionSell, 1)
	if err != nil {
		return preparedBlocker(previewPositionUnavailableCode, err.Error())
	}
	held := position.Impact.Before
	if held < 1 {
		if pos, perr := s.capturePreviewOrderPositionAuthority(ctx, s.currentTradingStatus(), contract, rpc.OrderActionSell, 1); perr == nil && pos.Impact.Before >= 1 {
			return preparedBlocker("queue_strategy_leg", "Every contract of this option held is a leg of a strategy; it leaves with its strategy, as one combination (canary strategies close or reduce), not on an exit plan.")
		}
	}
	if held < 1 || math.Trunc(held) != held || held > 1000000 {
		return preparedBlocker("queue_position_invalid", "An exit plan covers a held long option line of whole contracts.")
	}
	if plan.FirstSale != nil && float64(plan.FirstSale.Quantity) >= held {
		return preparedBlocker("queue_quantity", "The first sale must be below the held quantity; the trail covers the rest.")
	}
	if plan.FirstSale != nil && !r.day.Close.After(r.firstStart) {
		return preparedBlocker("queue_session_unknown", "The first sale would start at or after the close.")
	}
	r.held = held
	return nil
}

// exitPlanSigned is a plan's terms as the owner will sign them, first sale
// first, and the row they stand for in the same-contract checks.
type exitPlanSigned struct {
	planID string
	row    rpc.TradeProposal
	terms  []rpc.QueuedAuthTerms
}

// exitPlanTerms writes the plan's terms, the optional first sale and the
// trail, on the protection policy in force. Terms that would not be readable
// back are refused here.
func (e *proposalEngine) exitPlanTerms(ctx context.Context, r *exitPlanPrepareRun) (exitPlanSigned, []rpc.TradingBlocker, error) {
	plan := r.plan
	reference, referenceAt := e.exitPlanReferencePrice(ctx, r.underlying, r.now)
	policy, status := e.server.policies.protectionPolicies.Active()
	planID, err := stateio.RandomTokenID()
	if err != nil {
		return exitPlanSigned{}, nil, err
	}
	out := exitPlanSigned{planID: planID, row: rpc.TradeProposal{Contract: r.contract, Action: rpc.OrderActionSell, Bucket: "owner_order", OrderType: rpc.OrderTypeLMT, TIF: rpc.OrderTIFDay}}
	terms := func(role string, qty int, effect string) rpc.QueuedAuthTerms {
		prop := out.row
		prop.Key, prop.Quantity, prop.PositionEffect, prop.PositionQuantity = fmt.Sprintf("owner:%d:SELL:%s", r.contract.ConID, role), qty, effect, r.held
		return r.recordTerms(prop, role, policy, status, planID)
	}
	if fs := plan.FirstSale; fs != nil {
		t := terms(rpc.QueuedPlanRoleFirstSale, fs.Quantity, "reduce")
		t.Style, t.WorstPrice, t.ReferenceMark, t.NotBefore, t.NotAfter = "midpoint_bounded", fs.MinPrice, fs.MinPrice, r.firstStart, r.firstStart.Add(queuedSendWindow)
		if t.NotAfter.After(r.day.Close) {
			t.NotAfter = r.day.Close.UTC()
		}
		out.terms = append(out.terms, t)
	}
	trail := terms(rpc.QueuedPlanRoleTrail, int(r.held), "close")
	trail.Style, trail.NotAfter = rpc.QueuedAuthStyleStockTrail, r.trailEnd
	trail.OwnerOrder.StockTrail = &rpc.QueuedStockTrail{Underlying: r.underlying, TrailPercent: plan.Trail.TrailPercent, InitialStopPrice: plan.Trail.InitialStopPrice,
		ReferencePrice: reference, ReferenceAt: referenceAt, WholeLine: true}
	if r.cut {
		trail.OwnerOrder.StockTrail.Cut = &rpc.QueuedStockCut{Level: plan.Trail.CutPrice, Closes: queuedCutCloses, PeriodMinutes: queuedCutPeriodMinutes}
	}
	out.terms = append(out.terms, trail)
	for _, t := range out.terms {
		if problem := ownerQueueProblem(t); problem != "" {
			return exitPlanSigned{}, preparedBlocker("queue_terms_invalid", problem), nil
		}
	}
	return out, nil, nil
}

// recordTerms are the terms both records of the plan share, for the sale
// prop describes.
func (r *exitPlanPrepareRun) recordTerms(prop rpc.TradeProposal, role string, policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, planID string) rpc.QueuedAuthTerms {
	var startIn *int
	if r.plan.StartInMinutes != nil {
		startIn = new(*r.plan.StartInMinutes)
	}
	return rpc.QueuedAuthTerms{
		Version: r.version, Broker: r.scope.BrokerField(), AccountID: r.scope.Account, AccountMode: r.scope.Mode, Key: prop.Key, Bucket: prop.Bucket,
		RevisionAtQueue: "owner", Contract: r.contract, Action: rpc.OrderActionSell, PositionEffect: prop.PositionEffect, PositionQuantity: r.held, MaxQuantity: prop.Quantity,
		ReferenceMarkAt: r.now.UTC(), MaxSpreadPctOfMid: queuedSpreadLimit(policy, prop), Currency: r.contract.Currency, Market: string(r.market),
		SessionDate: r.day.Date, NotBefore: r.start, TIF: rpc.OrderTIFDay, ArmDeadline: r.now.Add(queuedArmWindow).UTC(),
		RowTermsDigest: queuedRowTermsDigest(prop), PolicyFingerprint: status.EffectiveFingerprint,
		OwnerOrder: &rpc.QueuedOwnerOrder{OrderType: rpc.OrderTypeLMT, Plan: &rpc.QueuedPlan{PlanID: planID, Role: role, WaitMinutes: r.plan.WaitMinutes, StartInMinutes: startIn,
			Validity: r.validity, ValidUntil: r.validUntil, ResumeWaitMinutes: r.resumeWait}},
	}
}

// exitPlanStore writes the plan's records in one store update, or none. A
// live or sent order for the contract and side refuses it; a sheet not yet
// armed is replaced. It answers with the private references, which are not
// kept.
func (e *proposalEngine) exitPlanStore(ctx context.Context, r *exitPlanPrepareRun, signed exitPlanSigned) (*rpc.QueuedPlanPrepared, []rpc.TradingBlocker, error) {
	now, scope, side := r.now, r.scope, proposalrow.ContractSide(signed.row)
	recs := make([]*queuedAuthRecord, 0, len(signed.terms))
	refs := make([]string, 0, len(signed.terms))
	digests := make([]string, 0, len(signed.terms))
	for _, t := range signed.terms {
		id, reference, err := mintQueuedReference()
		if err != nil {
			return nil, nil, err
		}
		t.QueueID = id
		digest, err := queuedTermsDigest(t)
		if err != nil {
			return nil, nil, err
		}
		recs = append(recs, &queuedAuthRecord{Version: queuedDocumentVersion, ReferenceHash: sha256.Sum256([]byte(reference)), Terms: t, TermsDigest: digest,
			ContractSide: side, CreatedAt: now.UTC()})
		refs, digests = append(refs, reference), append(digests, digest)
	}
	var refused []rpc.TradingBlocker
	err := e.queued.update(ctx, now, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		var events []queuedAuthEvent
		for _, other := range records {
			if other.ContractSide != side || !sameBrokerScope(other.scope(), scope) {
				continue
			}
			switch {
			case other.liveIntent():
				refused = queuedIntentExistsBlocker(other.Terms.Key)
				return nil
			case other.State == rpc.QueuedAuthSent:
				refused = queuedOrderWorkingBlocker(other.Terms.Key)
				return nil
			case other.State == rpc.QueuedAuthPrepared:
				// A newer sheet for the contract replaces an unarmed one, a
				// plan's records included; none of them carried authority.
				events = append(events, other.resolve(queuedEventCancelled, rpc.QueuedAuthCancelled, queuedReasonSuperseded, "replaced before confirmation", now))
			}
		}
		for _, rec := range recs {
			records[rec.Terms.QueueID] = rec
			events = append(events, rec.transition(queuedEventPrepared, rpc.QueuedAuthPrepared, now))
		}
		return events
	})
	if err != nil {
		return nil, preparedBlocker("queue_not_persisted", "The exit plan could not be stored; nothing was queued."), err
	}
	if len(refused) > 0 {
		return nil, refused, nil
	}
	prepared := &rpc.QueuedPlanPrepared{PlanID: signed.planID, PlanDigest: exitPlanDigest(digests), QueuedRefs: refs}
	for _, rec := range recs {
		prepared.Queues = append(prepared.Queues, e.queuedView(*rec))
	}
	return prepared, nil, nil
}

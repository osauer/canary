// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The stages of prepareOwnerQueue, in the order it runs them. Each returns
// the blockers that refuse the queue, or none. The order is part of the
// contract: it decides which refusal the owner reads when several apply, and
// which broker requests have been made by then. Nothing is stored before
// ownerQueueStore.

// ownerQueueRun is one order while its queue terms are being fixed. p is the
// request; a proposal's own limit fills its worst price in. prop starts as
// the proposal (empty for an order the owner wrote) and ends as the row the
// terms stand for.
type ownerQueueRun struct {
	p        rpc.TradeProposalQueuePrepareParams
	now      time.Time
	scope    stateio.BrokerScope
	prop     rpc.TradeProposal
	order    rpc.OrderPreviewParams
	contract rpc.ContractParams
	position orderPositionAuthority
	bound    float64
	terms    rpc.QueuedAuthTerms
}

// ownerQueueAuthority binds the queue to the connected account and mode the
// owner confirmed. It refuses while the queue is unavailable and while
// trading is frozen.
func (e *proposalEngine) ownerQueueAuthority(r *ownerQueueRun) []rpc.TradingBlocker {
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
	return nil
}

// ownerQueueOrder takes the order from the request: the owner's own, or the
// one a served proposal row stands for, set as out.Proposal. An order that
// replaces another, a bond, a shadow or held row, and a monthly rebalance
// row, which is sent in session only, are refused.
func (e *proposalEngine) ownerQueueOrder(ctx context.Context, r *ownerQueueRun, out *rpc.TradeProposalQueuePrepareResult) ([]rpc.TradingBlocker, error) {
	p := r.p
	if p.Order != nil {
		if p.Key != "" || p.Revision != "" || p.Quantity != 0 {
			return preparedBlocker("queue_request_invalid", "Choose an exact order or a proposal, not both."), nil
		}
		r.order = *p.Order
		if r.order.ReplaceID != "" || r.order.BondOrder != nil || r.order.Source != "" {
			return preparedBlocker("queue_request_invalid", "This queue supports a new stock or single-leg option order only."), nil
		}
		return nil, nil
	}
	prop, blockers, err := e.resolveForPreparation(ctx, p.Key, p.Revision)
	r.prop = prop
	if err != nil || len(blockers) > 0 {
		return blockers, err
	}
	if prop.Shadow {
		return shadowProposalBlockers(prop), nil
	}
	// A held mandate row waits for a verdict; nobody queues it either.
	if blockers := mandateHeldBlockers(prop); len(blockers) > 0 {
		return blockers, nil
	}
	// The core's row is sent in session at the live mid, inside its
	// window (core-sleeve.md, "Window and order terms"): a queue to the
	// open would cap it at the row's reference price, the series' last
	// close, and a higher open would leave it unsent, and the queue's
	// terms carry none of the row's typed buy exception. Its readiness
	// already says it is not queueable; this is the same answer here.
	if prop.Bucket == rpc.TradeProposalBucketCoreRebalance {
		return preparedBlocker("queue_bucket_not_queueable", "The core's row is sent in session at the live mid, inside its window; review it while its exchange is open."), nil
	}
	if prop.Bucket == rpc.TradeProposalBucketStrategyRebalance {
		return preparedBlocker("queue_bucket_not_queueable", "A strategy's row is sent in session at the live mid, inside its window, as the core's is; review it while its exchange is open."), nil
	}
	out.Proposal = &r.prop
	quantity := prop.Quantity
	if p.Quantity < 0 || p.Quantity > prop.Quantity {
		return preparedBlocker("queue_quantity", "The exact quantity must fit the proposal."), nil
	}
	if p.Quantity > 0 {
		quantity = p.Quantity
	}
	r.order = proposalOrderPreviewParams(prop, quantity, 0)
	if p.WorstPrice == 0 && prop.LimitPrice != nil {
		r.p.WorstPrice = *prop.LimitPrice
	}
	return nil, nil
}

// ownerQueueContract settles the order's type and time in force, a day limit
// unless it says otherwise, and resolves its exact stock or option at the
// broker. An entry with an attached stop is refused: the pair needs an
// immediate review.
func (s *Server) ownerQueueContract(ctx context.Context, r *ownerQueueRun) []rpc.TradingBlocker {
	order := &r.order
	if order.AttachedStop != nil {
		return preparedBlocker("protected_add_queue_unsupported", "Entry and attached stop require an immediate exact review; this pair cannot be queued.")
	}
	order.Action = strings.ToUpper(strings.TrimSpace(order.Action))
	order.OrderType = strings.ToUpper(strings.TrimSpace(order.OrderType))
	if order.OrderType == "" {
		order.OrderType = rpc.OrderTypeLMT
	}
	if order.TIF == "" {
		order.TIF = rpc.OrderTIFDay
	}
	if order.Contract.ConID <= 0 || !slices.Contains([]string{"STK", "OPT"}, order.Contract.SecType) || order.Quantity <= 0 {
		return preparedBlocker("queue_contract_inexact", "Choose an exact contract and positive quantity.")
	}
	authority, err := s.captureOrderPreviewBrokerAuthority()
	if err != nil {
		return preparedBlocker(rpc.ReadinessBrokerUnavailable, "Broker identity could not be verified.")
	}
	r.contract, err = s.resolvePreviewOrderContract(ctx, authority, order.Contract, orderPreviewDefaultWait)
	if err != nil {
		return preparedBlocker(previewContractUnresolvedCode, err.Error())
	}
	return nil
}

// ownerQueueWaits refuses an order that need not wait: once the session is
// open past the market's opening offset the order is placed now.
// Full-position protection waits for its own arming, not for the open.
func (s *Server) ownerQueueWaits(r *ownerQueueRun) []rpc.TradingBlocker {
	if r.p.FullPosition {
		return nil
	}
	market, known := quotes.SessionMarket(r.contract)
	session, ok := s.previewSession(market, r.now)
	if !known || !ok {
		return preparedBlocker("queue_session_unknown", "The current exchange session cannot be verified.")
	}
	offset, _ := s.readinessOpeningOffset(market, r.prop.Bucket, r.now)
	if session.IsOpen && !r.now.Before(session.Open.Add(offset)) {
		return preparedBlocker("queue_not_offered", "The market is ready; place the order now.")
	}
	return nil
}

// ownerQueuePosition reads the position the order starts from and asks the
// cover rule before anything is signed: an order the owner wrote is
// hand-placed whether it is sent now or at the open. Protection armed on the
// full position trails every share held, whatever the row it was armed from
// proposed, so it is judged on the whole line: refused at arming; one
// already armed is left.
func (s *Server) ownerQueuePosition(ctx context.Context, r *ownerQueueRun) []rpc.TradingBlocker {
	order, contract := r.order, r.contract
	position, err := s.capturePreviewOrderPositionAuthority(ctx, s.currentTradingStatus(), contract, order.Action, order.Quantity)
	if err != nil {
		return preparedBlocker(previewPositionUnavailableCode, err.Error())
	}
	r.position = position
	if r.p.Order == nil && !r.p.FullPosition {
		return nil
	}
	draft := rpc.OrderDraft{Action: order.Action, Contract: contract, Quantity: order.Quantity}
	if r.p.FullPosition {
		draft.Quantity = max(draft.Quantity, int(position.Impact.Before))
	}
	err = s.uncoveredShortRefusal(ctx, s.currentTradingStatus(), draft, position.Impact, true, orderPreviewReplaceTarget{})
	if err == nil {
		return nil
	}
	if refusal, ok := errors.AsType[*previewRefusal](err); ok && len(refusal.blockers) > 0 {
		return refusal.blockers
	}
	return preparedBlocker(previewUncoveredShortCode, err.Error())
}

// ownerQueueTerms writes the terms the owner will sign, on the protection
// policy in force: a full-position trail, or one order at the midpoint
// within the owner's worst price. Terms that would not be readable back are
// refused here.
func (e *proposalEngine) ownerQueueTerms(ctx context.Context, r *ownerQueueRun) []rpc.TradingBlocker {
	policy, status := e.server.policies.protectionPolicies.Active()
	order, contract, position := r.order, r.contract, r.position
	r.bound = r.p.WorstPrice
	if r.bound == 0 && order.LimitPrice != nil {
		r.bound = *order.LimitPrice
	}
	prop := &r.prop
	prop.Contract, prop.Action, prop.Quantity, prop.PositionQuantity, prop.PositionEffect = contract, order.Action, order.Quantity, position.Impact.Before, position.Impact.Effect
	prop.Revision, prop.CreatedAt = nonEmptyString(prop.Revision, "owner"), r.now
	prop.LimitPrice = &r.bound
	if prop.Key == "" {
		prop.Key = fmt.Sprintf("owner:%d:%s", contract.ConID, order.Action)
		prop.Bucket = "owner_order"
	}
	if r.p.FullPosition {
		if blockers := e.server.ownerQueueProtectionTerms(r, status); len(blockers) > 0 {
			return blockers
		}
	} else {
		terms, blockers := e.queuedTerms(*prop, policy, status, order.Quantity, r.scope, r.now)
		if len(blockers) > 0 {
			return blockers
		}
		terms.Version, terms.Style, terms.Concession, terms.WorstPrice = 2, "midpoint_bounded", 0, r.bound
		r.terms = terms
	}
	terms := &r.terms
	terms.OwnerOrder = &rpc.QueuedOwnerOrder{OrderType: order.OrderType, Trail: orderbook.CloneTrailSpec(order.Trail), TriggerMethod: order.TriggerMethod, OutsideRTH: order.OutsideRTH, FullPosition: r.p.FullPosition, Add: order.Action == "BUY" && contract.SecType == "STK" && position.Impact.Before >= 0}
	if !r.p.FullPosition {
		terms.OwnerOrder.AdaptivePriority = queuedOwnerAdaptivePriority(contract)
	}
	if terms.OwnerOrder.Add {
		// The owner signs the Add warnings the plan review shows, priced at the
		// signed cap. A plan that cannot be computed now carries none, so any
		// warning at the send stops it, as before.
		if plan, err := e.server.planStockAdd(ctx, rpc.AddParams{Contract: contract, LimitPrice: r.bound, Quantity: order.Quantity}); err == nil && len(plan.Blockers) == 0 {
			terms.OwnerOrder.AddWarnings = slices.Clone(plan.Warnings)
		}
	}
	if problem := ownerQueueProblem(*terms); problem != "" {
		return preparedBlocker("queue_terms_invalid", problem)
	}
	return nil
}

// ownerQueueProtectionTerms writes the terms of a trailing stop on the whole
// position. It takes whole long stock shares only, with the exact trail and
// starting stop, and no line an added-lot stop already protects.
func (s *Server) ownerQueueProtectionTerms(r *ownerQueueRun, status rpc.ProtectionPolicyStatus) []rpc.TradingBlocker {
	order, contract, position, prop, scope, now := r.order, r.contract, r.position, r.prop, r.scope, r.now
	if s.hasAttachedStockStop(contract) {
		return preparedBlocker("attached_stop_overlap", "An added-lot stop already exists; review its protection before creating a full-position mandate.")
	}
	if order.Action != "SELL" || contract.SecType != "STK" || !orderprice.IsTrail(order.OrderType) || position.Impact.Before < 1 || math.Trunc(position.Impact.Before) != position.Impact.Before {
		return preparedBlocker("queue_protection_invalid", "Full-position trailing protection requires whole long stock shares.")
	}
	if order.Trail == nil || !positiveFinite(order.Trail.InitialStopPrice) {
		return preparedBlocker("queue_stop_missing", "The exact trail and starting stop are required.")
	}
	market, ok := quotes.SessionMarket(contract)
	if !ok {
		return preparedBlocker("queue_session_unknown", "The contract market could not be identified.")
	}
	r.terms = rpc.QueuedAuthTerms{Version: 2, Broker: scope.BrokerField(), AccountID: scope.Account, AccountMode: scope.Mode, Key: prop.Key, Bucket: prop.Bucket, RevisionAtQueue: prop.Revision, Contract: contract, Action: order.Action, PositionEffect: "close", PositionQuantity: position.Impact.Before, MaxQuantity: int(position.Impact.Before), Style: "broker_trail", Currency: contract.Currency, Market: string(market), NotBefore: now, ArmDeadline: now.Add(queuedArmWindow), TIF: order.TIF, PolicyFingerprint: status.EffectiveFingerprint}
	return nil
}

// ownerQueueStore writes the signed terms as one prepared record, or
// nothing. A live or sent order for the contract and side refuses it; a
// sheet not yet armed is replaced. It answers with the private reference,
// which is not kept.
func (e *proposalEngine) ownerQueueStore(ctx context.Context, r *ownerQueueRun) (rec *queuedAuthRecord, reference string, blockers []rpc.TradingBlocker, err error) {
	id, reference, err := mintQueuedReference()
	if err != nil {
		return nil, "", nil, err
	}
	terms, scope, now := r.terms, r.scope, r.now
	terms.QueueID = id
	digest, err := queuedTermsDigest(terms)
	if err != nil {
		return nil, "", nil, err
	}
	rec = &queuedAuthRecord{Version: queuedDocumentVersion, ReferenceHash: sha256.Sum256([]byte(reference)), Terms: terms, TermsDigest: digest, ContractSide: proposalrow.ContractSide(r.prop), CreatedAt: now.UTC()}
	var refused bool
	err = e.queued.update(ctx, now, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		for _, other := range records {
			if other.ContractSide == rec.ContractSide && sameBrokerScope(other.scope(), scope) && (other.liveIntent() || other.State == rpc.QueuedAuthSent) {
				refused = true
				return nil
			}
		}
		var events []queuedAuthEvent
		for _, other := range records {
			if other.ContractSide == rec.ContractSide && sameBrokerScope(other.scope(), scope) && other.State == rpc.QueuedAuthPrepared {
				events = append(events, other.resolve(queuedEventCancelled, rpc.QueuedAuthCancelled, queuedReasonSuperseded, "replaced before confirmation", now))
			}
		}
		records[id] = rec
		return append(events, rec.transition(queuedEventPrepared, rpc.QueuedAuthPrepared, now))
	})
	if err != nil {
		return nil, "", nil, err
	}
	if refused {
		return nil, "", preparedBlocker("queued_intent_exists", "An order for this contract and side is already queued or working."), nil
	}
	return rec, reference, nil, nil
}

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// One actionable proposal per exact contract and side, so one reduction never
// shows twice for different reasons. Several buckets can each ask to sell one
// contract: a loss exit and theta hygiene both close a near-expiry call deep
// in loss, and the budget governor and the issuer trim both cut one line.
// Approving both sent two orders, and together they sold the sum of both
// sizes.
//
// The merge keeps one row per contract and side and carries every reason on
// it (Covers). Its size is the largest single requirement, never the sum:
// each immediate reduction asks to sell at least its own quantity now, so the
// largest meets them all. Two exceptions:
//   - An immediate sale goes before a trailing stop, whatever the sizes. The
//     stop is conditional and would hide the trim; it re-proposes for what
//     is left once the sale fills or is cancelled. Exception: an
//     unapproved stock sale does not cover a stock stop; both remain
//     available for review.
//   - A pre-authorised row Canary will still place is never covered by a
//     row that needs approval. Unless it already meets the larger
//     requirement, Canary places it beside the row the owner approves, and
//     whichever order works first blocks the other.
//
// Working-order netting finishes the job. Once an order works at the broker
// for the contract and side, the exits, trims, budget and theta rows for it
// block until that order fills or is cancelled, and then recompute from the
// new position. A stock trailing stop waits only for a sale Canary proposed.

// sameContractChannels classifies rows for the merge with the same policy
// test decorateAutomatic serves, plus each row's automatic record for its
// revision, so the merge never relies on an automatic submission that has
// already ended.
func (e *proposalEngine) sameContractChannels() func(rpc.TradeProposal) proposalrow.Channel {
	policy, ok := e.automaticPolicy()
	if !ok || len(policy.Authority.PreAuthorised) == 0 && len(policy.Cash.PreAuthorised) == 0 {
		return func(rpc.TradeProposal) proposalrow.Channel { return proposalrow.Manual }
	}
	attached := e.automatic.attached()
	return func(p rpc.TradeProposal) proposalrow.Channel {
		if !policy.PreAuthorises(e.automaticBucket(p)) {
			return proposalrow.Manual
		}
		if !attached {
			return proposalrow.Excluded
		}
		if rec, found := e.automatic.served(p); found && !rec.waiting() && rec.State != rpc.TradeProposalAutomaticSubmitting {
			return proposalrow.Excluded
		}
		return proposalrow.Automatic
	}
}

// mergeSameContract merges a generated set whose revision is assigned, so
// each pre-authorised row is judged by its own automatic record, and
// remembers which rows it treated as automatic.
func (e *proposalEngine) mergeSameContract(proposals []rpc.TradeProposal) {
	channel := e.sameContractChannels()
	automatic := map[string]bool{}
	for _, p := range proposals {
		if channel(p) == proposalrow.Automatic {
			automatic[p.Key] = true
		}
	}
	latched := false
	if e != nil && (e.latchedForTest != nil || e.server != nil) {
		scope := e.currentScope()
		latched = brokerScopeConcrete(scope) && e.automaticLatched(scope)
	}
	proposalrow.MergeSameContract(proposals, channel, latched)
	e.mu.Lock()
	e.mergedAutomatic = automatic
	e.mu.Unlock()
}

// kickIfCoverageStale asks for an immediate refresh when a served row's
// automatic standing differs from the one the last merge used: the policy
// changed, or a record ended (vetoed, failed) or began since. Until then a
// row covered by an automatic row that will no longer be placed would stay
// covered for a whole cadence.
func (e *proposalEngine) kickIfCoverageStale(proposals []rpc.TradeProposal) {
	if e == nil || len(proposals) == 0 {
		return
	}
	channel := e.sameContractChannels()
	e.mu.Lock()
	merged := e.mergedAutomatic
	e.mu.Unlock()
	for _, p := range proposals {
		if (channel(p) == proposalrow.Automatic) != merged[p.Key] {
			e.Kick()
			return
		}
	}
}

// reductionOrderBlockers nets a reduction row against the broker's working
// orders the way option exits are netted: any same-side order still working
// for the exact contract (sameContractWorkingOrder), from any client and of
// any type, blocks the row until that order fills or is cancelled; the row
// then recomputes from the new position. A trailing stop counts: selling
// beside it would leave the stop larger than the position. Missing or stale
// inventory fails closed. forceCurrent reads the broker afresh (preview and
// submit); generation reuses the protection heartbeat's receipt.
func (e *proposalEngine) reductionOrderBlockers(ctx context.Context, p rpc.TradeProposal, forceCurrent bool) []rpc.TradingBlocker {
	block := func(code, message string) []rpc.TradingBlocker {
		return []rpc.TradingBlocker{{Code: code, Message: message, Action: "Refresh and retry once complete, current broker open-order evidence is available."}}
	}
	if p.Contract.ConID <= 0 {
		return block(proposalrow.OrderUnavailableCode, "the row has no exact contract id, so an order already working for this contract cannot be ruled out")
	}
	snapshot, scope, err := e.server.brokerOpenOrderInventory(ctx, forceCurrent)
	if err != nil {
		return block(proposalrow.OrderUnavailableCode, "complete, current open-order inventory from every client is unavailable, so an order already working for this contract cannot be ruled out")
	}
	order, found, unknown := sameContractWorkingOrder(snapshot, scope, p)
	switch {
	case found:
		message := fmt.Sprintf("an order to %s %s of this contract is already working (%s); this row waits until it fills or is cancelled, then recomputes from the new position",
			strings.ToLower(p.Action), strconv.FormatFloat(optionExitSnapshotRemaining(order), 'f', -1, 64), nonEmptyString(strings.ToUpper(strings.TrimSpace(order.OrderType)), "order"))
		// A mandate cut Canary placed says where its limit stands: the
		// step it took toward the bid, or why it rests.
		if note := e.automatic.stepNote(p); note != "" {
			message += ". The working order: " + note
		}
		return []rpc.TradingBlocker{{
			Code: proposalrow.OrderExistingCode, Message: message,
			Action: "Keep the working order, or cancel it at the broker first; this row then recomputes.",
		}}
	case unknown:
		return block(proposalrow.OrderUnknownCode, "a working order may be for this contract but carries no exact contract id")
	}
	staged, ok, err := e.sameContractUnacknowledgedOrder(p, scope)
	switch {
	case err != nil:
		return block(proposalrow.OrderUnavailableCode, "Canary's own order journal is unreadable, so an order it sent a moment ago for this contract cannot be ruled out")
	case ok:
		return []rpc.TradingBlocker{{
			Code: proposalrow.OrderExistingCode,
			Message: fmt.Sprintf("Canary sent an order to %s %s of this contract that the broker has not confirmed yet; this row waits until it fills or is cancelled, then recomputes from the new position",
				strings.ToLower(p.Action), strconv.FormatFloat(orderbook.Remaining(staged), 'f', -1, 64)),
			Action: "Wait for the broker's answer on that order; this row then recomputes.",
		}}
	}
	return nil
}

// sameContractUnacknowledgedOrder finds an order Canary's own journal holds
// for p's exact contract and side that the broker may not list yet: a send
// attempted before its first acknowledgement, or one whose outcome is
// unclear. placeOrder returns before the broker acknowledges, so the next
// writer's fresh inventory can miss an order sent a moment earlier; the
// journal cannot. An acknowledged order is the broker inventory's to show.
// Without an order journal (a build without trading) nothing is sent, so
// that reads as none.
func (e *proposalEngine) sameContractUnacknowledgedOrder(p rpc.TradeProposal, scope stateio.BrokerScope) (rpc.OrderView, bool, error) {
	views, err := e.server.loadOrderViewList()
	if errors.Is(err, errOrderJournalAbsent) {
		return rpc.OrderView{}, false, nil
	}
	if err != nil {
		return rpc.OrderView{}, false, err
	}
	for _, v := range views {
		if !v.Open || v.SendState != orderbook.OrderSendStateSendAttempted && v.SendState != orderbook.OrderSendStateUncertainSend {
			continue
		}
		if !strings.EqualFold(v.Action, p.Action) || orderbook.Remaining(v) <= 0 || !orderbook.ViewInScope(v, scope) {
			continue
		}
		if orderViewMatchesProposalContract(v, p) {
			return v, true, nil
		}
	}
	return rpc.OrderView{}, false, nil
}

// queuedLiveKeys reports the rows whose contract and side carry a live queued
// authorisation (queuedLiveIntentFor), the queued row itself included.
func (e *proposalEngine) queuedLiveKeys(proposals []rpc.TradeProposal) map[string]bool {
	out := map[string]bool{}
	for _, p := range proposals {
		if _, ok := e.queuedLiveIntentFor(proposalrow.ContractSide(p)); ok {
			out[p.Key] = true
		}
	}
	return out
}

// sameContractWorkingOrder finds an order a complete broker inventory shows
// working for p's exact contract and side: from any client and of any type,
// in the inventory's account (orderbook.BrokerOrderWorking: what-if, terminal and
// filled orders are not working). The contract id is compared before the
// security type, so an order listed without one still counts. unknown
// reports a working order without a contract id that could be p's contract.
func sameContractWorkingOrder(snapshot ibkrlib.OpenOrderSnapshot, scope stateio.BrokerScope, p rpc.TradeProposal) (match ibkrlib.OrderLifecycleEvent, found, unknown bool) {
	family := proposalrow.SecFamily(nonEmptyString(p.Contract.SecType, p.SecType))
	for _, order := range snapshot.Orders {
		if !orderbook.BrokerOrderWorking(order) || !strings.EqualFold(order.Action, p.Action) {
			continue
		}
		if account := strings.TrimSpace(order.Account); account != "" && strings.TrimSpace(scope.Account) != "" && !strings.EqualFold(account, strings.TrimSpace(scope.Account)) {
			continue
		}
		if order.ConID > 0 {
			if order.ConID == p.Contract.ConID {
				return order, true, false
			}
			continue
		}
		if (strings.TrimSpace(order.SecType) == "" || proposalrow.SecFamily(order.SecType) == family) && optionExitSnapshotContractCouldMatch(order, p.Contract) {
			unknown = true
		}
	}
	return ibkrlib.OrderLifecycleEvent{}, false, unknown
}

// openOrderInventoryFailure names why brokerOpenOrderInventory failed:
// unbound (no concrete account session), changed (the session changed
// during the read) or unavailable.
func openOrderInventoryFailure(err error) string {
	switch {
	case errors.Is(err, errBrokerOpenOrderInventoryUnbound):
		return "unbound"
	case errors.Is(err, errBrokerOpenOrderInventoryChanged):
		return "changed"
	default:
		return "unavailable"
	}
}

// liveIntentFor reports an authorised intent that has not reached the broker
// yet for one contract and side, and its proposal key: a queued
// authorisation the owner armed, while it waits for its window, is held or is
// being sent (proposal_queue.go). Every other row for the contract and side
// blocks behind it; once its order works at the broker, working-order
// netting takes over.
func (e *proposalEngine) liveIntentFor(contractSide string) (string, bool) {
	return e.queuedLiveIntentFor(contractSide)
}

// liveIntentBlockers blocks a row while another row's authorised intent for
// the same contract and side waits to reach the broker. Row generation
// exempts the intent's own key so the queued executor still finds its row;
// the submit gates refuse the own key too unless the caller is the executor
// sending that record (queuedIntentGateBlockers).
func (e *proposalEngine) liveIntentBlockers(p rpc.TradeProposal) []rpc.TradingBlocker {
	side := proposalrow.ContractSide(p)
	if side == "" {
		return nil
	}
	key, ok := e.liveIntentFor(side)
	if !ok || key == p.Key {
		return nil
	}
	return []rpc.TradingBlocker{{
		Code:    proposalrow.IntentExistingCode,
		Message: fmt.Sprintf("an authorised order for this contract (%s) waits to be placed; this row waits until it is placed and has filled or been cancelled", key),
		Action:  "Keep the authorised order, or withdraw it first; this row then recomputes.",
	}}
}

// proposalDuplicateOrderIsCanaryReduction reports a working immediate sale
// Canary proposed for the same position and side. A trailing stop waits for
// it and re-proposes for what is left once the
// sale fills or is cancelled, instead of standing oversized beside it.
func proposalDuplicateOrderIsCanaryReduction(v rpc.OrderView, p rpc.TradeProposal) bool {
	return v.Open && strings.EqualFold(v.Action, p.Action) && strings.EqualFold(v.Source, proposalOrderSource) &&
		!protectionCoverageOrderIsStopLike(v) && orderViewMatchesProposalContract(v, p) && orderbook.Remaining(v) > 0
}

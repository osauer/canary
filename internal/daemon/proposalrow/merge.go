// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposalrow

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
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

// IsHedgeTrim reports rule 12's trim among the bucket's rows: a sale of
// a put that names no issuer, which the issuer trim always does.
func IsHedgeTrim(p rpc.TradeProposal) bool {
	return p.Bucket == rpc.TradeProposalBucketRiskReduction && p.Issuer == "" &&
		strings.EqualFold(p.Action, rpc.OrderActionSell) && strings.EqualFold(strings.TrimSpace(p.Contract.Right), "P")
}

// Blocker codes of the merge and of the reduction netting. Option exits and
// stock trails keep their own netting codes.
const (
	CoveredCode          = "covered_by_proposal"
	OrderExistingCode    = "existing_reduction_order"
	OrderUnknownCode     = "reduction_order_identity_unknown"
	OrderUnavailableCode = "reduction_order_evidence_unavailable"
	IntentExistingCode   = "existing_reduction_intent"
)

// Channel is how the merge treats a row.
type Channel int

const (
	// Manual rows wait for the owner's approval.
	Manual Channel = iota
	// Automatic rows Canary will still place itself: the bucket
	// is pre-authorised, the automatic store runs, and the row's record for
	// its revision is absent (the next cycle creates it), waiting or
	// submitting.
	Automatic
	// Excluded rows are pre-authorised but will not be placed:
	// their record for this revision has ended (vetoed, failed, superseded or
	// submitted) or no automatic store runs. The owner's surfaces hide every
	// pre-authorised row from approval, so such a row neither covers another
	// row, which would strand it, nor is covered; it stays as generated.
	Excluded
)

// ContractSide names one exact contract and order side: the merge groups
// by it, and a live-intent guard shares it. A positive contract id is the
// exact identity for any security type; without one, the identity fields
// Key hashes stand in.
func ContractSide(p rpc.TradeProposal) string {
	action := strings.ToUpper(strings.TrimSpace(p.Action))
	if action != rpc.OrderActionBuy && action != rpc.OrderActionSell {
		return ""
	}
	c := p.Contract
	if c.ConID > 0 {
		return "CONID:" + strconv.Itoa(c.ConID) + "|" + action
	}
	symbol := strings.ToUpper(strings.TrimSpace(nonEmptyString(c.Symbol, p.Symbol)))
	if symbol == "" {
		return ""
	}
	return strings.Join([]string{symbol, SecFamily(nonEmptyString(c.SecType, p.SecType)),
		strings.ToUpper(c.LocalSymbol), strings.ToUpper(c.TradingClass), c.Expiry, strings.ToUpper(c.Right),
		fmt.Sprintf("%.4f", c.Strike), strings.ToUpper(nonEmptyString(c.Currency, "USD")), action}, "|")
}

// SecFamily folds the position and wire spellings of one
// security type together: an ETF or a STOCK row trades as STK.
func SecFamily(secType string) string {
	switch s := strings.ToUpper(strings.TrimSpace(secType)); s {
	case "OPT", "OPTION":
		return "OPT"
	case "STK", "STOCK", "ETF":
		return "STK"
	default:
		return s
	}
}

// sameContractMergeable reports a row that takes part in the merge: an
// unblocked, non-shadow, single-contract order. Reviews, multi-leg units,
// blocked rows and a held mandate or budget row (nobody may send it until its
// sizing is confirmed, so it must not stand for another row) stay as they are. Rule
// 12's trim of index protection passes here and joins only as the carrier of
// its group (hedgeTrimCarries).
func sameContractMergeable(p rpc.TradeProposal) bool {
	if p.State != rpc.TradeProposalStateGenerated || len(p.Blockers) > 0 || p.Shadow || p.Unit != nil || p.Quantity <= 0 {
		return false
	}
	if p.Mandate != nil && p.Mandate.Held || p.Budget != nil && p.Budget.Held {
		return false
	}
	// A strategy row served for the owner's review (the entry holds; the
	// sale to zero its frozen month wants) is the owner's alone: it must
	// not stand for a forced reduction of the line, which the mandate may
	// send on its own, or the de-risking would wait on a human.
	if p.Core != nil && p.Core.OwnerReview {
		return false
	}
	if p.Bucket == rpc.TradeProposalBucketOptionExitReview || p.Bucket == rpc.TradeProposalBucketStrategyExit ||
		p.OptionExit != nil && p.OptionExit.Kind == "review" {
		return false
	}
	return ContractSide(p) != ""
}

// hedgeTrimCarries reports whether rule 12's trim of index protection joins
// the rows grouped for its contract and side, as the row that carries them.
//
// The trim stays its own card beside a row that asks to sell more of the line
// than the trim's own order. An exit row on the same put (a loss exit once
// the put measures as directional) is for the whole line, so it would cover
// the trim and leave the owner one choice, selling every put, where the trim
// keeps the band's share; working orders still net the two at dispatch.
//
// That reason does not reach a row asking for no more than the trim does:
// approving either sells the same contracts, and two cards offered one sale
// twice (the budget governor and the trim each offered the same sale of one
// put). So the trim joins when the group holds an immediate sale
// and none of them is larger than the trim's order. It then carries the
// group whatever the precedence, an exit of its own size included: the card
// left is the trim, sized at the larger requirement, and the trim's bucket is
// outside the pre-authorised vocabulary, so the fold can never make a sale of
// protection automatic.
//
// It stays out, as before, beside a row Canary places itself (no sale of a
// hedge-listed put is one, automaticBucket; were one ever, the fold would
// neither cover an automatic order nor lend the trim to it) and beside a
// trailing stop alone.
func hedgeTrimCarries(proposals []rpc.TradeProposal, channels []Channel, rows []int, trim int) bool {
	if channels[trim] != Manual {
		return false
	}
	sale := false
	for _, i := range rows {
		if channels[i] != Manual || IsHedgeTrim(proposals[i]) {
			return false
		}
		if sameContractStanding(proposals[i]) {
			continue
		}
		if proposals[i].Quantity > proposals[trim].Quantity {
			return false
		}
		sale = true
	}
	return sale
}

// sameContractStanding reports a standing conditional order (a trailing
// stop), as against an immediate sale.
func sameContractStanding(p rpc.TradeProposal) bool {
	return orderprice.IsTrail(p.OrderType)
}

// sameContractPrecedence breaks a tie between immediate rows of one size.
// Their orders are then identical, a DAY patient limit for the same
// quantity. The Rulebook's exits lead because they carry the exact-contract
// quote requirement and re-check their economics at preview; the issuer trim,
// the budget governor, the mandate's forced reduction and theta hygiene
// follow.
func sameContractPrecedence(p rpc.TradeProposal) int {
	switch p.Bucket {
	case rpc.TradeProposalBucketOptionLossExit:
		return 0
	case rpc.TradeProposalBucketOptionExpiryClose:
		return 1
	case rpc.TradeProposalBucketTrailingStop:
		return 2
	case rpc.TradeProposalBucketRiskReduction:
		return 3
	case rpc.TradeProposalBucketBudgetReduction:
		return 4
	case rpc.TradeProposalBucketMandateReduction:
		return 5
	case rpc.TradeProposalBucketThetaHygiene:
		return 6
	default:
		return 7
	}
}

// compareSameContract orders rows for primacy: an immediate sale before a
// standing stop, then the larger quantity, then precedence, then key.
func compareSameContract(a, b rpc.TradeProposal) int {
	if sa, sb := sameContractStanding(a), sameContractStanding(b); sa != sb {
		if sa {
			return 1
		}
		return -1
	}
	if c := cmp.Compare(b.Quantity, a.Quantity); c != 0 {
		return c
	}
	if c := cmp.Compare(sameContractPrecedence(a), sameContractPrecedence(b)); c != 0 {
		return c
	}
	return strings.Compare(a.Key, b.Key)
}

// sameContractMeets reports whether primary's order meets row's
// requirement: an immediate sale meets any stop and any sale no larger than
// itself. A stop meets nothing, being conditional.
func sameContractMeets(primary, row rpc.TradeProposal) bool {
	if sameContractStanding(primary) {
		return false
	}
	return sameContractStanding(row) || primary.Quantity >= row.Quantity
}

func sameContractBest(proposals []rpc.TradeProposal, rows []int) int {
	if len(rows) == 0 {
		return -1
	}
	return slices.MinFunc(rows, func(a, b int) int { return compareSameContract(proposals[a], proposals[b]) })
}

// sameContractStopFirst reports a stop that must stay live beside primary
// while the drawdown brake is latched: the latch places a pre-authorised
// stop at once, and a mandate reduction waits its full veto window, so
// covering the stop would delay it by that window. The stop goes first;
// netting then holds the sale behind it.
func sameContractStopFirst(latched bool, primary, row rpc.TradeProposal) bool {
	return latched && primary.Bucket == rpc.TradeProposalBucketMandateReduction && sameContractStanding(row)
}

// MergeSameContract is the merge with the drawdown brake's
// latch known (sameContractStopFirst).
func MergeSameContract(proposals []rpc.TradeProposal, channel func(rpc.TradeProposal) Channel, latched bool) {
	if channel == nil {
		channel = func(rpc.TradeProposal) Channel { return Manual }
	}
	channels := make([]Channel, len(proposals))
	groups := map[string][]int{}
	var order []string
	var trims []int
	for i, p := range proposals {
		if !sameContractMergeable(p) {
			continue
		}
		if channels[i] = channel(p); channels[i] == Excluded {
			continue
		}
		if IsHedgeTrim(p) {
			trims = append(trims, i)
			continue
		}
		key := ContractSide(p)
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], i)
	}
	// carrier names the trim that leads its group (hedgeTrimCarries).
	carrier := map[string]int{}
	for _, t := range trims {
		key := ContractSide(proposals[t])
		if hedgeTrimCarries(proposals, channels, groups[key], t) {
			groups[key] = append(groups[key], t)
			carrier[key] = t
		}
	}
	for _, key := range order {
		rows := groups[key]
		if len(rows) < 2 {
			continue
		}
		var auto, manual []int
		for _, i := range rows {
			if channels[i] == Automatic {
				auto = append(auto, i)
			} else {
				manual = append(manual, i)
			}
		}
		a := sameContractBest(proposals, auto)
		if a >= 0 {
			for _, i := range auto {
				if i != a && !sameContractStopFirst(latched, proposals[a], proposals[i]) {
					coverSameContract(&proposals[a], &proposals[i])
				}
			}
			manual = slices.DeleteFunc(manual, func(i int) bool {
				if !sameContractMeets(proposals[a], proposals[i]) {
					return false
				}
				coverSameContract(&proposals[a], &proposals[i])
				return true
			})
		}
		m := sameContractBest(proposals, manual)
		if m < 0 {
			continue
		}
		if t, ok := carrier[key]; ok {
			m = t
		}
		for _, i := range manual {
			if i != m {
				// An unapproved sale must not suppress stock protection. Keep
				// both choices; actual working orders and unconfirmed sends
				// still fence dispatch.
				if !sameContractStanding(proposals[m]) && sameContractStanding(proposals[i]) &&
					SecFamily(nonEmptyString(proposals[i].Contract.SecType, proposals[i].SecType)) == "STK" {
					continue
				}
				coverSameContract(&proposals[m], &proposals[i])
			}
		}
		if a >= 0 {
			// The pre-authorised row stays live beside the one that needs
			// approval; its reason shows here, and netting orders the two.
			proposals[m].Covers = append(proposals[m].Covers, sameContractCoverage(proposals[a], true))
		}
	}
}

func sameContractCoverage(p rpc.TradeProposal, automatic bool) rpc.TradeProposalCoverage {
	return rpc.TradeProposalCoverage{Bucket: p.Bucket, Key: p.Key, Quantity: p.Quantity, OrderType: p.OrderType, Reason: p.Reason, Automatic: automatic}
}

// coverSameContract records that primary stands for covered: covered's
// reason moves onto primary, and covered blocks, so it can be neither
// approved nor placed automatically while primary is proposed.
func coverSameContract(primary, covered *rpc.TradeProposal) {
	primary.Covers = append(primary.Covers, sameContractCoverage(*covered, false))
	covered.CoveredBy = primary.Key
	sale := fmt.Sprintf("%s %d", strings.ToLower(primary.Action), primary.Quantity)
	blocker := rpc.TradingBlocker{
		Code:    CoveredCode,
		Message: fmt.Sprintf("covered by %s: %s asks to %s now, which meets this rule too", primary.Key, SameContractRule(*primary), sale),
		Action:  "Review the covering proposal. This row recomputes once its order fills or is cancelled.",
	}
	if sameContractStanding(*covered) && !sameContractStanding(*primary) {
		blocker.Message = fmt.Sprintf("covered by %s: %s asks to %s now; the sale goes first, and this trailing stop re-proposes for what is left once it fills or is cancelled", primary.Key, SameContractRule(*primary), sale)
	}
	covered.State = rpc.TradeProposalStateBlocked
	covered.Blockers = AddBlocker(covered.Blockers, blocker)
	if covered.OptionExit != nil {
		SetOptionExitReadiness(covered, false)
	}
}

// SameContractRule names a row's rule in plain words for a blocker message.
func SameContractRule(p rpc.TradeProposal) string {
	switch p.Bucket {
	case rpc.TradeProposalBucketOptionLossExit:
		return "the loss exit"
	case rpc.TradeProposalBucketOptionExpiryClose:
		return "the expiry close"
	case rpc.TradeProposalBucketTrailingStop:
		if p.OptionExit != nil && p.OptionExit.Kind == risk.OptionExitActionProfitTake {
			return "the profit take"
		}
		return "the trailing stop"
	case rpc.TradeProposalBucketRiskReduction:
		if IsHedgeTrim(p) {
			return "the protection trim"
		}
		return "the issuer trim"
	case rpc.TradeProposalBucketBudgetReduction:
		return "the budget governor"
	case rpc.TradeProposalBucketMandateReduction:
		return "the mandate reduction"
	case rpc.TradeProposalBucketThetaHygiene:
		return "theta hygiene"
	default:
		return strings.ReplaceAll(p.Bucket, "_", " ")
	}
}

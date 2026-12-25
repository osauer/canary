// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reduction

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// AdaptiveNote is the terms' plain statement when a reduction asked for
// or would default to Adaptive on a contract the broker layer does not send
// it for; the order is then a plain limit at the mid.
const AdaptiveNote = "Adaptive not supported for this contract"

// AdaptivePriority resolves the priority a reduce asks for. Empty means
// Normal (the reduction default); "none" asks for a plain limit; Normal,
// Patient and Urgent are IBKR's priorities. Anything else is refused rather
// than silently mapped to a default.
func AdaptivePriority(requested string) (string, []rpc.TradingBlocker) {
	switch strings.ToLower(strings.TrimSpace(requested)) {
	case "":
		return "Normal", nil
	case "none", "off", "plain":
		return "", nil
	case "normal":
		return "Normal", nil
	case "patient":
		return "Patient", nil
	case "urgent":
		return "Urgent", nil
	default:
		return "", []rpc.TradingBlocker{{Code: "bad_request", Message: fmt.Sprintf("adaptive_priority %q is not Normal, Patient, Urgent or none", strings.TrimSpace(requested)), Action: "Choose Normal, Patient or Urgent, or none for a plain limit."}}
	}
}

// adaptiveSupported reports whether the reduce order for this contract
// can carry IBKR's Adaptive algorithm as Canary sends it: a US stock or ETF
// limit routed SMART for the regular session, the one shape the broker layer
// admits (pkg/ibkr validateAdaptiveOrder). An option cannot: the broker layer
// refuses an Adaptive option order, so the reduction sends a plain limit at
// the mid and its terms say so. Nor can a dollar line listed abroad, which the
// order path may move off SMART once the broker has named its routes.
func adaptiveSupported(contract rpc.ContractParams) bool {
	switch strings.ToUpper(strings.TrimSpace(contract.SecType)) {
	case "STK", "ETF":
	default:
		return false
	}
	if exchange := strings.ToUpper(strings.TrimSpace(contract.Exchange)); exchange != "" && exchange != "SMART" {
		return false
	}
	if market, listed := marketcal.VenueMarket(contract.PrimaryExch); listed && market != marketcal.MarketUSEquity {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(contract.Currency), "USD")
}

// Prepared holds the resolved order intent and disclosure for a trim.
type Prepared struct {
	Row      rpc.PositionView
	Params   rpc.OrderPreviewParams
	secType  string
	Action   string
	Qty      int
	Hedge    bool
	AlgoNote string
	// Committed is what Canary's own working orders already sell of the
	// line, disclosed beside the size.
	Committed float64
}

// AllowanceFor is the policy's allowance for the holding's security
// type, or the blocker naming the key that is not written.
func AllowanceFor(limits *risk.ConstitutionOrderLimits, row rpc.PositionView) (float64, []rpc.TradingBlocker) {
	pct, err := limits.ReduceAllowancePctFor(orderbook.WireSecType(row.SecType))
	if err != nil {
		return 0, []rpc.TradingBlocker{{Code: "reduce_allowance_unset", Message: err.Error(), Action: "Restart Canary so it writes the owner's allowances, then preview again; nothing was sent."}}
	}
	return pct, nil
}

// Prepare assembles the gated order-preview params for a row whose
// quantity has already been resolved — by QuantityForPercent (single
// position) or by the portfolio sweep's dollar-delta pro-rata allocator. It is
// the shared tail both sizing paths converge on. adaptive is the resolved
// priority ("" for a plain limit); it rides on the draft only where the
// contract supports Adaptive, otherwise the terms carry AdaptiveNote.
// allowance is the policy's percent beyond the touch the limit is priced at.
func Prepare(row rpc.PositionView, qty int, timeoutMs int, adaptive string, allowance float64) Prepared {
	secType := orderbook.WireSecType(row.SecType)
	action := rpc.OrderActionSell
	if row.Quantity < 0 {
		action = rpc.OrderActionBuy
	}
	contract := orderbook.HeldContract(row, secType)
	params := rpc.OrderPreviewParams{
		Action:    action,
		Contract:  contract,
		Quantity:  qty,
		OrderType: rpc.OrderTypeLMT,
		Strategy:  rpc.OrderStrategyAllowanceLimit,
		Allowance: &rpc.OrderAllowanceLimit{Pct: allowance},
		TIF:       rpc.OrderTIFDay,
		TimeoutMs: timeoutMs,
		Source:    orderbook.SourceReduction,
	}
	prep := Prepared{Row: row, Params: params, secType: secType, Action: action, Qty: qty}
	switch {
	case adaptive == "":
	case adaptiveSupported(contract):
		prep.Params.AdaptivePriority = adaptive
	default:
		prep.AlgoNote = AdaptiveNote
	}
	return prep
}

// PrepareQuantity is the portfolio sweep's entry point: qty is already
// sized by the caller's dollar-delta pro-rata allocation, so this only
// re-checks eligibility and a positive quantity (defense-in-depth — the
// caller should never offer an out-of-scope row or a zero qty) and reads the
// policy's allowance for the security type, refusing when it is not written,
// before building the same gated order shape prepareReduceForRow produces
// from a percent.
func PrepareQuantity(row rpc.PositionView, qty int, timeoutMs int, adaptive string, limits *risk.ConstitutionOrderLimits) (Prepared, []rpc.TradingBlocker) {
	if !Eligible(row) {
		return Prepared{Row: row}, []rpc.TradingBlocker{{Code: "not_reducible", Message: fmt.Sprintf("%s %s is not eligible for a portfolio trim", row.Symbol, orderbook.WireSecType(row.SecType)), Action: "The sweep covers stocks/ETFs and long options."}}
	}
	if qty < 1 {
		return Prepared{Row: row}, []rpc.TradingBlocker{{Code: "qty_zero", Message: "this holding's allocated risk share rounded to less than one unit", Action: "Nothing to trim at this percentage; choose a larger percentage."}}
	}
	allowance, blockers := AllowanceFor(limits, row)
	if len(blockers) > 0 {
		return Prepared{Row: row}, blockers
	}
	return Prepare(row, qty, timeoutMs, adaptive, allowance), nil
}

// ResultBase seeds the result with the resolved disclosure fields shared
// by preview and submit. It derives the holding identity from the resolved row
// so blocker-only results (hedge_excluded, percent_too_small) still disclose
// what was being acted on.
func ResultBase(prep Prepared, percent int, now time.Time) rpc.TradeProposalReduceResult {
	secType := prep.secType
	if secType == "" && prep.Row.SecType != "" {
		secType = orderbook.WireSecType(prep.Row.SecType)
	}
	return rpc.TradeProposalReduceResult{
		ConID:             prep.Row.ConID,
		Symbol:            strings.ToUpper(strings.TrimSpace(prep.Row.Symbol)),
		SecType:           secType,
		Action:            prep.Action,
		Percent:           percent,
		PositionQuantity:  prep.Row.Quantity,
		ReduceQuantity:    prep.Qty,
		CommittedQuantity: prep.Committed,
		HedgeLike:         prep.Hedge,
		AsOf:              now,
	}
}

// quoteMid is the mid of a quote, for the review: the quote's own
// midpoint, else the bid-ask mid.
func quoteMid(quote rpc.OrderQuoteSnapshot) (float64, bool) {
	if quote.Midpoint != nil && *quote.Midpoint > 0 && !math.IsInf(*quote.Midpoint, 0) {
		return *quote.Midpoint, true
	}
	if quote.Bid != nil && quote.Ask != nil && *quote.Bid > 0 && *quote.Ask >= *quote.Bid {
		return (*quote.Bid + *quote.Ask) / 2, true
	}
	return 0, false
}

// PriceBound states the worst price the signed draft trades at: its
// limit, the allowance and the touch it was priced from, and the mid of the
// reviewed quote. A draft without an allowance (a token from before the
// worst-price rule) has none.
func PriceBound(draft rpc.OrderDraft, reviewed rpc.OrderQuoteSnapshot) (rpc.TradeProposalReducePriceBound, bool) {
	a := draft.Allowance
	if a == nil || !(a.Pct >= 0) || math.IsInf(a.Pct, 0) || !positiveFinite(a.Reference) || !positiveFinite(draft.LimitPrice) {
		return rpc.TradeProposalReducePriceBound{}, false
	}
	side := "bid"
	if strings.EqualFold(draft.Action, rpc.OrderActionBuy) {
		side = "ask"
	}
	mid, _ := quoteMid(reviewed)
	return rpc.TradeProposalReducePriceBound{Side: side, Reference: a.Reference, ReferenceMid: mid, AllowancePct: a.Pct, WorstPrice: draft.LimitPrice}, true
}

// AlgoNoteFor says, for a draft without Adaptive, whether the contract
// is the reason.
func AlgoNoteFor(draft rpc.OrderDraft) string {
	if draft.AdaptivePriority == "" && !adaptiveSupported(draft.Contract) {
		return AdaptiveNote
	}
	return ""
}

// TermsFor is the exact-terms block a token binds, written from the
// signed draft and the quote it was priced from.
func TermsFor(draft rpc.OrderDraft, quote rpc.OrderQuoteSnapshot, tokenID string, expiresAt time.Time, algoNote string) *rpc.TradeProposalReduceTerms {
	terms := &rpc.TradeProposalReduceTerms{
		PreviewTokenID:   tokenID,
		ExpiresAt:        expiresAt,
		Contract:         draft.Contract,
		Action:           draft.Action,
		Quantity:         draft.Quantity,
		OrderType:        draft.OrderType,
		LimitPrice:       draft.LimitPrice,
		TIF:              draft.TIF,
		AdaptivePriority: draft.AdaptivePriority,
		AlgoNote:         algoNote,
	}
	if draft.AdaptivePriority != "" {
		terms.Algo = "Adaptive"
	}
	terms.PriceBound, _ = PriceBound(draft, quote)
	return terms
}

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
)

// MarkJournalOrdersAbsent names the recorded open orders a complete broker
// snapshot did not show: what became of them is unknown.
func MarkJournalOrdersAbsent(summary *rpc.ProtectionCoverageSummary, orders []rpc.OrderView) {
	if summary == nil || len(orders) == 0 {
		return
	}
	for _, order := range orders {
		underlying := strings.ToUpper(strings.TrimSpace(order.Symbol))
		if underlying == "" {
			underlying = "JOURNAL_ORDER"
		}
		coverageOrder := protectionOrder(order)
		summary.ByUnderlying = append(summary.ByUnderlying, rpc.ProtectionCoverageRow{
			Underlying: underlying, State: rpc.ProtectionCoverageStateUnknown,
			Orders:       []rpc.ProtectionCoverageOrder{coverageOrder},
			WarningCodes: []string{"journal_order_absent_from_broker_snapshot", "reconcile_required"},
			Message:      "an open daemon-journaled order was absent from the complete broker API snapshot; terminal state is unknown",
		})
		summary.Counts.Unknown++
	}
	summary.Status = rpc.ProtectionCoverageStateUnknown
	summary.WarningCodes = AppendProtectionCode(summary.WarningCodes, "journal_order_absent_from_broker_snapshot")
	sortProtectionRows(summary.ByUnderlying)
}

// MarkInventoryUnmatched says that the broker showed an order Canary has no
// record of.
func MarkInventoryUnmatched(summary *rpc.ProtectionCoverageSummary) {
	if summary == nil {
		return
	}
	summary.ByUnderlying = append(summary.ByUnderlying, rpc.ProtectionCoverageRow{
		Underlying: "UNMATCHED_API_ORDER", State: rpc.ProtectionCoverageStateUnknown,
		WarningCodes: []string{"unmatched_api_orders_uncovered"},
		Message:      "an all-client API open-order row is outside the daemon journal authority",
	})
	summary.Counts.Unknown++
	summary.Status = rpc.ProtectionCoverageStateUnknown
	summary.WarningCodes = AppendProtectionCode(summary.WarningCodes, "unmatched_api_orders_uncovered")
	sortProtectionRows(summary.ByUnderlying)
}

// MarkJournalIncomplete says that a broker report was not recorded.
func MarkJournalIncomplete(summary *rpc.ProtectionCoverageSummary) {
	if summary == nil {
		return
	}
	summary.ByUnderlying = append(summary.ByUnderlying, rpc.ProtectionCoverageRow{
		Underlying: "ORDER_JOURNAL", State: rpc.ProtectionCoverageStateUnknown,
		WarningCodes: []string{"order_lifecycle_persistence_incomplete"},
		Message:      "a broker lifecycle callback was not durably recorded; authoritative reconciliation is required",
	})
	summary.Counts.Unknown++
	summary.Status = rpc.ProtectionCoverageStateUnknown
	summary.WarningCodes = AppendProtectionCode(summary.WarningCodes, "order_lifecycle_persistence_incomplete")
	sortProtectionRows(summary.ByUnderlying)
}

// MarkStopNotRestored says on an unprotected or partly protected holding that
// a stop Canary took away for a sale is not back.
func MarkStopNotRestored(summary *rpc.ProtectionCoverageSummary, symbol, report string) {
	if summary == nil {
		return
	}
	i := protectionRowByUnderlying(summary.ByUnderlying, symbol)
	if i < 0 {
		return
	}
	row := &summary.ByUnderlying[i]
	if row.State != rpc.ProtectionCoverageStateUnprotected && row.State != rpc.ProtectionCoverageStatePartial {
		return
	}
	row.WarningCodes = AppendProtectionCode(row.WarningCodes, "stop_not_restored")
	if row.Message != "" {
		row.Message += "; "
	}
	row.Message += report
}

// ProtectionIdentityAmbiguous rejects every relevant match that would
// fall back to a symbol because either side lacks a contract ID. Distinct
// positive ConIDs remain safe because the coverage matcher uses exact contract
// identity first.
func ProtectionIdentityAmbiguous(positions *rpc.PositionsResult, orders []rpc.OrderView) bool {
	if positions == nil {
		return true
	}
	bySymbol := make(map[string][]rpc.PositionView)
	for _, position := range positions.Stocks {
		if !StockLike(position) || position.Quantity == 0 {
			continue
		}
		symbol := strings.ToUpper(strings.TrimSpace(position.Symbol))
		if symbol == "" {
			return true
		}
		bySymbol[symbol] = append(bySymbol[symbol], position)
	}
	for symbol, sameSymbol := range bySymbol {
		seenConIDs := make(map[int]struct{}, len(sameSymbol))
		for _, position := range sameSymbol {
			if position.ConID > 0 {
				if _, duplicate := seenConIDs[position.ConID]; duplicate {
					return true
				}
				seenConIDs[position.ConID] = struct{}{}
			} else if len(sameSymbol) > 1 {
				return true
			}
		}
		for _, order := range orders {
			if !protectiveStop(order) {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(order.Symbol), symbol) {
				continue
			}
			if order.ConID <= 0 {
				return true
			}
			for _, position := range sameSymbol {
				if position.ConID <= 0 {
					return true
				}
			}
		}
	}
	return false
}

const quantityEpsilon = 1e-9

// ProtectionOrderShown reports whether an order belongs to a reply narrowed to
// a symbol and a type.
func ProtectionOrderShown(view rpc.OrderView, symbolFilter, typeFilter string) bool {
	if symbolFilter = strings.ToUpper(strings.TrimSpace(symbolFilter)); symbolFilter != "" && !strings.EqualFold(view.Symbol, symbolFilter) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(typeFilter)) {
	case "", "stk":
		return StockOrder(view)
	case "opt":
		return false
	default:
		return true
	}
}

// Protection says of every held stock how much of it working stops would sell,
// names the stops that no longer fit the position and ranks what is open.
// Without the order record the coverage is unknown, never none.
func Protection(pos *rpc.PositionsResult, orders []rpc.OrderView, ordersAvailable bool, unavailableMessage string, now time.Time) *rpc.ProtectionCoverageSummary {
	out := &rpc.ProtectionCoverageSummary{AsOf: now, Status: "ok"}
	if pos == nil {
		out.Status = rpc.ProtectionCoverageStateUnknown
		out.Message = "positions unavailable"
		out.WarningCodes = append(out.WarningCodes, "positions_unavailable")
		return out
	}
	if !ordersAvailable {
		out.Status = rpc.ProtectionCoverageStateUnknown
		out.Message = unavailableMessage
		out.WarningCodes = append(out.WarningCodes, "order_journal_unavailable")
		for _, row := range pos.Stocks {
			if !StockLike(row) || row.Quantity == 0 {
				continue
			}
			coverageRow := baseProtectionRow(row, pos)
			coverageRow.State = rpc.ProtectionCoverageStateUnknown
			coverageRow.Message = "open-order journal unavailable; protection coverage unknown"
			out.ByUnderlying = append(out.ByUnderlying, coverageRow)
			out.Counts.Unknown++
		}
		sortProtectionRows(out.ByUnderlying)
		return out
	}

	for _, row := range pos.Stocks {
		if !StockLike(row) || row.Quantity == 0 {
			continue
		}
		coverageRow := baseProtectionRow(row, pos)
		positionQty := math.Abs(row.Quantity)
		for _, order := range orders {
			if !stopForPosition(order, row) {
				continue
			}
			coverageOrder := protectionOrder(order)
			if order.EntryLink != nil && (order.EntryState == "held" || order.EntryState == "activation_pending") {
				coverageOrder.LastMessage = "Waiting for full entry fill and separate stop activation"
				coverageRow.Orders = append(coverageRow.Orders, coverageOrder)
				coverageRow.WarningCodes = AppendProtectionCode(coverageRow.WarningCodes, "entry_stop_pending")
			} else if StopCounts(order, row) {
				coverageRow.ProtectedQuantity += orderbook.Remaining(order)
			} else {
				coverageRow.Orders = append(coverageRow.Orders, coverageOrder)
				coverageRow.WarningCodes = AppendProtectionCode(coverageRow.WarningCodes, "reconcile_required")
			}
		}
		if coverageRow.ProtectedQuantity > positionQty {
			coverageRow.ProtectedQuantity = positionQty
		}
		coverageRow.UnprotectedQuantity = math.Max(positionQty-coverageRow.ProtectedQuantity, 0)
		coverageRow.UnprotectedNotionalBase = unprotectedBase(row, coverageRow.UnprotectedQuantity)
		coverageRow.UnprotectedNotionalBaseCurrency = BaseCurrency(pos)
		switch {
		case containsProtectionCode(coverageRow.WarningCodes, "reconcile_required"):
			coverageRow.State = rpc.ProtectionCoverageStateReconcileRequired
			coverageRow.Message = "open protective order no longer reconciles with the current position"
			out.Counts.ReconcileRequired++
		// The proposal engine already declines to propose for a defunct row,
		// so counting it as unprotected would raise an alarm no proposal can
		// answer — and its zero notional would suppress the euro figure for
		// the whole book.
		case !rpc.ExpectsMarketData(row):
			coverageRow.State = rpc.ProtectionCoverageStateNotProtectable
			coverageRow.WarningCodes = AppendProtectionCode(coverageRow.WarningCodes, "zero_value_stock_position")
			coverageRow.Message = "defunct or unquoted holding; no mark to protect — reconcile with broker records"
			out.Counts.NotProtectable++
		case coverageRow.ProtectedQuantity <= quantityEpsilon:
			coverageRow.State = rpc.ProtectionCoverageStateUnprotected
			out.Counts.Unprotected++
		case coverageRow.ProtectedQuantity+quantityEpsilon < positionQty:
			coverageRow.State = rpc.ProtectionCoverageStatePartial
			out.Counts.Partial++
		default:
			coverageRow.State = rpc.ProtectionCoverageStateCovered
			out.Counts.Covered++
		}
		out.ByUnderlying = append(out.ByUnderlying, coverageRow)
		if coverageRow.UnprotectedNotionalBase != nil {
			out.UnprotectedNotionalBase = addFloatPtr(out.UnprotectedNotionalBase, *coverageRow.UnprotectedNotionalBase)
			if out.UnprotectedNotionalBaseCurrency == "" {
				out.UnprotectedNotionalBaseCurrency = coverageRow.UnprotectedNotionalBaseCurrency
			}
		}
	}

	for _, order := range orders {
		if !orderbook.NeedsReconciling(order) || !protectiveStop(order) {
			continue
		}
		current := orderbook.HeldQuantity(pos, order)
		coverageOrder := protectionOrder(order)
		if math.Abs(current) <= quantityEpsilon {
			row := rpc.ProtectionCoverageRow{
				Underlying:   strings.ToUpper(strings.TrimSpace(order.Symbol)),
				State:        rpc.ProtectionCoverageStateOrphanedOrder,
				Orders:       []rpc.ProtectionCoverageOrder{coverageOrder},
				WarningCodes: []string{"orphaned_order", "reconcile_required"},
				Message:      "protective order remains open but the current position is flat",
			}
			out.ByUnderlying = append(out.ByUnderlying, row)
			out.OrphanedOrders = append(out.OrphanedOrders, coverageOrder)
			out.Counts.OrphanedOrder++
			continue
		}
		if protectionRowByUnderlying(out.ByUnderlying, order.Symbol) < 0 {
			row := rpc.ProtectionCoverageRow{
				Underlying:       strings.ToUpper(strings.TrimSpace(order.Symbol)),
				State:            rpc.ProtectionCoverageStateReconcileRequired,
				PositionQuantity: current,
				Orders:           []rpc.ProtectionCoverageOrder{coverageOrder},
				WarningCodes:     []string{"reconcile_required"},
				Message:          "protective order no longer reconciles with the current position",
			}
			out.ByUnderlying = append(out.ByUnderlying, row)
			out.Counts.ReconcileRequired++
		}
		out.ReconcileRequiredOrders = append(out.ReconcileRequiredOrders, coverageOrder)
	}

	sortProtectionRows(out.ByUnderlying)
	out.LargestUnprotected = largestUnprotected(out.ByUnderlying, 5)
	if out.Counts.Unknown > 0 {
		out.Status = rpc.ProtectionCoverageStateUnknown
	} else if out.Counts.OrphanedOrder > 0 || out.Counts.ReconcileRequired > 0 {
		out.Status = rpc.ProtectionCoverageStateReconcileRequired
	} else if out.Counts.Unprotected > 0 || out.Counts.Partial > 0 {
		out.Status = "review"
	}
	return out
}

// StockLike reports a stock or fund line, the kind a stop can protect.
func StockLike(row rpc.PositionView) bool {
	switch strings.ToUpper(strings.TrimSpace(row.SecType)) {
	case rpc.SecTypeStock, "STK", "ETF":
		return true
	default:
		return false
	}
}

// StockOrder reports an order on a stock or fund.
func StockOrder(order rpc.OrderView) bool {
	switch strings.ToUpper(strings.TrimSpace(order.SecType)) {
	case rpc.SecTypeStock, "STK", "ETF":
		return true
	default:
		return false
	}
}

func baseProtectionRow(row rpc.PositionView, pos *rpc.PositionsResult) rpc.ProtectionCoverageRow {
	out := rpc.ProtectionCoverageRow{
		Underlying:        strings.ToUpper(strings.TrimSpace(row.Symbol)),
		PositionQuantity:  row.Quantity,
		MarketValueBase:   cloneFloat64Ptr(row.MarketValueBase),
		MarketValuePctNLV: MarketValuePct(row, pos),
	}
	if out.MarketValueBase != nil {
		v := math.Abs(*out.MarketValueBase)
		out.MarketValueBase = &v
	}
	return out
}

func unprotectedBase(row rpc.PositionView, unprotectedQty float64) *float64 {
	if row.MarketValueBase == nil || row.Quantity == 0 || unprotectedQty <= quantityEpsilon {
		return nil
	}
	v := math.Abs(*row.MarketValueBase) * unprotectedQty / math.Abs(row.Quantity)
	return &v
}

func stopForPosition(order rpc.OrderView, row rpc.PositionView) bool {
	if !protectiveStop(order) {
		return false
	}
	return orderbook.HoldingMatches(row, order)
}

func protectiveStop(order rpc.OrderView) bool {
	if !order.Open || !StockOrder(order) || !orderbook.IsStop(order) {
		return false
	}
	return strings.EqualFold(order.OpenClose, "C") || strings.EqualFold(order.Source, orderbook.SourceProposals)
}

// StopCounts reports whether a stop protects the position now: it works at the
// broker, reconciles with it and could still close it.
func StopCounts(order rpc.OrderView, row rpc.PositionView) bool {
	if order.EntryLink != nil && order.EntryState != "active" {
		return false
	}
	if orderbook.NeedsReconciling(order) || (order.Deactivated != nil && *order.Deactivated) {
		return false
	}
	switch order.LifecycleStatus {
	case rpc.OrderLifecycleSubmitted, rpc.OrderLifecyclePreSubmitted:
	case rpc.OrderLifecyclePartiallyFilled:
		if order.EntryLink == nil || order.EntryState != "active" {
			return false
		}
	default:
		return false
	}
	return orderbook.CanCloseHolding(order, row.Quantity, orderbook.Remaining(order))
}

func protectionOrder(order rpc.OrderView) rpc.ProtectionCoverageOrder {
	out := rpc.ProtectionCoverageOrder{
		OrderRef:            order.OrderRef,
		Symbol:              order.Symbol,
		SecType:             order.SecType,
		Action:              order.Action,
		OrderType:           order.OrderType,
		TIF:                 order.TIF,
		Remaining:           orderbook.Remaining(order),
		Quantity:            order.Quantity,
		LifecycleStatus:     order.LifecycleStatus,
		ReconciliationState: order.ReconciliationState,
		UpdatedAt:           order.UpdatedAt,
		LastMessage:         order.LastMessage,
	}
	if order.FixedStopPrice > 0 {
		out.StopPrice = new(order.FixedStopPrice)
	}
	if order.Trail != nil && order.Trail.InitialStopPrice > 0 {
		v := order.Trail.InitialStopPrice
		out.StopPrice = &v
	}
	if order.LimitPrice > 0 {
		v := order.LimitPrice
		out.LimitPrice = &v
	}
	return out
}

// AppendProtectionCode adds a warning code once.
func AppendProtectionCode(codes []string, code string) []string {
	if containsProtectionCode(codes, code) {
		return codes
	}
	return append(codes, code)
}

func containsProtectionCode(codes []string, code string) bool {
	return slices.Contains(codes, code)
}

func addFloatPtr(current *float64, next float64) *float64 {
	if current == nil {
		v := next
		return &v
	}
	*current += next
	return current
}

func protectionRowByUnderlying(rows []rpc.ProtectionCoverageRow, underlying string) int {
	underlying = strings.ToUpper(strings.TrimSpace(underlying))
	for i, row := range rows {
		if row.Underlying == underlying {
			return i
		}
	}
	return -1
}

func sortProtectionRows(rows []rpc.ProtectionCoverageRow) {
	slices.SortStableFunc(rows, func(a, b rpc.ProtectionCoverageRow) int {
		if c := cmp.Compare(protectionStateRank(a.State), protectionStateRank(b.State)); c != 0 {
			return c
		}
		return cmp.Compare(a.Underlying, b.Underlying)
	})
}

func protectionStateRank(state string) int {
	switch state {
	case rpc.ProtectionCoverageStateOrphanedOrder:
		return 0
	case rpc.ProtectionCoverageStateReconcileRequired:
		return 1
	case rpc.ProtectionCoverageStateUnprotected:
		return 2
	case rpc.ProtectionCoverageStatePartial:
		return 3
	case rpc.ProtectionCoverageStateUnknown:
		return 4
	case rpc.ProtectionCoverageStateCovered:
		return 5
	default:
		return 6
	}
}

func largestUnprotected(rows []rpc.ProtectionCoverageRow, limit int) []rpc.ProtectionCoverageRow {
	candidates := make([]rpc.ProtectionCoverageRow, 0, len(rows))
	for _, row := range rows {
		if row.UnprotectedNotionalBase != nil && *row.UnprotectedNotionalBase > 0 {
			candidates = append(candidates, row)
		}
	}
	slices.SortStableFunc(candidates, func(a, b rpc.ProtectionCoverageRow) int {
		return cmp.Compare(*b.UnprotectedNotionalBase, *a.UnprotectedNotionalBase)
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	return candidates
}

func cloneFloat64Ptr(in *float64) *float64 {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

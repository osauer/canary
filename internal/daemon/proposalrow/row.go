// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposalrow

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/marketevents"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// SetOptionExitReadiness says whether an option exit is ready, blocked or
// waits for the options session.
func SetOptionExitReadiness(p *rpc.TradeProposal, deferred bool) {
	if p == nil || p.OptionExit == nil {
		return
	}
	x := p.OptionExit
	x.Readiness = "blocked"
	if len(p.Blockers) == 0 && x.Kind != "review" && p.State == rpc.TradeProposalStateGenerated {
		x.Readiness = "ready"
		return
	}
	closedBlocker := slices.ContainsFunc(p.Blockers, func(b rpc.TradingBlocker) bool { return b.Code == "option_rth_closed" })
	if !deferred || x.Kind != "review" || x.Intent != "directional" || x.EconomicRole == risk.IndexPutRoleProtection || !closedBlocker {
		return
	}
	for _, b := range p.Blockers {
		switch b.Code {
		case "option_rth_closed", "live_option_quote_required", "fresh_option_quote_required", "two_sided_option_quote_required", "directional_role_not_confirmed", "option_exit_measurement_unavailable":
		default:
			return
		}
	}
	x.Readiness = "waiting"
	// No threshold was measured during intentional deferral. Keep all
	// blockers, including the summary consequence, for adapters and audit.
	x.ReferencePrice, x.ReturnPct = nil, nil
}

// BlockBy blocks a row for one blocker.
func BlockBy(p *rpc.TradeProposal, blocker rpc.TradingBlocker) {
	if p == nil {
		return
	}
	p.State = rpc.TradeProposalStateBlocked
	p.Blockers = appendTradingBlockerOnce(p.Blockers, blocker)
}

// Block blocks a row.
func Block(p *rpc.TradeProposal, code, message string) {
	if p == nil {
		return
	}
	p.State = rpc.TradeProposalStateBlocked
	p.Blockers = appendTradingBlockerOnce(p.Blockers, rpc.TradingBlocker{Code: code, Message: message})
}

// New is the row that closes or reduces qty of a held row, as a day limit at
// the mark until its bucket says otherwise.
func New(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, bucket string, row rpc.PositionView, action string, qty int, effect string, reason string) rpc.TradeProposal {
	secType := orderbook.WireSecType(row.SecType)
	contract := orderbook.HeldContract(row, secType)
	maxQuantity := 0
	if !math.IsNaN(row.Quantity) && !math.IsInf(row.Quantity, 0) {
		maxQuantity = int(math.Ceil(math.Abs(row.Quantity)))
	}
	p := rpc.TradeProposal{Key: Key(bucket, contract, action), State: rpc.TradeProposalStateGenerated, Bucket: bucket, Symbol: contract.Symbol, SecType: secType, Action: action, Quantity: qty, MaxQuantity: maxQuantity, PositionQuantity: row.Quantity, PositionEffect: effect, OrderType: rpc.OrderTypeLMT, TIF: rpc.OrderTIFDay, Contract: contract, Reason: reason, PolicyID: policy.PolicyID, PolicyVersion: policy.PolicyVersion, PolicyFingerprint: status.Fingerprint, SourceFingerprints: sources, CreatedAt: now}
	if row.Mark > 0 {
		v := row.Mark
		p.LimitPrice = &v
		p.Notional = math.Abs(row.Mark) * float64(qty) * float64(max(row.Multiplier, 1))
	}
	return p
}

// ApplyMarketEvents puts the market events that bear on a row on it, and
// blocks the row where one stops trading.
func ApplyMarketEvents(prop *rpc.TradeProposal, events *rpc.MarketEventsResult) {
	if prop == nil || events == nil {
		return
	}
	flags := marketEventFlags(*prop, events)
	if len(flags) == 0 {
		return
	}
	prop.MarketFlags = flags
	for _, flag := range flags {
		switch {
		case flag.ID == rpc.MarketEventHaltRegulatoryOrNews && flag.Status == rpc.MarketEventStatusActive:
			blockForMarketEvent(prop, flag, "active halt")
		case flag.ID == rpc.MarketEventLULDRecent && flag.Status == rpc.MarketEventStatusActive:
			blockForMarketEvent(prop, flag, "active LULD pause")
		}
	}
}

func marketEventFlags(prop rpc.TradeProposal, events *rpc.MarketEventsResult) []rpc.MarketEventFlag {
	if events == nil || events.BySymbol == nil {
		return nil
	}
	symbol := strings.ToUpper(strings.TrimSpace(prop.Symbol))
	if symbol == "" {
		return nil
	}
	out := []rpc.MarketEventFlag{}
	for _, flag := range events.BySymbol[symbol] {
		if !marketEventFlagApplies(prop, flag) {
			continue
		}
		out = append(out, flag)
	}
	slices.SortFunc(out, func(a, b rpc.MarketEventFlag) int {
		if c := marketevents.CompareSeverity(a.Severity, b.Severity); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func marketEventFlagApplies(prop rpc.TradeProposal, flag rpc.MarketEventFlag) bool {
	switch flag.ID {
	case rpc.MarketEventHaltRegulatoryOrNews, rpc.MarketEventLULDRecent:
		return flag.Status == rpc.MarketEventStatusActive || flag.Status == rpc.MarketEventStatusRecent
	case rpc.MarketEventRegSHOThreshold:
		return CloseReduceEffect(prop.PositionEffect)
	case rpc.MarketEventBorrowInventoryTight, rpc.MarketEventBorrowFeeExtreme:
		return prop.PositionQuantity < 0 &&
			strings.EqualFold(prop.Action, rpc.OrderActionBuy) &&
			CloseReduceEffect(prop.PositionEffect)
	default:
		return flag.Status == rpc.MarketEventStatusActive || flag.Status == rpc.MarketEventStatusRecent
	}
}

// blockForMarketEvent blocks a row because of one market event.
func blockForMarketEvent(prop *rpc.TradeProposal, flag rpc.MarketEventFlag, reason string) {
	prop.State = rpc.TradeProposalStateBlocked
	code := "market_event_" + flag.ID
	message := fmt.Sprintf("%s is %s for %s", flag.Label, reason, flag.Symbol)
	if flag.Source != "" {
		message += " (" + flag.Source + ")"
	}
	prop.Blockers = appendTradingBlockerOnce(prop.Blockers, rpc.TradingBlocker{
		Code:    code,
		Message: message + "; refresh proposals after the market event clears.",
		Action:  "Wait for fresh tradability context before previewing or submitting this protection proposal.",
	})
}

// MergeBlockers joins two lists, each code once.
func MergeBlockers(first, second []rpc.TradingBlocker) []rpc.TradingBlocker {
	out := append([]rpc.TradingBlocker(nil), first...)
	for _, blocker := range second {
		out = appendTradingBlockerOnce(out, blocker)
	}
	return out
}

// CloseReduceEffect reports whether an order only closes or reduces a holding.
func CloseReduceEffect(effect string) bool {
	switch effect {
	case rpc.OrderPositionEffectClose, rpc.OrderPositionEffectReduce:
		return true
	default:
		return false
	}
}

// IsReduction reports the rows that sell (or buy back) now without an
// exit's own netting: theta hygiene, the issuer trim, the budget governor and
// the mandate's forced reduction.
func IsReduction(p rpc.TradeProposal) bool {
	switch p.Bucket {
	case rpc.TradeProposalBucketThetaHygiene, rpc.TradeProposalBucketRiskReduction, rpc.TradeProposalBucketBudgetReduction,
		rpc.TradeProposalBucketMandateReduction:
		return p.Unit == nil
	default:
		return false
	}
}

// BlockWith blocks a row for each blocker given.
func BlockWith(p *rpc.TradeProposal, blockers []rpc.TradingBlocker) {
	for _, b := range blockers {
		p.State = rpc.TradeProposalStateBlocked
		p.Blockers = appendTradingBlockerOnce(p.Blockers, b)
	}
}

// SupportedSecType reports the security types a proposal may name.
func SupportedSecType(secType string) bool {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "STK", "STOCK", "ETF", "OPT", "OPTION":
		return true
	default:
		return false
	}
}

// AddPositionContext attaches holding-level decision context to a
// single-position proposal: the full position market value, its share of NLV,
// and today's P&L move. This is what a human needs to weigh the action — the
// exposure being acted on and whether the name is up or down today — separate
// from the order size in the proposal head.
func AddPositionContext(prop *rpc.TradeProposal, row rpc.PositionView, acct *rpc.AccountResult) {
	if prop == nil {
		return
	}
	prop.PositionMarketValue = row.MarketValue
	if prop.MarketValuePctNLV == nil && acct != nil && acct.NetLiquidation > 0 && row.MarketValueBase != nil {
		pct := *row.MarketValueBase / acct.NetLiquidation * 100
		prop.MarketValuePctNLV = &pct
	}
	prop.PositionDayChangeMoney = cloneFloat64Ptr(row.DayChangeMoney)
	prop.PositionDayChangePct = cloneFloat64Ptr(row.DayChangePct)
	prop.PositionDayChangeCurrency = nonEmptyString(row.Currency, prop.Contract.Currency)
}

// AddGroupContext is the group-level analogue: a risk-reduction
// proposal acts on a whole single-name group (stock + its options), so the
// decision context is the group's total market value and today's group P&L,
// not one leg. MarketValuePctNLV is already set from the group; this fills the
// market value and today's move (reported in base currency, the only currency
// the daemon aggregates group P&L in).
func AddGroupContext(prop *rpc.TradeProposal, group rpc.PositionGroup, acct *rpc.AccountResult) {
	if prop == nil {
		return
	}
	prop.PositionMarketValue = group.GroupMarketValue
	if group.GroupDailyPnLBase != nil {
		prop.PositionDayChangeMoney = cloneFloat64Ptr(group.GroupDailyPnLBase)
		if acct != nil {
			prop.PositionDayChangeCurrency = strings.ToUpper(strings.TrimSpace(acct.BaseCurrency))
		}
		if group.GroupMarketValueBase != nil && *group.GroupMarketValueBase != 0 {
			pct := *group.GroupDailyPnLBase / *group.GroupMarketValueBase * 100
			prop.PositionDayChangePct = &pct
		}
	}
}

// Inputs is what one refresh generates its rows from: the
// protection policy in force and one read of the account, its positions and
// the market's events. No generator changes it.
type Inputs struct {
	Policy       policyfiles.Protection
	Status       rpc.ProtectionPolicyStatus
	Acct         *rpc.AccountResult
	Pos          *rpc.PositionsResult
	Sources      rpc.TradeProposalSourceFingerprints
	MarketEvents *rpc.MarketEventsResult
	Scope        stateio.BrokerScope
	Now          time.Time
}

// FormatMoney writes an amount in whole units with its currency.
func FormatMoney(value float64, currency string) string {
	if currency = strings.TrimSpace(currency); currency == "" {
		return fmt.Sprintf("%.0f", value)
	}
	return fmt.Sprintf("%.0f %s", value, currency)
}

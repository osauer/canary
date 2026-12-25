// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionexit

import (
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

// This is an evidence collection deadline, not a risk-policy threshold. All
// measurements must have arrived within this one bounded collection window.
const EvidenceBudget = 20 * time.Second

// Evidence is one complete measurement of the book: what each option
// contributes to the whole book's loss, and what it was measured from.
type Evidence struct {
	Current             func() bool
	Failure             string
	TerminalFingerprint string
	Scope               string
	Fingerprint         string
	AsOf                time.Time
	Generation          uint64
	Roles               map[int]string
	// Underlyings holds each option's underlying price from its exact-contract
	// model receipt in this complete collection, keyed by ConID. It is empty
	// for failed, deferred or closed-session evidence.
	Underlyings map[int]float64
	// Closed is true only for an intentional session deferral after complete
	// structural/account checks. It never describes a failed market-data read.
	Closed bool
}

// LiveQuote reports whether a quote is live, current and two-sided.
func LiveQuote(q rpc.OrderQuoteSnapshot) bool {
	return rpc.IsLiveDataType(q.DataType) && !q.Stale && q.Bid != nil && q.Ask != nil && positiveFinite(*q.Bid) && positiveFinite(*q.Ask) && *q.Ask >= *q.Bid && !q.PriceAt.IsZero()
}

// ExactContract is the contract a held row names, and whether it names one
// exactly enough to measure.
func ExactContract(row rpc.PositionView) (rpc.ContractParams, bool) {
	switch strings.ToUpper(strings.TrimSpace(row.SecType)) {
	case "STK", "STOCK", "ETF", "OPT", "OPTION":
	default:
		return rpc.ContractParams{}, false
	}
	typ := orderbook.WireSecType(row.SecType)
	c := orderbook.HeldContract(row, typ)
	if row.ConID <= 0 || strings.TrimSpace(row.Symbol) == "" || strings.TrimSpace(row.Currency) == "" ||
		math.IsNaN(row.Quantity) || math.IsInf(row.Quantity, 0) || row.Quantity == 0 || (typ != "OPT" && typ != "STK") {
		return c, false
	}
	if typ == "OPT" && (row.Multiplier <= 0 || math.Trunc(row.Quantity) != row.Quantity || row.TradingClass == "" || row.LocalSymbol == "" ||
		row.Expiry == "" || !positiveFinite(row.Strike) || (row.Right != "P" && row.Right != "C")) {
		return c, false
	}
	return c, true
}

// ModelValid reports whether a model receipt can price a leg.
func ModelValid(r *ibkr.OptionRiskMeasurement, c rpc.ContractParams, started, now time.Time) bool {
	if r == nil || r.RequestID <= 0 || r.SessionEpoch == 0 || r.DataType != 1 || r.RequestedAt.Before(started) ||
		r.ReceivedAt.Before(r.RequestedAt) || r.ReceivedAt.After(now) || now.Sub(r.ReceivedAt) > EvidenceBudget ||
		r.Delta == nil || math.IsNaN(*r.Delta) || math.IsInf(*r.Delta, 0) || math.Abs(*r.Delta) > 1.05 ||
		r.Underlying == nil || !positiveFinite(*r.Underlying) {
		return false
	}
	w := r.Contract
	return w.ConID == c.ConID && w.Symbol == c.Symbol && w.SecType == c.SecType && w.Currency == c.Currency && w.Exchange == c.Exchange &&
		w.LocalSymbol == c.LocalSymbol && w.TradingClass == c.TradingClass && w.Expiry == c.Expiry && w.Strike == c.Strike && w.Right == c.Right && w.Multiplier == c.Multiplier
}

// EvidenceAt is the evidence as it stands at a moment: failed once it is out
// of date or its book has moved.
func EvidenceAt(evidence Evidence, now time.Time) Evidence {
	if (evidence.Current != nil && !evidence.Current()) || (evidence.Fingerprint != "" && (evidence.AsOf.After(now) || !now.Before(evidence.AsOf.Add(EvidenceBudget)))) {
		return Evidence{Failure: "portfolio_scope_invalid"}
	}
	return evidence
}

// evidenceUnderlying is a held option's underlying price for the expiry
// window: the exact-contract model receipt of this refresh's complete book
// evidence, which the collector already required fresh and live for every
// option. Pass evidence through EvidenceAt first. Failed, deferred
// or expired evidence has none, and zero means unavailable: a stale row, a
// position mark or a shared-cache Greek never stands in.
func evidenceUnderlying(evidence Evidence, conID int) float64 {
	if evidence.Fingerprint == "" || conID <= 0 {
		return 0
	}
	if price := evidence.Underlyings[conID]; positiveFinite(price) {
		return price
	}
	return 0
}

// ScopeFailureMessage says in words why the book could not be measured.
func ScopeFailureMessage(reason string) string {
	switch reason {
	case "broker_session_unavailable":
		return "the broker connection changed or is not ready"
	case "portfolio_session_unavailable":
		return "positions could not be captured from the current broker connection"
	case "account_summary_unavailable":
		return "the fresh broker account-summary request failed or returned no account"
	case "account_summary_not_current":
		return "the broker returned cached account data instead of a completed fresh summary"
	case "account_scope_mismatch":
		return "the fresh account summary does not match the connected account"
	case "account_currency_unproven":
		return "the fresh account summary does not prove the account base currency"
	case "portfolio_scope_changed":
		return "positions or verified terminal-stock evidence changed during account capture"
	case "portfolio_stream_unavailable":
		return "the account-scoped portfolio stream is not current and complete"
	case "position_account_mismatch":
		return "a broker position does not match the connected account"
	case "position_identity_incomplete":
		return "a portfolio instrument is unsupported or lacks required contract identity"
	case "position_scope_incomplete":
		return "broker positions and the analysis portfolio do not contain the same complete set of unique contracts"
	case "position_values_changed":
		return "position quantity or cost basis differs between the broker and analysis portfolio"
	case "position_identity_mismatch":
		return "contract identity differs between the broker and analysis portfolio"
	case "option_terms_mismatch":
		return "option expiry, right, strike, or multiplier differs between the broker and analysis portfolio"
	}
	return ""
}

// ExplainEconomicBlocker says on a row what is missing from the evidence of
// its role.
func ExplainEconomicBlocker(p *rpc.TradeProposal, evidence Evidence) {
	if p.OptionExit == nil {
		return
	}
	message, action := "", ""
	if p.OptionExit.EconomicRole == risk.IndexPutRoleProtection {
		message = "Rulebook classified this exact put as portfolio protection; an independent directional declaration cannot authorize removing protection"
		action = "Review the combined portfolio hedge before considering an exit; the directional option-exit workflow remains blocked."
	} else {
		switch evidence.Failure {
		case "session_closed":
			message = "economic-role measurement is waiting for the regular listed-options session; the complete position scope was checked and live collection was deferred"
			action = "Canary will re-evaluate with fresh exact-contract risk evidence when the session opens."
		case "currency_data_unavailable":
			message = "economic role is unclassified because current explicit currency-to-base evidence is unavailable"
			action = "Restore live currency data for the complete portfolio and refresh; missing FX cannot be treated as parity."
		case "exact_model_unavailable":
			message = "economic role is unclassified because a portfolio option lacks fresh live broker option-risk data (price sensitivity and underlying price) tied to its exact contract and current broker connection"
			action = "Check option market-data availability and permissions, then refresh during the regular session."
		case "portfolio_price_unavailable":
			message = "economic role is unclassified because a non-exempt portfolio stock lacks a fresh live price"
			action = "Restore current stock pricing for the complete portfolio; a missing price is not zero exposure."
		case "session_unknown":
			message = "economic role is unclassified because the official listed-options session is unknown"
			action = "Resolve market-calendar coverage before refreshing the exit check."
		default:
			message = "economic role is unclassified because the complete account and position scope is unavailable, invalid, or changed during measurement"
			if detail := ScopeFailureMessage(evidence.Failure); detail != "" {
				message = "economic role is unclassified because " + detail
			}
			action = "Refresh broker account and positions, resolve unsupported or incomplete rows, and retry from one unchanged portfolio scope."
		}
	}
	for i := range p.Blockers {
		if p.Blockers[i].Code == "directional_role_not_confirmed" {
			p.Blockers[i].Message, p.Blockers[i].Action = message, action
		}
	}
}

// EconomicRole refuses to infer intent from a hedge-listed put's
// product shape. Such a contract must be economically directional under the
// current Rulebook as well as explicitly declared directional by the operator.
func EconomicRole(row rpc.PositionView, pol risk.RulebookPolicy, evidence ...Evidence) (bool, string) {
	if !pol.IsHedgeSymbol(row.Symbol) || !strings.EqualFold(strings.TrimSpace(row.Right), "P") {
		return true, risk.IndexPutRoleDirectional
	}
	if len(evidence) == 1 && evidence[0].Scope != "" && evidence[0].Fingerprint != "" && !evidence[0].AsOf.IsZero() {
		role := evidence[0].Roles[row.ConID]
		if role == risk.IndexPutRoleDirectional || role == risk.IndexPutRoleProtection {
			return role == risk.IndexPutRoleDirectional, role
		}
	}
	return false, risk.IndexPutRoleUnclassified
}

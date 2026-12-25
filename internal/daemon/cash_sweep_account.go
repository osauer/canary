// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// cashLikeByCurrency is cash and classified cash equivalents per currency,
// for the brief's cash row and rule 14's evidence. It is served only while
// the cash sweep is enabled, so the brief and the Rulebook change for nobody
// who has not opted in; ok reports that. reason is set when the account
// ledger itself is unavailable. Equivalents are nil while positions are not
// current or a holding cannot be classified; nil is unavailable, never zero.
func (s *Server) cashLikeByCurrency(acct *rpc.AccountResult, pos *rpc.PositionsResult, positionsCurrent bool) (rows []rpc.BriefCashCurrency, reason string, ok bool) {
	if s == nil || s.policies.protectionPolicies == nil {
		return nil, "", false
	}
	policy, _ := s.policies.protectionPolicies.Active()
	bucket := policy.Cash.Sweep
	if !bucket.On() {
		return nil, "", false
	}
	return cashplan.CashLike(bucket, acct, pos, positionsCurrent)
}

// briefCashRow is the Ready movement's cash-like row; nil while the cash
// sweep is not enabled.
func (s *Server) briefCashRow(acct *rpc.AccountResult, pos *rpc.PositionsResult, positionsCurrent bool) *rpc.BriefCashRow {
	rows, reason, ok := s.cashLikeByCurrency(acct, pos, positionsCurrent)
	if !ok {
		return nil
	}
	if reason != "" {
		return &rpc.BriefCashRow{BriefRowState: briefview.UnavailableState(reason), Currencies: []rpc.BriefCashCurrency{}}
	}
	out := &rpc.BriefCashRow{BriefRowState: briefview.OKState("cash and classified cash equivalents per currency, each in its own unit (trade-date cash)"), Currencies: rows}
	for _, row := range rows {
		if row.CashLike == nil {
			out.BriefRowState = briefview.DegradedState("a currency's cash or cash equivalents are unavailable; nothing is read as zero")
			break
		}
	}
	return out
}

// rulebookCashLike converts the cash-like rows for rule 14's evidence; nil
// while the cash sweep is not enabled or the ledger is unavailable.
func (s *Server) rulebookCashLike(acct *rpc.AccountResult, pos *rpc.PositionsResult, positionsCurrent bool) []risk.CurrencyCashLike {
	rows, reason, ok := s.cashLikeByCurrency(acct, pos, positionsCurrent)
	if !ok || reason != "" {
		return nil
	}
	out := make([]risk.CurrencyCashLike, 0, len(rows))
	for _, row := range rows {
		out = append(out, risk.CurrencyCashLike{Currency: row.Currency, Cash: cloneFloat64Ptr(row.Cash), Equivalents: cloneFloat64Ptr(row.CashEquivalents)})
	}
	return out
}

// cashSweepNeedsYourNumber lists, for canary policy status, what an enabled
// cash sweep still needs from the owner. An absent or disabled sweep is
// opt-in and asks for nothing.
func cashSweepNeedsYourNumber(p *policyfiles.CashSweep) []string {
	if !p.On() {
		return nil
	}
	var out []string
	if missing := p.MissingNumbers(); len(missing) > 0 {
		out = append(out, "cash sweep: holds until you write "+strings.Join(missing, ", ")+" in [cash.sweep]")
	}
	if p.KeepCash == nil {
		out = append(out, "cash sweep: a currency without its own keep_cash holds until you write keep_cash in [cash.sweep]")
	}
	for _, ccy := range slices.Sorted(maps.Keys(p.Currency)) {
		if missing := p.Currency[ccy].MissingNumbers(); len(missing) > 0 {
			out = append(out, fmt.Sprintf("cash sweep: the %s ETF needs %s in [cash.sweep.currency.%s]", ccy, strings.Join(missing, ", "), ccy))
		}
	}
	if _, written := p.Currency["EUR"]; !written {
		out = append(out, "cash sweep: the EUR fallback ETF needs etf_symbol, etf_exchange in [cash.sweep.currency.EUR]; bills still plan")
	}
	if p.TaxReviewedAt == "" {
		out = append(out, "cash sweep: tax treatment not yet confirmed; write tax_reviewed_at in [cash.sweep] once reviewed (advisory, blocks nothing)")
	}
	return out
}

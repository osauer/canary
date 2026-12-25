// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionexit

import (
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// CallHedge reports a long call with something to cover: a short
// stock position in its own underlying, or, for an index call, a short stock
// anywhere in the book. A short elsewhere is unrelated exposure.
func CallHedge(row rpc.PositionView, pos *rpc.PositionsResult, pol risk.RulebookPolicy) bool {
	if pos == nil || !strings.EqualFold(strings.TrimSpace(row.Right), "C") {
		return false
	}
	for _, holding := range pos.Stocks {
		if holding.Quantity < 0 && (normSym(holding.Symbol) == normSym(row.Symbol) || pol.IsHedgeSymbol(row.Symbol)) {
			return true
		}
	}
	return false
}

// PutHedge reports whether a long put covers a long stock it can
// protect: a long stock of its own underlying, or, for a hedge-listed put, a
// long stock anywhere in the book. A long holding elsewhere is unrelated.
func PutHedge(row rpc.PositionView, pos *rpc.PositionsResult, pol risk.RulebookPolicy) bool {
	if pos == nil || !strings.EqualFold(strings.TrimSpace(row.Right), "P") {
		return false
	}
	for _, holding := range pos.Stocks {
		if holding.Quantity > 0 && (normSym(holding.Symbol) == normSym(row.Symbol) || pol.IsHedgeSymbol(row.Symbol)) {
			return true
		}
	}
	return false
}

// HedgeRecord describes one held long option the engine holds as
// protection. A hedge-listed put covers the book and carries the Rulebook's
// whole-book verdict; any other protection leg covers a stock of its own
// underlying, which is structural and needs no measurement.
func HedgeRecord(row rpc.PositionView, pos *rpc.PositionsResult, pol risk.RulebookPolicy, economicRole string, evidence Evidence, now time.Time) rpc.OptionHedge {
	secType := orderbook.WireSecType(row.SecType)
	out := rpc.OptionHedge{
		Symbol:            strings.ToUpper(strings.TrimSpace(row.Symbol)),
		SecType:           secType,
		Contract:          orderbook.HeldContract(row, secType),
		Quantity:          row.Quantity,
		Purpose:           "protection",
		Role:              risk.IndexPutRoleProtection,
		RoleEvidence:      rpc.OptionHedgeEvidenceStructural,
		DTE:               rowDTE(row, now),
		Mark:              row.Mark,
		MarketValueBase:   cloneFloat64Ptr(row.MarketValueBase),
		MarketValuePctNLV: holdings.MarketValuePct(row, pos),
	}
	if row.Multiplier > 0 && row.AvgCost > 0 {
		out.CostBasisPremium = row.AvgCost / float64(row.Multiplier)
	}
	indexPut := pol.IsHedgeSymbol(row.Symbol) && strings.EqualFold(strings.TrimSpace(row.Right), "P")
	switch {
	case indexPut:
		out.Covers = "book"
		switch {
		// The check is Canary's own work and asks nothing of the owner; the
		// sentence says so in plain words and names the standing rule that
		// applies meanwhile.
		case economicRole == risk.IndexPutRoleProtection:
			out.Role, out.RoleEvidence = risk.IndexPutRoleProtection, rpc.OptionHedgeEvidenceMeasured
			out.Detail = "Standing policy holds this index put as portfolio protection, and Canary's check of the whole book confirms it."
		case evidence.Closed:
			out.Role, out.RoleEvidence = risk.IndexPutRoleUnclassified, rpc.OptionHedgeEvidenceClosedMarket
			out.Detail = "Standing policy holds this index put as portfolio protection. Canary checks the whole book during the options session; the standing rule applies until then."
		default:
			out.Role, out.RoleEvidence = risk.IndexPutRoleUnclassified, rpc.OptionHedgeEvidenceUnmeasured
			out.Detail = "Standing policy holds this index put as portfolio protection. Canary's check of the whole book has not completed"
			if evidence.Failure != "" {
				out.Detail += " (" + evidence.Failure + ")"
			}
			out.Detail += "; the standing rule applies."
		}
	case pol.IsHedgeSymbol(row.Symbol):
		out.Covers = "book"
		out.Detail = "This index option covers a short stock position in the book."
	default:
		out.Covers = out.Symbol
		if strings.EqualFold(strings.TrimSpace(row.Right), "P") {
			out.Detail = "This put covers the long " + out.Symbol + " stock position."
		} else {
			out.Detail = "This call covers the short " + out.Symbol + " stock position."
		}
	}
	return out
}

// DirectionalIntents are the contracts the owner declared directional.
func DirectionalIntents(cfg policyfiles.TrailOption) map[int]policyfiles.DirectionalIntent {
	out := make(map[int]policyfiles.DirectionalIntent, len(cfg.DirectionalIntents))
	for _, intent := range cfg.DirectionalIntents {
		if intent.ConID > 0 {
			out[intent.ConID] = intent
		}
	}
	return out
}

// Purpose applies standing policy only to an ordinary, ungrouped
// contract with no exact override. An expired override remains an exception;
// defaults cannot silently renew it or dissolve a strategy.
func Purpose(cfg policyfiles.TrailOption, row rpc.PositionView, pos *rpc.PositionsResult, legs map[int]bool, ambiguous map[string]bool, pol risk.RulebookPolicy, now time.Time) string {
	for _, intent := range cfg.DirectionalIntents {
		if intent.ConID == row.ConID && row.ConID > 0 {
			return intentState(cfg, row.ConID, now)
		}
	}
	contract, valid := ExactContract(row)
	if !valid || contract.SecType != "OPT" || row.Quantity <= 0 || row.Multiplier != 100 || legs[row.ConID] || ambiguous[normSym(row.Symbol)] || pos == nil {
		return "unconfirmed"
	}
	if cfg.DefaultIndexPutsProtection && row.Right == "P" && pol.IsHedgeSymbol(row.Symbol) {
		return "protection"
	}
	if cfg.DefaultLongCallsDirectional && (row.Right == "C" || row.Right == "P") {
		// A long option is a hedge only where there is something it can cover:
		// a call over a short stock of its own underlying, a put over a long
		// stock of its own underlying, or, for an index option, such a stock
		// anywhere in the book. A holding elsewhere is unrelated exposure and
		// does not turn every long option into an open question. A short
		// option of the same underlying is already a spread or an ambiguous
		// set above. An invalid quantity anywhere leaves the book
		// unclassifiable. Hedge-listed puts were classified above when the
		// protection default is on; with it off they follow the same rule.
		if !bookQuantitiesValid(pos) {
			return "unconfirmed"
		}
		if CallHedge(row, pos, pol) || PutHedge(row, pos, pol) {
			return "protection"
		}
		return "directional"
	}
	return "unconfirmed"
}

// bookQuantitiesValid reports whether every held quantity is a
// number; a NaN or infinite quantity anywhere leaves the book unclassifiable.
func bookQuantitiesValid(pos *rpc.PositionsResult) bool {
	for _, holdings := range [][]rpc.PositionView{pos.Stocks, pos.Options} {
		for _, holding := range holdings {
			if math.IsNaN(holding.Quantity) || math.IsInf(holding.Quantity, 0) {
				return false
			}
		}
	}
	return true
}

// StrategyScope preserves confirmed or unresolved strategy membership.
// An inferred pair of long options may be managed independently only when both
// exact contracts have current operator declarations. Group exposure is unchanged.
// A strategy of one option leg (a call written against shares) is a name for
// the position, not a unit: its call stays a contract of its own here.
func StrategyScope(pos *rpc.PositionsResult, intents map[int]policyfiles.DirectionalIntent, now time.Time) (map[int]bool, map[string]bool) {
	legs := make(map[int]bool)
	ambiguous := make(map[string]bool)
	if pos == nil {
		return legs, ambiguous
	}
	memberships := make(map[int]int)
	for _, strategy := range pos.Strategies {
		if len(strategy.Legs) < 2 && strategy.Stock != nil {
			continue
		}
		for _, leg := range strategy.Legs {
			memberships[leg.Contract.ConID]++
		}
	}
	for _, strategy := range pos.Strategies {
		if len(strategy.Legs) < 2 && strategy.Stock != nil {
			continue
		}
		independent := independentInferredPair(strategy, intents, now)
		for _, leg := range strategy.Legs {
			if memberships[leg.Contract.ConID] != 1 {
				independent = false
			}
		}
		if independent {
			continue
		}
		for _, leg := range strategy.Legs {
			if leg.Contract.ConID > 0 {
				legs[leg.Contract.ConID] = true
			}
		}
	}
	for _, issue := range pos.StrategyIssues {
		if underlying := strings.ToUpper(strings.TrimSpace(issue.Underlying)); underlying != "" {
			ambiguous[underlying] = true
		}
	}
	return legs, ambiguous
}

func independentInferredPair(strategy rpc.PositionStrategy, intents map[int]policyfiles.DirectionalIntent, now time.Time) bool {
	if strategy.Source != rpc.PositionStrategySourceInferred || strategy.Status != rpc.PositionStrategyStatusCurrent ||
		strategy.GuaranteedCombo || len(strategy.Legs) != 2 {
		return false
	}
	first := 0
	for _, leg := range strategy.Legs {
		id := leg.Contract.ConID
		intent, ok := intents[id]
		if id <= 0 || id == first || !ok || intent.ConID != id || !intent.IndependentExit ||
			intent.ApprovedAt.IsZero() || now.Before(intent.ApprovedAt) || !now.Before(intent.ExpiresAt) ||
			leg.Quantity <= 0 || math.IsNaN(leg.Quantity) || math.IsInf(leg.Quantity, 0) ||
			math.Abs(leg.Quantity-math.Round(leg.Quantity)) > 1e-9 {
			return false
		}
		first = id
	}
	return true
}

func rowDTE(row rpc.PositionView, now time.Time) int {
	if dte, ok := proposalrow.OptionDTE(row.Expiry, now); ok {
		return dte
	}
	return -1
}

func intentState(cfg policyfiles.TrailOption, conID int, now time.Time) string {
	for _, intent := range cfg.DirectionalIntents {
		if intent.ConID == conID && conID > 0 && !now.Before(intent.ApprovedAt) && now.Before(intent.ExpiresAt) {
			return "directional"
		}
	}
	return "unconfirmed"
}

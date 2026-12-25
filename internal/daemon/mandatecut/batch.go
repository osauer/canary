// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatecut

import (
	"cmp"
	"slices"

	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
)

// TargetFactor sizes the batch to this share of the loss room, so the next
// verdict reads within rather than over by a hair.
const TargetFactor = 0.95

// reductionExpirySessions is how close to expiry an in-the-money long option is judged
// by its exercise.
const reductionExpirySessions = 3

// reductionMaxCuts bounds the sizing loop.
const reductionMaxCuts = 64

// Cut is one leg of the batch: the evaluator leg, the position row
// the order reduces, and the cut in whole units (contracts or shares).
type Cut struct {
	ID   string
	Leg  mandate.Leg
	Row  rpc.PositionView
	Full int // the whole units held, the most the cut may reach
	Step int // the lot the cut moves in: 1 contract, or 1, 10 or 100 shares
	// Units is the cut; Rank its place in the batch (1 = first); Phase why;
	// Sleeve the allocation the leg is placed in.
	Units  int
	Rank   int
	Phase  string
	Sleeve string
	// Loss is the leg's part of the loss measure on the verdict and LossCut
	// what the cut takes off it in its place in the batch; Contribution the
	// leg's Euler share of the variance and RiskCut the volatility the cut
	// removes; GapLoss and GapCap a gap row's figures; Sessions an expiry
	// row's sessions to expiry.
	Loss   float64
	Value  float64
	relief float64
	// Paid is a bought option's premium at risk as the Rulebook counts the
	// line, the higher of the price paid and its value: the cut order's
	// measure of what the line has cost against what it is worth. Zero for
	// shares, and for an option whose figure cannot be read, which then ranks
	// on its loss.
	Paid         float64
	LossCut      float64
	Contribution float64
	GapLoss      *float64
	GapCap       *float64
	Sessions     *int
	RiskCut      float64
	// PrevUnits and PrevQty are the last generation's cut and order on this
	// line, when its position has not moved since.
	PrevUnits int
	PrevQty   int
}

// Batch is the sized batch: the loss measure before and after it,
// the loss room (budget) and the target it sizes to, and the volatility
// before and after it, reported beside.
type Batch struct {
	Cuts       []*Cut
	LossBefore float64
	LossAfter  float64
	RiskBefore float64
	RiskAfter  float64
	Budget     float64
	Target     float64
	Reached    bool
	LeftOut    []string
}

// WithoutShortHedges is the book the cuts are sized on: its held short index
// futures taken out, and no protection counted as outgrown. Both are in the
// verdict's measure and neither is the reduction's to sell, so sizing on them
// would sell calls to offset a hedge, which leaves the hedge larger still
// against what remains.
func WithoutShortHedges(book mandate.Input) mandate.Input {
	book.Legs = slices.DeleteFunc(slices.Clone(book.Legs), func(l mandate.Leg) bool { return mandate.IsIndexFuture(l) && l.Quantity < 0 })
	for i := range book.Legs {
		book.Legs[i].ProtectionExcess = 0
	}
	return book
}

// HedgeExcess is how many of the held contracts are past neutral, and
// the book's loss in the fall as held: a contract goes while the book without
// it is still even or ahead in the fall, so the hedge rests less than one
// contract past neutral and a small move does not trade it, or while the
// hedge makes the rise lose more than the book would without any of it. Both
// are the sale's own rule read from the other side, so a sale to neutral is
// never bought back by the next pass. An unmeasured book buys nothing.
func HedgeExcess(book mandate.Input, leg mandate.Leg, held int) (int, float64) {
	eval := func(bought int) *mandate.Stresses {
		leg.Quantity = float64(bought)
		return mandate.Evaluate(mandatebook.WithLegs(book, []mandate.Leg{leg})).Stresses
	}
	now, none := eval(0), eval(held)
	if now == nil || none == nil {
		return 0, 0
	}
	riseRoom := max(0, none.IndexRiseLossBase)
	excess, at := 0, now
	for excess < held {
		next := eval(excess + 1)
		if next == nil {
			return 0, 0
		}
		if next.IndexLossBase > mandatebook.Epsilon && at.IndexRiseLossBase <= riseRoom+mandatebook.Epsilon {
			break
		}
		excess, at = excess+1, next
	}
	return excess, now.IndexLossBase
}

// StandingRows keeps the standing batch's rows, in rank order.
func StandingRows(previous []rpc.TradeProposal) []rpc.TradeProposal {
	var out []rpc.TradeProposal
	for _, p := range previous {
		if p.Bucket == rpc.TradeProposalBucketMandateReduction && p.Mandate != nil && p.Contract.ConID > 0 && p.Quantity > 0 {
			out = append(out, p)
		}
	}
	slices.SortStableFunc(out, func(a, b rpc.TradeProposal) int { return cmp.Compare(a.Mandate.Rank, b.Mandate.Rank) })
	return out
}

// ShareLot is the lot a stock cut moves in: a tenth of the line at
// most, in round numbers, so a cut is a whole number of shares a trader
// would type and small moves in the risk do not re-size it.
func ShareLot(shares int) int {
	switch {
	case shares >= 1000:
		return 100
	case shares >= 100:
		return 10
	default:
		return 1
	}
}

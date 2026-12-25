// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisionreview

import (
	"math"
	"sort"

	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/rpc"
)

// rpcEdgeOptionReview projects one page of each option list. Counts and
// known totals always describe every row; offset and limit pick rows from
// one canonical order, so pages of any size walk each list without a gap or
// a repeat.
func rpcEdgeOptionReview(in edgecore.OptionReview, offset, limit int) rpc.EdgeOptionReview {
	out := rpc.EdgeOptionReview{
		Cycles:    rpcEdgeOptionCycles(in.Cycles, offset, limit),
		Decisions: rpcEdgeOptionDecisions(in.Decisions),
		Coverage: rpc.EdgeOptionCoverage{
			ExecutionEpisodes: in.Coverage.ExecutionEpisodes, OpeningEpisodes: in.Coverage.OpeningEpisodes,
			OpeningOnlyZeroEpisodes: in.Coverage.OpeningOnlyZeroEpisodes, ClosingEpisodes: in.Coverage.ClosingEpisodes,
			MixedEpisodes: in.Coverage.MixedEpisodes, UnknownEpisodes: in.Coverage.UnknownEpisodes, EventEpisodes: in.Coverage.EventEpisodes,
		},
		Realized: rpc.EdgeOptionRealizedReview{
			KnownPNLBase: cloneAmount(in.Realized.KnownPNLBase), PositiveCount: in.Realized.PositiveCount, NegativeCount: in.Realized.NegativeCount,
			FlatCount: in.Realized.FlatCount, CompleteCount: in.Realized.CompleteCount, PartialCount: in.Realized.PartialCount,
			UnavailableCount: in.Realized.UnavailableCount, TotalCount: len(in.Realized.Episodes), Episodes: []rpc.EdgeOptionEpisodeSummary{},
		},
		Open: rpc.EdgeOptionOpenReview{
			SnapshotDate: in.Open.SnapshotDate, KnownPNLBase: cloneAmount(in.Open.KnownPNLBase), PositiveCount: in.Open.PositiveCount,
			NegativeCount: in.Open.NegativeCount, FlatCount: in.Open.FlatCount, CompleteCount: in.Open.CompleteCount,
			UnavailableCount: in.Open.UnavailableCount, TotalCount: len(in.Open.Positions), Positions: []rpc.EdgeOptionOpenPositionSummary{},
		},
	}
	episodes, next := edgeOptionPage(orderEdgeOptionEpisodes(in.Realized.Episodes), offset, limit)
	for _, episode := range episodes {
		out.Realized.Episodes = append(out.Realized.Episodes, rpcEdgeOptionEpisodeSummary(episode))
	}
	out.Realized.Offset, out.Realized.NextOffset = offset, next
	out.Realized.Truncated = out.Realized.TotalCount > len(out.Realized.Episodes)
	positions, next := edgeOptionPage(orderEdgeOptionOpenPositions(in.Open.Positions), offset, limit)
	for _, position := range positions {
		out.Open.Positions = append(out.Open.Positions, rpcEdgeOptionOpenSummary(position))
	}
	out.Open.Offset, out.Open.NextOffset = offset, next
	out.Open.Truncated = out.Open.TotalCount > len(out.Open.Positions)
	return out
}

// edgeOptionPage returns rows [offset, offset+limit) of an ordered list and
// the offset of the next page, nil when no row remains.
func edgeOptionPage[T any](ordered []T, offset, limit int) ([]T, *int) {
	start := min(max(offset, 0), len(ordered))
	end := min(len(ordered), start+limit)
	if end < len(ordered) {
		return ordered[start:end], &end
	}
	return ordered[start:end], nil
}

// orderEdgeOptionEpisodes is the canonical realized order: episodes with a
// numeric P/L ranked as the default page shows them, then the rest, which
// are counted but never magnitude-ranked, in their dated order.
func orderEdgeOptionEpisodes(in []edgecore.OptionEpisode) []edgecore.OptionEpisode {
	out := rankEdgeOptionEpisodes(in, rpc.MaxEdgeOptionResults)
	for _, episode := range in {
		if episode.RealizedPNLBase == nil {
			out = append(out, episode)
		}
	}
	return out
}

func orderEdgeOptionOpenPositions(in []edgecore.OptionOpenPosition) []edgecore.OptionOpenPosition {
	out := rankEdgeOptionOpenPositions(in, rpc.MaxEdgeOptionResults)
	for _, position := range in {
		if position.OpenPNLBase == nil {
			out = append(out, position)
		}
	}
	return out
}

func rankEdgeOptionEpisodes(in []edgecore.OptionEpisode, seat int) []edgecore.OptionEpisode {
	candidates := make([]edgecore.OptionEpisode, 0, len(in))
	for _, episode := range in {
		if episode.RealizedPNLBase != nil {
			candidates = append(candidates, episode)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		left, right := math.Abs(*candidates[i].RealizedPNLBase), math.Abs(*candidates[j].RealizedPNLBase)
		if math.Abs(left-right) > 1e-12 {
			return left > right
		}
		return candidates[i].ID < candidates[j].ID
	})
	return seatEdgeOptionSigns(candidates, seat, func(row edgecore.OptionEpisode) float64 { return *row.RealizedPNLBase })
}

func rankEdgeOptionOpenPositions(in []edgecore.OptionOpenPosition, seat int) []edgecore.OptionOpenPosition {
	candidates := make([]edgecore.OptionOpenPosition, 0, len(in))
	for _, position := range in {
		if position.OpenPNLBase != nil {
			candidates = append(candidates, position)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		left, right := math.Abs(*candidates[i].OpenPNLBase), math.Abs(*candidates[j].OpenPNLBase)
		if math.Abs(left-right) > 1e-12 {
			return left > right
		}
		return candidates[i].ID < candidates[j].ID
	})
	return seatEdgeOptionSigns(candidates, seat, func(row edgecore.OptionOpenPosition) float64 { return *row.OpenPNLBase })
}

// seatEdgeOptionSigns returns every row of a magnitude-sorted list, with a
// gain and a loss inside the first seat rows when both exist: the first row
// of a missing sign moves into the last seat and the rows it passes shift
// down one place, so the order stays a permutation and paging stays whole.
func seatEdgeOptionSigns[T any](sorted []T, seat int, value func(T) float64) []T {
	out := append([]T{}, sorted...)
	if seat <= 0 || len(out) <= seat {
		return out
	}
	hasPositive, hasNegative := false, false
	for _, row := range out[:seat] {
		hasPositive = hasPositive || value(row) > 0
		hasNegative = hasNegative || value(row) < 0
	}
	if hasPositive && hasNegative {
		return out
	}
	for j := seat; j < len(out); j++ {
		if row := out[j]; !hasPositive && value(row) > 0 || !hasNegative && value(row) < 0 {
			copy(out[seat:j+1], out[seat-1:j])
			out[seat-1] = row
			break
		}
	}
	sort.SliceStable(out[:seat], func(i, j int) bool { return math.Abs(value(out[i])) > math.Abs(value(out[j])) })
	return out
}

func rpcEdgeOptionEpisodeSummary(in edgecore.OptionEpisode) rpc.EdgeOptionEpisodeSummary {
	out := rpc.EdgeOptionEpisodeSummary{
		ID: in.ID, Grouping: in.Grouping, Lifecycle: in.Lifecycle, EventType: in.EventType, Underlying: in.Underlying,
		ActivityFrom: in.ActivityFrom, ActivityTo: in.ActivityTo, RealizedPNLBase: cloneAmount(in.RealizedPNLBase), PNLStatus: in.PNLStatus,
		MissingEvidence: append([]string(nil), in.MissingEvidence...), Legs: []rpc.EdgeOptionLegIdentity{},
	}
	for _, leg := range in.Legs {
		out.Legs = append(out.Legs, rpc.EdgeOptionLegIdentity{Symbol: leg.Symbol, Underlying: leg.Underlying, Expiry: leg.Expiry, Strike: cloneAmount(leg.Strike), PutCall: leg.PutCall})
	}
	return out
}

func rpcEdgeOptionOpenSummary(in edgecore.OptionOpenPosition) rpc.EdgeOptionOpenPositionSummary {
	return rpc.EdgeOptionOpenPositionSummary{
		ID: in.ID, Symbol: in.Symbol, Underlying: in.Underlying, SnapshotDate: in.SnapshotDate, Expiry: in.Expiry,
		Strike: cloneAmount(in.Strike), PutCall: in.PutCall, OpenPNLBase: cloneAmount(in.OpenPNLBase), PNLStatus: in.PNLStatus,
		MissingEvidence: append([]string(nil), in.MissingEvidence...),
	}
}

// EdgeOptionDetail is the full detail of the option episode or open position id,
// nil when the review has none.
func EdgeOptionDetail(in edgecore.OptionReview, id string) *rpc.EdgeOptionDetail {
	for _, episode := range in.Realized.Episodes {
		if episode.ID != id {
			continue
		}
		detail := rpcEdgeOptionEpisodeDetail(episode)
		return &rpc.EdgeOptionDetail{ID: id, Kind: "realized_episode", Episode: &detail}
	}
	for _, position := range in.Open.Positions {
		if position.ID != id {
			continue
		}
		detail := rpcEdgeOptionOpenDetail(position)
		return &rpc.EdgeOptionDetail{ID: id, Kind: "open_position", OpenPosition: &detail}
	}
	return nil
}

func rpcEdgeOptionEpisodeDetail(in edgecore.OptionEpisode) rpc.EdgeOptionEpisodeDetail {
	out := rpc.EdgeOptionEpisodeDetail{
		ID: in.ID, Grouping: in.Grouping, Lifecycle: in.Lifecycle, EventType: in.EventType, Underlying: in.Underlying,
		ActivityFrom: in.ActivityFrom, ActivityTo: in.ActivityTo, RealizedPNLBase: cloneAmount(in.RealizedPNLBase), PNLStatus: in.PNLStatus,
		MissingEvidence: append([]string(nil), in.MissingEvidence...), Legs: []rpc.EdgeOptionEpisodeLeg{},
	}
	for _, leg := range in.Legs {
		out.Legs = append(out.Legs, rpc.EdgeOptionEpisodeLeg{
			ID: leg.ID, Symbol: leg.Symbol, Underlying: leg.Underlying, Expiry: leg.Expiry, Strike: cloneAmount(leg.Strike), PutCall: leg.PutCall,
			Multiplier: cloneAmount(leg.Multiplier), Side: leg.Side, OpenClose: leg.OpenClose, Quantity: cloneAmount(leg.Quantity), ExecutionPrice: cloneAmount(leg.ExecutionPrice),
			Currency: leg.Currency, RealizedPNLBase: cloneAmount(leg.RealizedPNLBase), DirectCostsBase: cloneAmount(leg.DirectCostsBase), MissingEvidence: append([]string(nil), leg.MissingEvidence...),
		})
	}
	return out
}

func rpcEdgeOptionOpenDetail(in edgecore.OptionOpenPosition) rpc.EdgeOptionOpenPositionDetail {
	return rpc.EdgeOptionOpenPositionDetail{
		EdgeOptionOpenPositionSummary: rpcEdgeOptionOpenSummary(in), Multiplier: cloneAmount(in.Multiplier), Side: in.Side,
		Quantity: cloneAmount(in.Quantity), MarkPrice: cloneAmount(in.MarkPrice), CostBasisMoney: cloneAmount(in.CostBasisMoney), Currency: in.Currency,
	}
}

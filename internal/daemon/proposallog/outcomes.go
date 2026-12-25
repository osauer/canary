// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposallog

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	MarkVersion = 1

	MarkSubmitted = "submitted"
	MarkFilled    = "filled"
	markMarked    = "marked"
)

type Mark struct {
	Version            int                                 `json:"version"`
	At                 time.Time                           `json:"at"`
	MarkDate           string                              `json:"mark_date"`
	State              string                              `json:"state"`
	ProposalKey        string                              `json:"proposal_key,omitempty"`
	Revision           string                              `json:"revision,omitempty"`
	Bucket             string                              `json:"bucket,omitempty"`
	Symbol             string                              `json:"symbol,omitempty"`
	SecType            string                              `json:"sec_type,omitempty"`
	Action             string                              `json:"action,omitempty"`
	Quantity           float64                             `json:"quantity,omitempty"`
	OrderRef           string                              `json:"order_ref,omitempty"`
	PreviewTokenID     string                              `json:"preview_token_id,omitempty"`
	ExecID             string                              `json:"exec_id,omitempty"`
	PolicyID           string                              `json:"policy_id,omitempty"`
	PolicyVersion      int                                 `json:"policy_version,omitempty"`
	PolicyFingerprint  rpc.Fingerprint                     `json:"policy_fingerprint,omitzero"`
	SourceFingerprints rpc.TradeProposalSourceFingerprints `json:"source_fingerprints,omitzero"`
	BaselinePrice      float64                             `json:"baseline_price,omitempty"`
	MarkPrice          float64                             `json:"mark_price,omitempty"`
	AvgFillPrice       float64                             `json:"avg_fill_price,omitempty"`
	ExecutionPnL       float64                             `json:"execution_pnl,omitempty"`
	BenchmarkSymbol    string                              `json:"benchmark_symbol,omitempty"`
	Message            string                              `json:"message,omitempty"`
	// Shadow marks a row generated under a shadow-mode bucket: the mark keeps
	// the baseline for a retrospective, but the row was never offered.
	Shadow bool `json:"shadow,omitempty"`
}

// MarkSubject is a stable per-proposal identity used only for
// distinct-count aggregation. It never reaches any wire contract.
func MarkSubject(mark Mark) string {
	if key := strings.TrimSpace(mark.ProposalKey); key != "" {
		return key
	}
	if ref := strings.TrimSpace(mark.OrderRef); ref != "" {
		return "order:" + ref
	}
	return strings.TrimSpace(mark.PreviewTokenID)
}

func MarkIdentity(mark Mark) string {
	return strings.Join([]string{
		strings.TrimSpace(mark.ProposalKey),
		strings.TrimSpace(mark.MarkDate),
		strings.TrimSpace(mark.State),
		strings.TrimSpace(mark.OrderRef),
		strings.TrimSpace(mark.PreviewTokenID),
		strings.TrimSpace(mark.ExecID),
	}, "|")
}

func SubmittedMark(prop rpc.TradeProposal, preview *rpc.OrderPreviewResult, place *rpc.OrderPlaceResult, at time.Time) Mark {
	var orderRef, tokenID string
	var baseline float64
	var qty float64
	if preview != nil {
		orderRef = preview.Draft.OrderRef
		tokenID = preview.PreviewTokenID
		baseline = preview.Draft.LimitPrice
		qty = float64(preview.Draft.Quantity)
	}
	if place != nil {
		if place.OrderRef != "" {
			orderRef = place.OrderRef
		}
		if place.PreviewTokenID != "" {
			tokenID = place.PreviewTokenID
		}
		if qty == 0 {
			qty = float64(place.Draft.Quantity)
		}
	}
	return Mark{
		At:                 at,
		MarkDate:           at.Format(time.DateOnly),
		State:              MarkSubmitted,
		ProposalKey:        prop.Key,
		Revision:           prop.Revision,
		Bucket:             prop.Bucket,
		Symbol:             prop.Symbol,
		SecType:            prop.SecType,
		Action:             prop.Action,
		Quantity:           qty,
		OrderRef:           orderRef,
		PreviewTokenID:     tokenID,
		PolicyID:           prop.PolicyID,
		PolicyVersion:      prop.PolicyVersion,
		PolicyFingerprint:  prop.PolicyFingerprint,
		SourceFingerprints: prop.SourceFingerprints,
		BaselinePrice:      baseline,
		BenchmarkSymbol:    "SPY",
		Message:            "proposal submitted; daily shadow-hold marks will be recorded",
	}
}

func DailyMark(prop rpc.TradeProposal, at time.Time) Mark {
	markPrice := 0.0
	if prop.LimitPrice != nil {
		markPrice = *prop.LimitPrice
	}
	return Mark{
		At:                 at,
		MarkDate:           at.Format(time.DateOnly),
		State:              markMarked,
		ProposalKey:        prop.Key,
		Revision:           prop.Revision,
		Bucket:             prop.Bucket,
		Symbol:             prop.Symbol,
		SecType:            prop.SecType,
		Action:             prop.Action,
		Quantity:           float64(prop.Quantity),
		PolicyID:           prop.PolicyID,
		PolicyVersion:      prop.PolicyVersion,
		PolicyFingerprint:  prop.PolicyFingerprint,
		SourceFingerprints: prop.SourceFingerprints,
		BaselinePrice:      markPrice,
		MarkPrice:          markPrice,
		BenchmarkSymbol:    "SPY",
		Shadow:             prop.Shadow,
		Message:            "daily shadow-hold proposal mark",
	}
}

func FilledMark(ev orderbook.OrderJournalEvent, submitted Event, at time.Time) Mark {
	qty := ev.Filled
	if qty == 0 {
		qty = ev.Quantity
	}
	executionPnL := 0.0
	if ev.AvgFillPrice > 0 && ev.LimitPrice > 0 && qty != 0 {
		switch strings.ToUpper(ev.Action) {
		case rpc.OrderActionSell:
			executionPnL = (ev.AvgFillPrice - ev.LimitPrice) * qty * float64(max(ev.Multiplier, 1))
		case rpc.OrderActionBuy:
			executionPnL = (ev.LimitPrice - ev.AvgFillPrice) * qty * float64(max(ev.Multiplier, 1))
		}
	}
	return Mark{
		At:                 at,
		MarkDate:           at.Format(time.DateOnly),
		State:              MarkFilled,
		ProposalKey:        submitted.Key,
		Revision:           submitted.Revision,
		Bucket:             submitted.Bucket,
		Symbol:             ev.Symbol,
		SecType:            ev.SecType,
		Action:             ev.Action,
		Quantity:           qty,
		OrderRef:           ev.OrderRef,
		PreviewTokenID:     ev.PreviewTokenID,
		ExecID:             ev.ExecID,
		PolicyID:           submitted.PolicyID,
		PolicyVersion:      submitted.PolicyVersion,
		PolicyFingerprint:  submitted.PolicyFingerprint,
		SourceFingerprints: submitted.SourceFingerprints,
		BaselinePrice:      ev.LimitPrice,
		AvgFillPrice:       ev.AvgFillPrice,
		ExecutionPnL:       executionPnL,
		BenchmarkSymbol:    "SPY",
		Message:            "proposal order fill observed from order journal lifecycle",
	}
}

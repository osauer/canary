// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

const pageBytes = 30 * 1024

func finalize(rows []rpc.DataSourceHealth, scope string, now time.Time, p rpc.DataHealthParams) (rpc.DataHealthResult, error) {
	if p.Offset < 0 || p.Limit < 0 || p.Limit > 64 {
		return rpc.DataHealthResult{}, &rpc.BadRequest{Message: "health page requires offset >= 0 and limit <= 64"}
	}
	limit := p.Limit
	if limit == 0 {
		limit = 24
	}
	slices.SortFunc(rows, func(a, b rpc.DataSourceHealth) int {
		if kindOrder(a.Kind) != kindOrder(b.Kind) {
			return kindOrder(a.Kind) - kindOrder(b.Kind)
		}
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		return strings.Compare(a.ID, b.ID)
	})
	byID := make(map[string]rpc.DataSourceHealth, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	problems := map[string]bool{}
	summary := rpc.DataHealthSummary{State: "current", Total: len(rows)}
	for i := range rows {
		r := &rows[i]
		if !r.Required {
			continue
		}
		summary.Required++
		switch r.State {
		case "current", "not_due":
			summary.Current++
		case "limited":
			summary.Limited++
		case "unavailable":
			summary.Unavailable++
		default:
			summary.Unverified++
		}
		if expectedDelay(*r) {
			summary.ExpectedDelays++
			continue
		}
		// Inherited causes are supplied by the producer. Suppress a derived
		// row only when those leaf observations really exist in this report.
		inherited := len(r.DerivedFrom) > 0
		for _, id := range r.DerivedFrom {
			if leaf, ok := byID[id]; !ok || len(leaf.ProblemIDs) == 0 {
				inherited = false
			}
		}
		if inherited {
			continue
		}
		for _, id := range r.ProblemIDs {
			problems[id] = true
		}
	}
	summary.Problems = len(problems)
	if scope != "current" {
		summary.State = "unknown"
	}
	if summary.Unverified > 0 {
		summary.State = "unknown"
	}
	if summary.Limited > 0 {
		summary.State = "limited"
	}
	if summary.Unavailable > 0 {
		summary.State = "unavailable"
	}
	summary.Label = summaryLabel(summary)
	raw, _ := json.Marshal(struct {
		Scope string
		Rows  []rpc.DataSourceHealth
	}{scope, rows})
	hash := sha256.Sum256(raw)
	revision := hex.EncodeToString(hash[:12])
	if p.Revision != "" && p.Revision != revision {
		return rpc.DataHealthResult{}, &rpc.BadRequest{Message: "health report changed; restart pagination"}
	}
	if p.Offset > len(rows) {
		return rpc.DataHealthResult{}, &rpc.BadRequest{Message: "health offset exceeds report"}
	}
	end := min(len(rows), p.Offset+limit)
	result := rpc.DataHealthResult{SchemaVersion: rpc.DataHealthSchemaVersion, Revision: revision, AsOf: now, ValidUntil: now.Add(ObservationValidity), ScopeState: scope, Summary: summary, Sources: slices.Clone(rows[p.Offset:end]), Offset: p.Offset, Complete: end == len(rows)}
	ranked := slices.Clone(rows)
	slices.SortStableFunc(ranked, func(a, b rpc.DataSourceHealth) int {
		return stateOrder(a.State) - stateOrder(b.State)
	})
	seenConcerns := map[string]bool{}
	for _, row := range ranked {
		if !row.Required || row.State == "current" || row.State == "not_due" || expectedDelay(row) {
			continue
		}
		cause := row.ID
		if len(row.ProblemIDs) > 0 {
			cause = row.ProblemIDs[0]
		}
		if seenConcerns[cause] {
			continue
		}
		seenConcerns[cause] = true
		result.Concerns = append(result.Concerns, rpc.DataHealthConcern{SourceID: row.ID, State: row.State, Label: row.Name + ": " + row.Receiving})
		if len(result.Concerns) == 8 {
			break
		}
	}
	if result.Sources == nil {
		result.Sources = []rpc.DataSourceHealth{}
	}
	if end < len(rows) {
		result.NextOffset = &end
	}
	return fitPage(result)
}

// expectedDelay reports a limited row that its producer holds out
// of current only for an expected cause. Its state stays limited; the summary
// counts it as an expected delay, never as a source concern or a ranked
// concern.
func expectedDelay(row rpc.DataSourceHealth) bool {
	return row.State == "limited" && rpc.DataHealthCauseExpected(row.Cause)
}

// summaryLabel keeps expected delays apart from source concerns.
func summaryLabel(s rpc.DataHealthSummary) string {
	if s.Problems == 0 && s.ExpectedDelays == 0 && s.Unverified == 0 {
		return "Required sources are available"
	}
	return fmt.Sprintf("%d source %s · %d expected %s · %d unknown coverage", s.Problems, wording.Plural(s.Problems, "concern", "concerns"), s.ExpectedDelays, wording.Plural(s.ExpectedDelays, "delay", "delays"), s.Unverified)
}

// Bound the actual JSON envelope, including concern labels and histories.
// Shrinking a page advances by the rows emitted; a single oversize source is
// an explicit error, never a silently incomplete source catalogue.
func fitPage(result rpc.DataHealthResult) (rpc.DataHealthResult, error) {
	raw, err := json.Marshal(result)
	if err != nil {
		return rpc.DataHealthResult{}, err
	}
	if len(raw) <= pageBytes {
		return result, nil
	}
	// All shortened pages have the same envelope shape; their encoded size
	// grows with each added source. Find the largest fitting prefix without
	// encoding each one-row decrement of a history-heavy catalogue.
	low, high, best := 1, len(result.Sources)-1, 0
	for low <= high {
		count := low + (high-low)/2
		candidate := result
		candidate.Sources = result.Sources[:count]
		next := result.Offset + count
		candidate.NextOffset, candidate.Complete = &next, false
		raw, err := json.Marshal(candidate)
		if err != nil {
			return rpc.DataHealthResult{}, err
		}
		if len(raw) <= pageBytes {
			best, low = count, count+1
		} else {
			high = count - 1
		}
	}
	if best == 0 {
		return rpc.DataHealthResult{}, &rpc.BadRequest{Message: "source health exceeds page budget"}
	}
	result.Sources = result.Sources[:best]
	next := result.Offset + best
	result.NextOffset, result.Complete = &next, false
	return result, nil
}

func kindOrder(kind string) int {
	switch kind {
	case "connection":
		return 0
	case "scope":
		return 1
	case "account_data":
		return 2
	case "market_feed":
		return 3
	case "history":
		return 4
	case "analytics_input":
		return 5
	case "market_events":
		return 6
	case "calendar":
		return 7
	case "public_source":
		return 8
	case "reporting":
		return 9
	default:
		return 10
	}
}
func stateOrder(state string) int {
	switch state {
	case "unavailable":
		return 0
	case "limited":
		return 1
	case "unknown":
		return 2
	default:
		return 3
	}
}

// Report serves one page. It builds a report when the last one is older than
// five seconds, and collect lists the rows it is built from.
//
// Pages are immutable for their short retention window. Concurrent refreshes
// cannot join source rows from different revisions in a consumer's report.
func (state *Ledger) Report(p rpc.DataHealthParams, now time.Time, collect func() ([]rpc.DataSourceHealth, string)) (rpc.DataHealthResult, error) {
	state.mu.Lock()
	var full rpc.DataHealthResult
	if p.Revision != "" {
		full = state.reports[p.Revision]
		if now.Sub(full.AsOf) > 2*time.Minute {
			delete(state.reports, p.Revision)
			full = rpc.DataHealthResult{}
		}
	} else if now.Sub(state.latest.AsOf) < 5*time.Second {
		full = state.latest
	}
	state.mu.Unlock()
	if full.Revision == "" {
		if p.Revision != "" {
			return rpc.DataHealthResult{}, &rpc.BadRequest{Message: "health revision expired; restart pagination"}
		}
		rows, scope := collect()
		var err error
		full, err = finalize(rows, scope, now, rpc.DataHealthParams{})
		if err != nil {
			return full, err
		}
		full.Sources, full.Offset, full.NextOffset, full.Complete = rows, 0, nil, true
		state.mu.Lock()
		if state.reports == nil {
			state.reports = map[string]rpc.DataHealthResult{}
		}
		for id, r := range state.reports {
			if now.Sub(r.AsOf) > 2*time.Minute {
				delete(state.reports, id)
			}
		}
		// A burst of readers cannot retain an unbounded number of snapshots.
		if len(state.reports) >= 32 {
			oldestID := ""
			for id, r := range state.reports {
				if oldestID == "" || r.AsOf.Before(state.reports[oldestID].AsOf) {
					oldestID = id
				}
			}
			delete(state.reports, oldestID)
		}
		check := state.checkResult
		if !check.StartedAt.IsZero() {
			full.Check = &check
		}
		state.reports[full.Revision], state.latest = full, full
		state.mu.Unlock()
	}
	// The retained report is immutable and already sorted, summarized and
	// fingerprinted. Paginate that revision without rebuilding its catalogue.
	if p.Offset < 0 || p.Offset > len(full.Sources) || p.Limit < 0 || p.Limit > 64 {
		return rpc.DataHealthResult{}, &rpc.BadRequest{Message: "health page requires a valid offset and limit <= 64"}
	}
	limit := p.Limit
	if limit == 0 {
		limit = 24
	}
	end := min(len(full.Sources), p.Offset+limit)
	page := full
	page.Sources = slices.Clone(full.Sources[p.Offset:end])
	if page.Sources == nil {
		page.Sources = []rpc.DataSourceHealth{}
	}
	page.Concerns = slices.Clone(full.Concerns)
	page.Offset, page.NextOffset, page.Complete = p.Offset, nil, end == len(full.Sources)
	if !page.Complete {
		page.NextOffset = &end
	}
	return fitPage(page)
}

func Verdict(h *rpc.HealthResult) rpc.HealthVerdict {
	if h.GatewayPhase == rpc.GatewayPhaseConnecting || h.GatewayPhase == rpc.GatewayPhaseAPINotReady {
		return rpc.HealthVerdict{State: "STARTING", Reason: "Broker API handshake is incomplete"}
	}
	if h.GatewayPhase == rpc.GatewayPhasePortRejecting {
		return rpc.HealthVerdict{State: "OFFLINE", Reason: "Broker API port accepts connections and drops them before the handshake"}
	}
	if !h.Connected || h.GatewayPhase == rpc.GatewayPhaseBackendLinkDown {
		return rpc.HealthVerdict{State: "OFFLINE", Reason: "Broker data connection unavailable"}
	}
	if len(h.DataFarms) > 0 {
		return rpc.HealthVerdict{State: "ATTENTION", Reason: "Broker data farm issue"}
	}
	for _, sub := range h.Subsystems {
		if sub.Status == "unavailable" || sub.Status == "error" || sub.Status == "degraded" {
			return rpc.HealthVerdict{State: "ATTENTION", Reason: sub.Name + " requires attention"}
		}
	}
	if h.GatewayTLS != h.NegotiatedTLS {
		return rpc.HealthVerdict{State: "ATTENTION", Reason: "Broker TLS differs from the configured connection"}
	}
	if h.Members.Source != "" && h.Members.RefreshState != "" && h.Members.RefreshState != "healthy" {
		return rpc.HealthVerdict{State: "ATTENTION", Reason: "S&P 500 membership refresh requires attention"}
	}
	if h.Trading.Mode != "" && h.Trading.Mode != config.TradingModeDisabled && h.Trading.Blocked {
		return rpc.HealthVerdict{State: "ATTENTION", Reason: "Trading is blocked by the existing local gates"}
	}
	if h.DataHealth == nil {
		return rpc.HealthVerdict{State: "ATTENTION", Reason: "Data health is unverified"}
	}
	if h.DataHealth.Summary.State != "current" && !h.DataHealth.ExpectedDelaysOnly() {
		reason := h.DataHealth.Summary.Label
		if len(h.DataHealth.Concerns) > 0 {
			reason = h.DataHealth.Concerns[0].Label + " · " + reason
		}
		return rpc.HealthVerdict{State: "ATTENTION", Reason: reason}
	}
	return rpc.HealthVerdict{State: "READY", Reason: h.DataHealth.Summary.Label}
}

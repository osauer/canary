// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The verdict is the one word `canary status` ends in. Each defect must reach
// it, and a lost connection must outrank every lesser defect.
func TestAuthoritativeHealthVerdict(t *testing.T) {
	t.Parallel()
	healthy := func(change func(*rpc.HealthResult)) *rpc.HealthResult {
		h := &rpc.HealthResult{
			Connected:    true,
			GatewayPhase: rpc.GatewayPhaseReady,
			DataHealth:   &rpc.DataHealthResult{Summary: rpc.DataHealthSummary{State: "current", Label: "Required sources are available"}},
		}
		change(h)
		return h
	}
	brokenFarm := []rpc.DataFarmHealth{{Name: "usopt", Type: "market", Status: "disconnected"}}
	for _, tc := range []struct {
		name   string
		change func(*rpc.HealthResult)
		want   string
	}{
		{"healthy", func(*rpc.HealthResult) {}, "READY"},
		{"background work is still ready", func(h *rpc.HealthResult) {
			h.BackgroundTasks = []rpc.BackgroundTaskStatus{{Name: "gamma-zero"}}
		}, "READY"},
		{"trading disabled is not a defect", func(h *rpc.HealthResult) {
			h.Trading = rpc.TradingStatus{Mode: config.TradingModeDisabled, Blocked: true}
		}, "READY"},
		{"connecting", func(h *rpc.HealthResult) { h.Connected, h.GatewayPhase = false, rpc.GatewayPhaseConnecting }, "STARTING"},
		{"port rejecting", func(h *rpc.HealthResult) { h.Connected, h.GatewayPhase = false, rpc.GatewayPhasePortRejecting }, "OFFLINE"},
		{"disconnected", func(h *rpc.HealthResult) { h.Connected, h.LastError = false, "dial timeout" }, "OFFLINE"},
		{"backend link down", func(h *rpc.HealthResult) { h.GatewayPhase = rpc.GatewayPhaseBackendLinkDown }, "OFFLINE"},
		{"disconnected outranks a farm issue", func(h *rpc.HealthResult) { h.Connected, h.DataFarms = false, brokenFarm }, "OFFLINE"},
		{"data farm", func(h *rpc.HealthResult) { h.DataFarms = brokenFarm }, "ATTENTION"},
		{"subsystem", func(h *rpc.HealthResult) {
			h.Subsystems = []rpc.SubsystemHealth{{Name: "history", Status: "degraded"}}
		}, "ATTENTION"},
		{"TLS fallback", func(h *rpc.HealthResult) { h.GatewayTLS = true }, "ATTENTION"},
		{"membership refresh", func(h *rpc.HealthResult) { h.Members.Source, h.Members.RefreshState = "embedded", "failed" }, "ATTENTION"},
		{"trading blocked", func(h *rpc.HealthResult) {
			h.Trading = rpc.TradingStatus{Mode: "paper", Blocked: true}
		}, "ATTENTION"},
		{"data health unread", func(h *rpc.HealthResult) { h.DataHealth = nil }, "ATTENTION"},
		{"data health not current", func(h *rpc.HealthResult) { h.DataHealth.Summary.State = "attention" }, "ATTENTION"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := authoritativeHealthVerdict(healthy(tc.change))
			if got.State != tc.want {
				t.Fatalf("verdict = %q (%s), want %q", got.State, got.Reason, tc.want)
			}
			if got.State != "READY" && got.Reason == "" {
				t.Fatalf("verdict %q gives no reason", got.State)
			}
		})
	}
}

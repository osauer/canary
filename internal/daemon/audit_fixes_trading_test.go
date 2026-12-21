// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"path/filepath"
	"testing"

	"github.com/osauer/canary/v4/internal/config"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

func TestBrokerWireGuardReleaseBeforeGuardDoesNotLeakControlLock(t *testing.T) {
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	store, err := newPlatformSettingsStore(filepath.Join(t.TempDir(), "platform-settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv.policies.platformSettings = store
	status := srv.currentTradingStatus()
	_, gen, _, unlock := srv.lockEffectiveTradingControlSnapshot()
	unlock()
	binding := brokerWriteTransactionBinding{
		origin:                   rpc.OrderOriginHumanTTY,
		tradingControlGeneration: gen,
	}
	guard, release := srv.brokerWireGuard(binding, status, false)
	// Simulate caller timeout/cancel running release() before worker invokes guard().
	release()
	if err := guard(); err == nil {
		t.Fatal("guard() succeeded after release(); want refusal")
	}
	// If platformSettings.mu.RLock leaked, TryLock() returns false.
	if !srv.policies.platformSettings.mu.TryLock() {
		t.Fatal("platformSettings.mu is still locked: brokerWireGuard leaked RLock after release")
	}
	srv.policies.platformSettings.mu.Unlock()
}

// Desk's device-confirmed path runs the CLI with no terminal, so its cancel and
// change of a TWS order arrive as agent. The gates and the reviewed terms
// decide, not the origin label.
func TestTWSOrderControlRunsForDeskAgentOrigin(t *testing.T) {
	for _, action := range []string{ibkrlib.TWSOrderControlCancel, ibkrlib.TWSOrderControlModify} {
		t.Run(action, func(t *testing.T) {
			rig := newTWSControlRig(t)
			params := twsControlTestParams("desk-agent-1")
			params.Origin = rpc.OrderOriginAgent
			if action == ibkrlib.TWSOrderControlModify {
				rig.receipt.BrokerStatus = "Submitted"
				params.Replacement = &rpc.OrderTWSControlReplacement{Quantity: 60, LimitPrice: 149.5}
			}
			res, err := rig.srv.twsOrderControl(t.Context(), action, params)
			if err != nil {
				t.Fatalf("twsOrderControl: %v", err)
			}
			if !res.Accepted || res.Origin != rpc.OrderOriginAgent {
				t.Fatalf("agent origin result = %+v, want accepted with the agent origin recorded", res)
			}
			if len(rig.runs) != 1 || rig.runs[0].action != action {
				t.Fatalf("agent origin ran client-0 control %d times, want one %s", len(rig.runs), action)
			}
		})
	}
}

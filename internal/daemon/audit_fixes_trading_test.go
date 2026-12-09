//go:build trading

package daemon

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/osauer/canary/v3/internal/config"
	"github.com/osauer/canary/v3/internal/rpc"
	ibkrlib "github.com/osauer/canary/v3/pkg/ibkr"
)

func TestBrokerWireGuardReleaseBeforeGuardDoesNotLeakControlLock(t *testing.T) {
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	store, err := newPlatformSettingsStore(filepath.Join(t.TempDir(), "platform-settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv.platformSettings = store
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
	if !srv.platformSettings.mu.TryLock() {
		t.Fatal("platformSettings.mu is still locked: brokerWireGuard leaked RLock after release")
	}
	srv.platformSettings.mu.Unlock()
}

func TestTWSOrderControlRefusesAgentOrigin(t *testing.T) {
	rig := newTWSControlRig(t)
	params := twsControlTestParams("agent-1")
	params.Origin = rpc.OrderOriginAgent
	res, err := rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlModify, params)
	if err != nil {
		t.Fatalf("twsOrderControl: %v", err)
	}
	if res.Accepted || res.Outcome != rpc.TWSOrderControlOutcomeRefused {
		t.Fatalf("agent origin result = %+v, want refused", res)
	}
	if len(rig.runs) != 0 {
		t.Fatalf("agent origin ran client-0 control %d times, want 0", len(rig.runs))
	}
}

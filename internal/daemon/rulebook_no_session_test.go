// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Without a broker session every reconnect attempt makes a new connection
// object and epoch. A Rulebook result judged without a broker stays the current
// one through them, is due again only after its minute, and ends with the first
// ready session. A result judged on a session never outlives it.
func TestARulebookResultWithoutASessionOutlastsReconnects(t *testing.T) {
	scope := stateio.BrokerScope{Account: "U_SYNTHETIC", Mode: rpc.AccountModeLive}
	now := time.Date(2026, 8, 12, 2, 0, 0, 0, time.UTC)
	attempt := &ibkrlib.Connector{}
	none := func(epoch uint64) rulebookCacheBinding {
		return rulebookCacheBinding{scope: scope, connectorEpoch: epoch}
	}
	hanging := rulebookCacheBinding{scope: scope, connector: attempt, connectorEpoch: 8}
	ready := rulebookCacheBinding{scope: scope, connector: attempt, connectorEpoch: 9, brokerCaptured: true}
	other := none(7)
	other.scope.Account = "U_OTHER"

	for name, tc := range map[string]struct {
		judged, current rulebookCacheBinding
		want            bool
	}{
		"the next failed attempt":        {none(7), none(13), true},
		"an attempt still in its login":  {none(7), hanging, true},
		"after a login that never ended": {hanging, none(9), true},
		"a session came":                 {none(7), ready, false},
		"the session ended":              {ready, none(10), false},
		"the same session":               {ready, ready, true},
		"another account":                {none(7), other, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Server{}
			fingerprint := rpc.Fingerprint{Version: rpc.RulebookPolicyFingerprintVersion, Key: s.rulebookPolicy().FingerprintKey()}
			s.cacheRulebookResultStable(&rpc.RulesResult{Status: "degraded", PolicyFingerprint: &fingerprint}, tc.judged, now)
			later := now.Add(30 * time.Second)
			if _, ok := s.cachedRulebookResult(tc.current, rulesPreviewTTL, later); ok != tc.want {
				t.Errorf("served %v, want %v", ok, tc.want)
			}
			if waits := s.rulebookNextRefreshDue(tc.current, later).After(later); waits != tc.want {
				t.Errorf("waits for its minute %v, want %v", waits, tc.want)
			}
		})
	}
}

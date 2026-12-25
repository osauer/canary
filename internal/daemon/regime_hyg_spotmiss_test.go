// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The regime's dependency warnings go through the gateway outage owner: the
// RTH spot miss during a backend-link loss, or in the settle after its
// restore, logs at debug; once the link has settled it warns again.
// Dependents of an owned outage log through the owner.
func TestRegimeDependencyWarningJoinsTheOwnedOutage(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load NY location: %v", err)
	}
	rth := time.Date(2026, 8, 11, 15, 0, 0, 0, ny)
	var buf bytes.Buffer
	now := rth
	link := ibkrlib.BackendLinkReport{Down: true, ChangedAt: rth.Add(-5 * time.Second)}
	s := &Server{logger: NewLogger(&buf, "debug"), now: func() time.Time { return now }}
	s.testSeams.backendLink = func() ibkrlib.BackendLinkReport { return link }
	// HYG's line delivers nothing while its daily history is healthy.
	bars := make([]broker.Bar, 0, 60)
	for i := range 60 {
		bars = append(bars, broker.Bar{Time: rth.AddDate(0, 0, i-60), High: 80, Close: 79})
	}
	deps := regimecore.NewReader(silentRegimeReads{bars: bars}, offlineRegimeSources(), s.regimeDependencyWarnf, nil, nil, func() time.Time { return rth })
	read := func() { readSilentRegime(t, deps) }

	read()
	link = ibkrlib.BackendLinkReport{ChangedAt: rth}
	now = rth.Add(ibkrlib.BackendRestoreSettle / 2)
	read()
	if strings.Contains(buf.String(), "level=WARN") {
		t.Fatalf("regime dependency warned inside the owned outage:\n%s", buf.String())
	}
	if got := strings.Count(buf.String(), "Backend link dependency unavailable: regime: HYG spot subscribe delivered no tick"); got != 2 {
		t.Fatalf("debug diagnostics=%d want 2:\n%s", got, buf.String())
	}

	buf.Reset()
	now = rth.Add(2 * ibkrlib.BackendRestoreSettle)
	read()
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "delivered no tick") {
		t.Fatalf("regime dependency warning hidden outside an outage:\n%s", buf.String())
	}
}

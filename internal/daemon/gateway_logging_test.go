// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestGammaGatewayDependencyKeepsStandaloneFailuresVisible(t *testing.T) {
	for _, level := range []string{"warn", "debug"} {
		t.Run(level, func(t *testing.T) {
			var buf bytes.Buffer
			s := &Server{logger: NewLogger(&buf, level)}
			s.gammaConnector("scheduler")
			if strings.Count(buf.String(), "level=WARN") != 1 {
				t.Fatal("standalone gamma failure must warn")
			}
			buf.Reset()
			s.logGatewayUnavailable("synthetic outage")
			for range 60 {
				s.gammaConnector("scheduler")
			}
			if strings.Count(buf.String(), "level=WARN") != 1 {
				t.Fatal("gamma duplicated an open gateway warning")
			}
			if level == "debug" && strings.Count(buf.String(), "Gateway dependency unavailable: gamma") != 60 {
				t.Fatal("debug diagnostics lost")
			}
			s.logGatewayRecovered()
			if !strings.Contains(buf.String(), "61 unavailable observations") {
				t.Fatal("gamma observations missing from incident summary")
			}
			buf.Reset()
			s.gammaConnector("scheduler")
			if strings.Count(buf.String(), "level=WARN") != 1 {
				t.Fatal("gamma failure hidden after gateway recovery")
			}
		})
	}
}

// A TWS-to-IBKR backend-link loss is announced once by the connector; the
// gamma scheduler and history refreshes that fail on it must join that
// outage rather than warn every cycle (once observed: 60 gamma and 65
// history warnings per hour behind one 1100).
func TestGatewayDependencyJoinsBackendLinkOutage(t *testing.T) {
	var buf bytes.Buffer
	s := &Server{logger: NewLogger(&buf, "debug")}
	down := true
	s.testSeams.backendLink = func() ibkrlib.BackendLinkReport { return ibkrlib.BackendLinkReport{Down: down} }
	saved := &storedMarketHistory{}
	saved.Result.End = time.Now()
	for range 60 {
		s.gammaConnector("scheduler")
		s.logMarketHistoryFallback(rpc.MarketHistoryParams{}, saved, ibkrlib.ErrIBKRUnavailable)
	}
	if strings.Contains(buf.String(), "level=WARN") {
		t.Fatalf("dependents warned behind the backend-link outage:\n%s", buf.String())
	}
	if got := strings.Count(buf.String(), "Backend link dependency unavailable"); got != 120 {
		t.Fatalf("debug diagnostics=%d want 120", got)
	}
	// An independent history defect is not a link symptom.
	s.logMarketHistoryFallback(rpc.MarketHistoryParams{}, saved, errors.New("response lacks sessions"))
	if !strings.Contains(buf.String(), "response lacks sessions") {
		t.Fatal("independent defect hidden")
	}
	down = false
	buf.Reset()
	s.gammaConnector("scheduler")
	if strings.Count(buf.String(), "level=WARN") != 1 {
		t.Fatal("standalone gamma failure hidden after the link restored")
	}
}

// The gamma service hands its failures to the daemon's outage owner. A failure
// while the backend link is down is the outage's symptom and stays in debug;
// once the restore has settled a failure is the service's own to warn about.
func TestGammaFailuresJoinTheBackendLinkOutage(t *testing.T) {
	var buf bytes.Buffer
	now := time.Date(2026, 10, 12, 14, 0, 0, 0, time.UTC)
	link := ibkrlib.BackendLinkReport{}
	s := &Server{logger: NewLogger(&buf, "debug"), now: func() time.Time { return now }}
	s.testSeams.backendLink = func() ibkrlib.BackendLinkReport { return link }
	owns := s.gammaDeps().OutageOwns
	if owns("gamma.prewarm failed") {
		t.Fatal("a failure with no outage open was suppressed")
	}
	link = ibkrlib.BackendLinkReport{Down: true, ChangedAt: now}
	if !owns("gamma.prewarm failed") || strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "gamma.prewarm failed") {
		t.Fatalf("a failure inside the outage did not join it at debug:\n%s", buf.String())
	}
	link = ibkrlib.BackendLinkReport{ChangedAt: now}
	now = now.Add(2 * ibkrlib.BackendRestoreSettle)
	if owns("gamma.prewarm failed") {
		t.Fatal("a failure after the settled restore was suppressed")
	}
}

func TestGatewayRetryAndHistoryFanoutShareIncident(t *testing.T) {
	var buf bytes.Buffer
	s := &Server{logger: NewLogger(&buf, "warn")}
	s.logGatewayUnavailable("listener unavailable")
	saved := &storedMarketHistory{}
	saved.Result.End = time.Now()
	for range 100 {
		s.logGatewayUnavailable("handshake failure")
		s.logMarketHistoryFallback(rpc.MarketHistoryParams{}, saved, ibkrlib.ErrIBKRUnavailable)
	}
	if got := strings.Count(buf.String(), "level=WARN"); got != 1 {
		t.Fatalf("warnings=%d: %s", got, buf.String())
	}
	// An independent history defect must not disappear behind the broker outage.
	s.logMarketHistoryFallback(rpc.MarketHistoryParams{}, saved, errors.New("response lacks sessions"))
	if !strings.Contains(buf.String(), "response lacks sessions") {
		t.Fatal("independent defect hidden")
	}
	s.logGatewayRecovered()
	s.logGatewayRecovered()
	if strings.Count(buf.String(), "Gateway connection recovered") != 1 {
		t.Fatal(buf.String())
	}
	s.logGatewayUnavailable("new outage")
	if !strings.Contains(buf.String(), "new outage") {
		t.Fatal("second incident suppressed")
	}
}

func BenchmarkSuppressedGatewayDiagnostic(b *testing.B) {
	s := &Server{logger: NewLogger(io.Discard, "warn"), now: time.Now}
	s.logGatewayUnavailable("synthetic unavailable")
	b.ReportAllocs()
	for b.Loop() {
		s.logGatewayUnavailable("synthetic unavailable")
	}
}

func BenchmarkSuppressedGammaGatewayDiagnostic(b *testing.B) {
	s := &Server{logger: NewLogger(io.Discard, "warn")}
	s.logGatewayUnavailable("synthetic unavailable")
	b.ReportAllocs()
	for b.Loop() {
		s.gammaConnector("scheduler")
	}
}

type countedLogString struct{ calls *int }

func (s countedLogString) String() string { *s.calls++; return "formatted" }

func TestSuppressedDebugDoesNotFormat(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(&buf, "warn")
	calls := 0
	logger.Debugf("%s", countedLogString{&calls})
	if calls != 0 || buf.Len() != 0 {
		t.Fatal("disabled diagnostics formatted")
	}
}

func TestHistoryCannotOpenTransportIncident(t *testing.T) {
	var buf bytes.Buffer
	s := &Server{logger: NewLogger(&buf, "warn")}
	saved := &storedMarketHistory{}
	s.logMarketHistoryFallback(rpc.MarketHistoryParams{}, saved, ibkrlib.ErrIBKRUnavailable)
	if !strings.Contains(buf.String(), "IBKR refresh failed") {
		t.Fatal("standalone history outage hidden")
	}
	s.logGatewayRecovered()
	if strings.Contains(buf.String(), "connection recovered") {
		t.Fatal("history failure claimed transport recovery")
	}
}

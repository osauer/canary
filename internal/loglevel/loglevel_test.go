// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package loglevel

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestParseSharedContract(t *testing.T) {
	cases := map[string]slog.Level{
		"debug":   slog.LevelDebug,
		"info":    slog.LevelInfo,
		"warn":    slog.LevelWarn,
		"warning": slog.LevelWarn,
		"error":   slog.LevelError,
		"":        slog.LevelWarn,
		"bogus":   slog.LevelWarn,
		" WARN ":  slog.LevelWarn,
	}
	for in, want := range cases {
		if got := Parse(in); got != want {
			t.Errorf("Parse(%q) = %v, want %v", in, got, want)
		}
	}
}

// At the warn default, routine INFO must vanish while the lifecycle markers
// the nightly log check clusters restarts on must keep landing in the file.
func TestLifecycleMarkersSurviveWarnFloor(t *testing.T) {
	var buf bytes.Buffer
	l := slog.New(NewTextHandler(&buf, slog.LevelWarn))

	l.Info("Request completed", "status", 200)
	l.Debug("noise")
	l.Info("canary daemon serving v3.17.0 (build d59b6bf3) on /tmp/canary.sock")
	l.Info("Connected to IB Gateway at 127.0.0.1:4002")
	l.Info("Lost the IB Gateway session: EOF; reconnecting")
	l.Info("reconciliation fx quote EUR/USD: available")
	l.Info("earnings provider ibkr_wsh answer status=no_date_published readable=true events=0")
	l.Info("canary app serving", "listen", "0.0.0.0:8765")
	l.Info("Shutting down server.", "reason", "terminated")
	l.Warn("something actionable")

	out := buf.String()
	for _, absent := range []string{"Request completed", "noise"} {
		if strings.Contains(out, absent) {
			t.Errorf("sub-floor line %q reached the log:\n%s", absent, out)
		}
	}
	for _, present := range []string{"canary daemon serving", "Connected to IB Gateway", "Lost the IB Gateway session", "canary app serving", "Shutting down server.", "reconciliation fx quote", "ibkr_wsh answer", "something actionable"} {
		if !strings.Contains(out, present) {
			t.Errorf("line %q missing from the log:\n%s", present, out)
		}
	}
}

// A lost broker session shows at the error level too, whichever of its two
// lines reports it; the incident's later reminders keep to the level.
func TestSessionLossSurvivesErrorFloor(t *testing.T) {
	var buf bytes.Buffer
	l := slog.New(NewTextHandler(&buf, slog.LevelError))
	l.Info("Lost the IB Gateway session: EOF; reconnecting")
	l.Warn("Gateway unavailable: IBKR API session lost: EOF (observations=1, duration=0s)")
	l.Warn("Gateway unavailable: no process running (observations=9, duration=15m0s)")
	if out := buf.String(); strings.Count(out, "\n") != 2 || strings.Contains(out, "no process running") {
		t.Fatalf("want the two loss lines alone, got:\n%s", out)
	}
}

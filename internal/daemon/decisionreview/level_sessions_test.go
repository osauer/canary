// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisionreview

import (
	"testing"
	"time"

	edgecore "github.com/osauer/canary/v5/internal/edge"
)

func TestLevelRangedCoverageIgnoresCloseOnlyBars(t *testing.T) {
	day := func(d string, high float64) edgecore.UnderlyingBar {
		at, _ := time.Parse(time.DateOnly, d)
		return edgecore.UnderlyingBar{Day: at, Close: 95, High: high, Low: high - 2}
	}
	// Close-only bars from January on, ranged bars only from June: the
	// history spans January by its closes but not by its ranges.
	bars := []edgecore.UnderlyingBar{day("2026-01-02", 0), day("2026-03-02", 0), day("2026-06-01", 96), day("2026-09-01", 96)}
	first, _ := time.Parse(time.DateOnly, "2026-01-02")
	last, _ := time.Parse(time.DateOnly, "2026-09-01")
	if !edgecore.ExitReplayHistoryCovers(bars, first, last) || edgecore.ExitReplayHistoryCovers(RangedBars(bars), first, last) {
		t.Fatal("close-only bars must not count as the ranged history the rule reads")
	}
}

func TestLevelRecordedSessionsAreTheIndexBarsAndEndWhereItStoppedTrading(t *testing.T) {
	bar := func(d string) edgecore.UnderlyingBar {
		at, _ := time.Parse(time.DateOnly, d)
		return edgecore.UnderlyingBar{Day: at, Close: 95, High: 96, Low: 94}
	}
	now := time.Date(2026, time.September, 30, 12, 0, 0, 0, time.UTC)
	// No bar on the 24th (a holiday): the 25th follows the 23rd.
	sessions := LevelRecordedSessions([]edgecore.UnderlyingBar{bar("2022-11-22"), bar("2022-11-23"), bar("2022-11-25"), bar("2022-11-28")}, "2022-11-23", "2022-11-25", now)
	if len(sessions) != 2 || sessions[1].Date != "2022-11-25" || sessions[1].Prior != "2022-11-23" || sessions[0].Prior != "2022-11-22" {
		t.Fatalf("sessions = %+v", sessions)
	}
	if got := sessions[1].Close.Sub(sessions[1].Open); got != 6*time.Hour+30*time.Minute || sessions[1].Open.UTC().Hour() != 14 {
		t.Fatalf("regular hours = %s from %s", got, sessions[1].Open.UTC())
	}
	// The index's last bar started at 12:55 New York: the session closed at 13:00.
	var index []edgecore.LevelBar
	for at := sessions[1].Open; at.Before(sessions[1].Open.Add(3*time.Hour + 30*time.Minute)); at = at.Add(5 * time.Minute) {
		index = append(index, edgecore.LevelBar{Start: at, Open: 95, High: 95, Low: 95, Close: 95})
	}
	short := LevelRecordedClose(sessions[1], index)
	if !short.Short || short.Close.Sub(short.Open) != 3*time.Hour+30*time.Minute {
		t.Fatalf("early close = %+v", short)
	}
	if full := LevelRecordedClose(sessions[0], nil); full.Short || !full.Close.Equal(sessions[0].Close) {
		t.Fatalf("a session without index bars changed: %+v", full)
	}
}

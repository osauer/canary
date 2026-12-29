// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/worklist"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The daily summary of what was saved reaches the log at the default level,
// which drops other INFO lines: it is written for a reader who never asks.
func TestTheDailySaveSummaryReachesTheLogAtTheDefaultLevel(t *testing.T) {
	line := worklist.Summary(rpc.WorkList{Day: &rpc.WorkWindow{Seconds: 3600, Commits: rpc.WorkCount{Count: 7}}})
	if line == "" {
		t.Fatal("no summary for a list with a window")
	}
	var out bytes.Buffer
	logger := NewLogger(&out, "")
	logger.Infof("%s", line)
	logger.Infof("an ordinary note")
	if got := out.String(); !strings.Contains(got, "saved to disk, daily summary: window_hours=1.0 saves=7") || strings.Contains(got, "ordinary note") {
		t.Fatalf("the log at the default level holds:\n%s", got)
	}
}

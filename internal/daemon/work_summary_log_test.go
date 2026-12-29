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

// logfmtFields splits one log line at the spaces outside quotes and returns
// its key=value pairs.
func logfmtFields(line string) map[string]string {
	quoted := false
	fields := map[string]string{}
	for pair := range strings.FieldsFuncSeq(line, func(r rune) bool {
		if r == '"' {
			quoted = !quoted
		}
		return !quoted && (r == ' ' || r == '\n')
	}) {
		if key, value, ok := strings.Cut(pair, "="); ok {
			fields[key] = strings.Trim(value, `"`)
		}
	}
	return fields
}

// The daily summary of what was saved reaches the log at every level a daemon
// can be set to, the default included, which drops other INFO lines: it is
// written for a reader who never asks. A program that follows the log reads
// each figure as a field of its own.
func TestTheDailySaveSummaryReachesTheLogAsFieldsAtAnyLevel(t *testing.T) {
	list := rpc.WorkList{
		Day: &rpc.WorkWindow{Seconds: 3600, Commits: rpc.WorkCount{Count: 7}},
		Types: []rpc.WorkType{
			{Name: "synthetic_a.current.v1", Day: rpc.WorkAmount{Count: 4}},
			{Name: "synthetic_b", Day: rpc.WorkAmount{Count: 3}},
		},
	}
	for _, level := range []string{"", "error"} {
		var out bytes.Buffer
		logger := NewLogger(&out, level)
		logger.Event(worklist.SummaryEvent, worklist.SummaryMessage, worklist.Summary(list)...)
		logger.Infof("an ordinary note")
		if strings.Count(out.String(), "\n") != 1 || strings.Contains(out.String(), "ordinary note") {
			t.Fatalf("level %q: want the summary alone, the log holds:\n%s", level, out.String())
		}
		got := logfmtFields(out.String())
		for key, want := range map[string]string{
			"level": "INFO",
			"event": "worklist.daily",
			"saves": "7",
			"top":   "synthetic_a.current.v1:4,synthetic_b:3",
		} {
			if got[key] != want {
				t.Errorf("level %q: field %s = %q, want %q", level, key, got[key], want)
			}
		}
	}
}

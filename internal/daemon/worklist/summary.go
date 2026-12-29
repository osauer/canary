// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package worklist

import (
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// SummaryEvery is how often the daemon writes the work list's summary to its
// log.
const SummaryEvery = 24 * time.Hour

// summaryTypes is how many stored types the summary names.
const summaryTypes = 3

// Summary is the work list's day as one log line, for a reader or a program
// that follows the log and never asks for the list: the saves in all, the
// stored types saved most, what happened on the account beside them, and the
// command that shows the rest. Its fields are key=value so that a program can
// read them. It is empty until the list has a window to report.
func Summary(list rpc.WorkList) string {
	day := list.Day
	if day == nil || day.Seconds <= 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "saved to disk, daily summary: window_hours=%.1f saves=%d saves_us_closed=%d est_bytes=%d orders_sent=%d fills=%d",
		float64(day.Seconds)/3600, day.Commits.Count, day.Commits.Closed, day.Bytes.Count, day.OrdersSent.Count, day.Fills.Count)
	if day.CPUSeconds != nil {
		fmt.Fprintf(&b, " cpu_pct=%.1f", 100**day.CPUSeconds/float64(day.Seconds))
	}
	fmt.Fprintf(&b, " database_bytes=%d", list.DatabaseBytes)
	for i, t := range list.Types {
		if i == summaryTypes || t.Day.Count == 0 {
			break
		}
		fmt.Fprintf(&b, " top%d=%s top%d_saves=%d", i+1, t.Name, i+1, t.Day.Count)
	}
	if list.DiskWrites != nil {
		b.WriteString(" system_disk_write_report=yes")
	}
	b.WriteString(" · all stored types: canary status --details --json")
	return b.String()
}

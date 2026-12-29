// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package worklist

import (
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// SummaryEvery is how often the daemon writes the work list's summary to its
// log.
const SummaryEvery = 24 * time.Hour

// SummaryEvent and SummaryMessage name the summary's log line: the event for a
// program, the message for a reader. internal/loglevel passes the line at any
// level by its message.
const (
	SummaryEvent   = "worklist.daily"
	SummaryMessage = "saved to disk, daily summary"
)

// summaryTypes is how many stored types the summary names.
const summaryTypes = 3

// Summary is the work list's day as the fields of one log line, for a reader
// or a program that follows the log and never asks for the list: the saves in
// all, what happened on the account beside them, and the stored types saved
// most as name:count pairs in one field. A figure that is not known has no
// field. It is empty until the list has a window to report.
func Summary(list rpc.WorkList) []slog.Attr {
	day := list.Day
	if day == nil || day.Seconds <= 0 {
		return nil
	}
	attrs := []slog.Attr{
		slog.Float64("window_hours", oneDecimal(float64(day.Seconds)/3600)),
		slog.Int64("saves", day.Commits.Count),
		slog.Int64("saves_us_closed", day.Commits.Closed),
		slog.Int64("est_bytes", day.Bytes.Count),
		slog.Int64("orders_sent", day.OrdersSent.Count),
		slog.Int64("fills", day.Fills.Count),
	}
	if day.CPUSeconds != nil {
		attrs = append(attrs, slog.Float64("cpu_pct", oneDecimal(100**day.CPUSeconds/float64(day.Seconds))))
	}
	attrs = append(attrs, slog.Int64("database_bytes", list.DatabaseBytes))
	var top []string
	for _, t := range list.Types {
		if len(top) == summaryTypes || t.Day.Count == 0 {
			break
		}
		top = append(top, fmt.Sprintf("%s:%d", t.Name, t.Day.Count))
	}
	if len(top) > 0 {
		attrs = append(attrs, slog.String("top", strings.Join(top, ",")))
	}
	if list.DiskWrites != nil {
		attrs = append(attrs, slog.String("system_disk_write_report", "yes"))
	}
	return attrs
}

func oneDecimal(v float64) float64 { return math.Round(v*10) / 10 }

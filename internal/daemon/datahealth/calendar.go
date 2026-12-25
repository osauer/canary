// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"encoding/json"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// CalendarRows reads each exchange calendar's coverage of the coming week.
func CalendarRows(read func(*rpc.Request) (*rpc.MarketCalendarResult, error), now time.Time) []rpc.DataSourceHealth {
	var rows []rpc.DataSourceHealth
	for _, market := range []string{"us", "us-options", "de", "uk", "jp", "hk"} {
		row := rpc.UnknownDataSource("calendar:"+market, market+" sessions", "Official exchange calendar", "calendar", "Session timing")
		raw, _ := json.Marshal(rpc.MarketCalendarParams{Market: market, At: now, Days: 7})
		result, err := read(&rpc.Request{Params: raw})
		row.CheckedAt = now
		if err == nil {
			row.Name = result.Label + " sessions"
			row.Detail = "Embedded official calendar · coverage " + result.CoverageStart + " to " + result.CoverageEnd
			row.State, row.Receiving = "current", "Covered sessions"
			for _, session := range result.Sessions {
				if session.State == "unknown" {
					row.State, row.Receiving = "unknown", "Session coverage unverified"
				}
			}
		}
		row.Action = "Calendar coverage is maintained in Canary"
		rows = append(rows, row)
	}
	return rows
}

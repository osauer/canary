// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"strings"
	"time"
)

// ParseExecTime accepts "YYYYMMDD HH:MM:SS Zone" and the UTC form
// "YYYYMMDD-HH:MM:SS". A bare local time without a zone is ambiguous and is
// rejected.
func ParseExecTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if at, err := time.Parse("20060102-15:04:05", raw); err == nil {
		return at.UTC(), true
	}
	fields := strings.Fields(raw)
	if len(fields) != 3 {
		return time.Time{}, false
	}
	loc, err := time.LoadLocation(fields[2])
	if err != nil {
		return time.Time{}, false
	}
	at, err := time.ParseInLocation("20060102 15:04:05", fields[0]+" "+fields[1], loc)
	if err != nil {
		return time.Time{}, false
	}
	return at.UTC(), true
}

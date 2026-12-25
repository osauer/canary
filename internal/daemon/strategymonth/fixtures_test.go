// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package strategymonth

import "time"

var (
	// mandateTestNow is a Wednesday during the US session, and coreWindowSessions
	// the sessions a row of the month-end before it is served for.
	mandateTestNow     = time.Date(2026, 10, 14, 15, 0, 0, 0, time.UTC)
	coreWindowSessions = []string{"2026-10-01", "2026-10-02", "2026-10-05", "2026-10-06", "2026-10-07"}
)

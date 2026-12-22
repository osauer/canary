// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import "time"

// A public source that refuses a read is asked half as often after each
// refusal in a row, from SourceRefusalRetry up to SourceRefusalRetryMax; its
// first answer returns it to its own cadence. Earnings dates and the regime's
// official series share the one schedule.
const (
	SourceRefusalRetry    = 15 * time.Minute
	SourceRefusalRetryMax = 4 * time.Hour
)

// SourceRefusalBackoff is the wait after a refusal whose predecessor waited
// previousWait; zero starts the streak.
func SourceRefusalBackoff(previousWait time.Duration) time.Duration {
	return min(max(2*previousWait, SourceRefusalRetry), SourceRefusalRetryMax)
}

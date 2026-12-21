// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import "time"

// A public source that refuses a read is asked half as often after each
// refusal in a row, from sourceRefusalRetry up to sourceRefusalRetryMax; its
// first answer returns it to its own cadence. Earnings dates and the regime's
// official series share the one schedule.
const (
	sourceRefusalRetry    = 15 * time.Minute
	sourceRefusalRetryMax = 4 * time.Hour
)

// sourceRefusalBackoff is the wait after a refusal whose predecessor waited
// previousWait; zero starts the streak.
func sourceRefusalBackoff(previousWait time.Duration) time.Duration {
	return min(max(2*previousWait, sourceRefusalRetry), sourceRefusalRetryMax)
}

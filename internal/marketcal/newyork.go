// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketcal

import (
	"sync"
	"time"
)

// NewYork returns the America/New_York zone, in which US sessions, option
// expiries and trading dates are counted. The shipped binary links the zone
// database, so the UTC fallback is reachable only from a program that does not
// on a host without one. A caller that must refuse to answer without the zone
// loads it itself.
var NewYork = sync.OnceValue(func() *time.Location {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		return time.UTC
	}
	return loc
})

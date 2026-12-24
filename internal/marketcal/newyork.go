// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketcal

import (
	"sync/atomic"
	"time"
)

// newYork is filled on first use, not at start-up: a package variable could be
// set before the linked zone database has registered itself.
var newYork atomic.Pointer[time.Location]

// NewYork returns the America/New_York zone, in which US sessions, option
// expiries and trading dates are counted. The shipped binary links the zone
// database, so the UTC fallback is reachable only from a program that does not
// on a host without one. A caller that must refuse to answer without the zone
// loads it itself.
func NewYork() *time.Location {
	if loc := newYork.Load(); loc != nil {
		return loc
	}
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		return time.UTC
	}
	newYork.Store(loc)
	return loc
}

// NYTime converts a timestamp to NY local time (UTC fallback).
func NYTime(t time.Time) time.Time {
	return t.In(NewYork())
}

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package markettape

import (
	"context"
	"math"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/rpc"
)

// LeaderBasketShareLineCount is the fixed number of leader share lines in the
// market tape basket (11 share lines across 10 companies).
const LeaderBasketShareLineCount = 11

func isFinitePrice(v float64) bool { return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }

func tapeFinite(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return new(v)
}

func tapeSessionLegs(row rpc.MarketTapeSession) int {
	leaders := row.Leaders != nil
	n := 0
	for _, measured := range []bool{
		row.SPX != nil, row.QQQ != nil, row.Breadth != nil, row.SPY != nil, row.VIX != nil,
		leaders && row.Leaders.Price != nil,
		leaders && row.Leaders.Companies.Coverage50 == row.Leaders.Companies.CompanyCount,
		leaders && row.Leaders.VolumeCoverage == LeaderBasketShareLineCount,
	} {
		if measured {
			n++
		}
	}
	return n
}

func comparableTapeBreadth(a, b *rpc.MarketTapeBreadth) bool {
	if a == nil || b == nil || a.PctAbove50DMA == nil || b.PctAbove50DMA == nil || a.MemberCount != b.MemberCount || a.Coverage50 != b.Coverage50 {
		return false
	}
	return a.Participation == nil || b.Participation == nil || a.Participation.MembershipID == b.Participation.MembershipID
}

// ComparableBreadth reports whether two market tape breadth points share comparable membership.
func ComparableBreadth(a, b *rpc.MarketTapeBreadth) bool {
	return comparableTapeBreadth(a, b)
}

// Exported constants for archive storage and market.read thresholds.
const (
	ArchiveScope = tapeArchiveScope
	ArchiveKind  = tapeArchiveKind
	SessionKind  = tapeSessionKind

	ReadBarMinutes          = marketReadBarMinutes
	ReadHoldBars            = marketReadHoldBars
	ReadStaleAfterMinutes   = marketReadStaleAfterMinutes
	ReadBaselineMinSessions = marketReadBaselineMinSessions
	ReadVIXLine             = marketReadVIXLine
	ReadGapMinPct           = marketReadGapMinPct
	ReadNearLowPct          = marketReadNearLowPct
	ReadBar                 = marketReadBar
)

// Exported types.
type (
	ArchiveDay    = tapeArchiveDay
	ReadTagInputs = marketReadTagInputs
)

// SessionLegs returns the count of measured legs in a market tape session row.
func SessionLegs(row rpc.MarketTapeSession) int {
	return tapeSessionLegs(row)
}

func DayScope(date string) string { return tapeDayScope(date) }

func ReadArchiveStatus(ctx context.Context, store *corestore.Store) (rpc.MarketTapeArchiveStatus, error) {
	return readTapeArchiveStatus(ctx, store)
}

func UpdateArchiveStatus(ctx context.Context, store *corestore.Store, now time.Time, stored bool) (rpc.MarketTapeArchiveStatus, error) {
	return updateTapeArchiveStatus(ctx, store, now, stored)
}

func ArchiveCapture(row rpc.MarketTapeSession, sources []rpc.MarketTapeSource, now time.Time) (rpc.MarketTapeCapture, string, error) {
	return tapeArchiveCapture(row, sources, now)
}

func LoadDay(ctx context.Context, store *corestore.Store, date string) (ArchiveDay, corestore.StateDocument, bool, error) {
	return loadTapeDay(ctx, store, date)
}

func SaveDay(ctx context.Context, store *corestore.Store, capture rpc.MarketTapeCapture, fingerprint string) error {
	return saveTapeDay(ctx, store, capture, fingerprint)
}

func Archive(ctx context.Context, store *corestore.Store, result *rpc.MarketTapeResult) (*rpc.MarketTapeArchiveStatus, error) {
	return archiveMarketTape(ctx, store, result)
}

func ArchiveCalendar(start time.Time, days int) ([]marketcal.Session, error) {
	return tapeArchiveCalendar(start, days)
}

func ReadHistory(ctx context.Context, store *corestore.Store, p rpc.MarketTapeParams, now time.Time) (*rpc.MarketTapeResult, error) {
	return readMarketTapeHistory(ctx, store, p, now)
}

func Describe(rows []rpc.MarketTapeSession) *rpc.MarketTapeReading {
	return describeMarketTape(rows)
}

func ReadThresholds() rpc.MarketReadThresholds { return marketReadThresholds() }

func ReadSessions(sessions []marketcal.Session, now time.Time) (session, prior marketcal.Session, state string, ok bool) {
	return marketReadSessions(sessions, now)
}

func ReadRegular(session marketcal.Session, at time.Time) bool {
	return marketReadRegular(session, at)
}

func ReadBars(points []rpc.MarketHistoryPoint, session marketcal.Session, fetchedAt time.Time) []rpc.MarketReadBar {
	return marketReadBars(points, session, fetchedAt)
}

func ReadVolume(points []rpc.MarketHistoryPoint, session marketcal.Session, priors []marketcal.Session, fetchedAt time.Time) *rpc.MarketReadVolume {
	return marketReadVolume(points, session, priors, fetchedAt)
}

func ReadLeaderState(row *rpc.MarketReadLeader) { marketReadLeaderState(row) }

func ReadLeaderBelowPriorLow(rows []rpc.MarketReadLeader) (stated, below int) {
	return marketReadLeaderBelowPriorLow(rows)
}

func ReadLeaderCounts(rows []rpc.MarketReadLeader) (gappedUp, holding int) {
	return marketReadLeaderCounts(rows)
}

func ReadLeaderDownCounts(rows []rpc.MarketReadLeader) (gappedDown, holding, reclaimed int) {
	return marketReadLeaderDownCounts(rows)
}

func ReadTags(in ReadTagInputs) ([]rpc.MarketReadTag, []rpc.MarketReadTagEvent) {
	return marketReadTags(in)
}

func ReadRelativeTag(rel *rpc.MarketReadRelative) *rpc.MarketReadTag {
	return marketReadRelativeTag(rel)
}

func ReadIndications(ind *rpc.MarketReadIndicated, prior *rpc.MarketReadPrior) []rpc.MarketReadIndication {
	return marketReadIndications(ind, prior)
}

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/markettape"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/rpc"
)

const (
	tapeArchiveScope = markettape.ArchiveScope
	tapeArchiveKind  = markettape.ArchiveKind
	tapeSessionKind  = markettape.SessionKind

	marketReadBarMinutes          = markettape.ReadBarMinutes
	marketReadHoldBars            = markettape.ReadHoldBars
	marketReadStaleAfterMinutes   = markettape.ReadStaleAfterMinutes
	marketReadBaselineMinSessions = markettape.ReadBaselineMinSessions
	marketReadVIXLine             = markettape.ReadVIXLine
	marketReadGapMinPct           = markettape.ReadGapMinPct
	marketReadNearLowPct          = markettape.ReadNearLowPct
	marketReadBar                 = markettape.ReadBar
)

type (
	tapeArchiveDay      = markettape.ArchiveDay
	marketReadTagInputs = markettape.ReadTagInputs
)

func tapeDayScope(date string) string { return markettape.DayScope(date) }

func readTapeArchiveStatus(ctx context.Context, store *corestore.Store) (rpc.MarketTapeArchiveStatus, error) {
	return markettape.ReadArchiveStatus(ctx, store)
}

func updateTapeArchiveStatus(ctx context.Context, store *corestore.Store, now time.Time, stored bool) (rpc.MarketTapeArchiveStatus, error) {
	return markettape.UpdateArchiveStatus(ctx, store, now, stored)
}

func tapeArchiveCapture(row rpc.MarketTapeSession, sources []rpc.MarketTapeSource, now time.Time) (rpc.MarketTapeCapture, string, error) {
	return markettape.ArchiveCapture(row, sources, now)
}

func loadTapeDay(ctx context.Context, store *corestore.Store, date string) (tapeArchiveDay, corestore.StateDocument, bool, error) {
	return markettape.LoadDay(ctx, store, date)
}

func saveTapeDay(ctx context.Context, store *corestore.Store, capture rpc.MarketTapeCapture, fingerprint string) error {
	return markettape.SaveDay(ctx, store, capture, fingerprint)
}

func archiveMarketTape(ctx context.Context, store *corestore.Store, result *rpc.MarketTapeResult) (*rpc.MarketTapeArchiveStatus, error) {
	return markettape.Archive(ctx, store, result)
}

func tapeArchiveCalendar(start time.Time, days int) ([]marketcal.Session, error) {
	return markettape.ArchiveCalendar(start, days)
}

func readMarketTapeHistory(ctx context.Context, store *corestore.Store, p rpc.MarketTapeParams, now time.Time) (*rpc.MarketTapeResult, error) {
	return markettape.ReadHistory(ctx, store, p, now)
}

func describeMarketTape(rows []rpc.MarketTapeSession) *rpc.MarketTapeReading {
	return markettape.Describe(rows)
}

func comparableTapeBreadth(a, b *rpc.MarketTapeBreadth) bool {
	return markettape.ComparableBreadth(a, b)
}

func marketReadThresholds() rpc.MarketReadThresholds { return markettape.ReadThresholds() }

func marketReadSessions(sessions []marketcal.Session, now time.Time) (session, prior marketcal.Session, state string, ok bool) {
	return markettape.ReadSessions(sessions, now)
}

func marketReadRegular(session marketcal.Session, at time.Time) bool {
	return markettape.ReadRegular(session, at)
}

func marketReadBars(points []rpc.MarketHistoryPoint, session marketcal.Session, fetchedAt time.Time) []rpc.MarketReadBar {
	return markettape.ReadBars(points, session, fetchedAt)
}

func marketReadVolume(points []rpc.MarketHistoryPoint, session marketcal.Session, priors []marketcal.Session, fetchedAt time.Time) *rpc.MarketReadVolume {
	return markettape.ReadVolume(points, session, priors, fetchedAt)
}

func marketReadLeaderState(row *rpc.MarketReadLeader) { markettape.ReadLeaderState(row) }

func marketReadLeaderBelowPriorLow(rows []rpc.MarketReadLeader) (stated, below int) {
	return markettape.ReadLeaderBelowPriorLow(rows)
}

func marketReadLeaderCounts(rows []rpc.MarketReadLeader) (gappedUp, holding int) {
	return markettape.ReadLeaderCounts(rows)
}

func marketReadLeaderDownCounts(rows []rpc.MarketReadLeader) (gappedDown, holding, reclaimed int) {
	return markettape.ReadLeaderDownCounts(rows)
}

func marketReadTags(in marketReadTagInputs) ([]rpc.MarketReadTag, []rpc.MarketReadTagEvent) {
	return markettape.ReadTags(in)
}

func marketReadRelativeTag(rel *rpc.MarketReadRelative) *rpc.MarketReadTag {
	return markettape.ReadRelativeTag(rel)
}

func marketReadIndications(ind *rpc.MarketReadIndicated, prior *rpc.MarketReadPrior) []rpc.MarketReadIndication {
	return markettape.ReadIndications(ind, prior)
}

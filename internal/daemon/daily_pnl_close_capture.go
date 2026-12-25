// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/accountday"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/marketcal"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// dailyPnLCloseCaptureSource is the connector slice the capture needs: the
// newest account reqPnL frame and the streaming account cache that proves the
// base currency the frame is denominated in.
type dailyPnLCloseCaptureSource interface {
	AccountDailyPnL() (ibkrlib.AccountDailyPnL, bool)
	CachedAccountSummary() *ibkrlib.RawAccountSummary
}

// maybeCaptureDailyPnLClose runs on the account P&L monitor cadence and pins
// the account Daily P&L to sess's official close, once per scope and session.
// Every guard fails toward absence: no concrete scope, no eligible window, no
// usable frame, or no proven base currency leaves the session uncaptured
// rather than recording a value that cannot be proven to be the close print.
func (s *Server) maybeCaptureDailyPnLClose(ctx context.Context, source dailyPnLCloseCaptureSource, sess marketcal.Session, now time.Time) {
	if s == nil || source == nil || !accountday.CaptureDue(sess, now) {
		return
	}
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		return
	}
	scopeSource := accountday.ScopeSource(scope)
	if s.accounts.dailyPnLCloseCaptures.CapturedSession(scopeSource) == sess.Date {
		return
	}
	snap, hasFrame := source.AccountDailyPnL()
	if !accountday.FrameUsable(snap, hasFrame, sess.Close, now) {
		return
	}
	// The capture is durable, so its currency label must be proven rather than
	// inferred: RawAccountSummary.Currency is the legacy numeric-row fallback,
	// and on the flat streaming map this reads it can name a currency no broker
	// field established.
	summary := source.CachedAccountSummary()
	if summary == nil || !summary.BaseCurrencyProvenance.Proven() {
		return
	}
	record := accountday.Capture{
		SessionKey:   sess.Date,
		DailyPnL:     *snap.DailyPnL,
		BaseCurrency: summary.BaseCurrency,
		SessionClose: sess.Close.UTC(),
		CapturedAt:   snap.AsOf.UTC(),
	}
	if err := s.accounts.dailyPnLCloseCaptures.Keep(ctx, scopeSource, record); err != nil {
		s.logger.Warnf("Daily P&L close capture for session %s failed: %v", sess.Date, err)
		return
	}
	s.logger.Infof("Daily P&L close captured for session %s (frame %s, close %s)",
		sess.Date, record.CapturedAt.Format(time.RFC3339), record.SessionClose.Format(time.RFC3339))
}

// lastCompletedUSEquitySessionDate resolves which official session date the
// brief may call "last completed" at now: today once today's close has passed,
// otherwise the newest completed prior trading date. False when embedded
// calendar coverage cannot prove one.
func lastCompletedUSEquitySessionDate(now time.Time) (string, bool) {
	sess, err := marketcal.New().SessionAt(marketcal.MarketUSEquity, now)
	if err != nil || sess.State == marketcal.StateUnknown {
		return "", false
	}
	if (sess.State == marketcal.StateRegular || sess.State == marketcal.StateEarlyClose) &&
		!sess.Close.IsZero() && !now.Before(sess.Close) {
		return sess.Date, true
	}
	dates := regimecore.PrevSessionDates(now, 1)
	if len(dates) == 0 {
		return "", false
	}
	return dates[0], true
}

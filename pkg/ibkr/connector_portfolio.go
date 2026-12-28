// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// RequestAccountUpdates starts the singleton streaming account and portfolio
// subscription used by [Connector.CachedPositions]. Pass an empty or aggregate
// account value to resolve a concrete managed account from the connection.
//
// Aggregate values ("All", comma-separated managedAccounts lists) are not
// account codes — TWS rejects them with error 321 and the portfolio stream
// never starts. They are reduced to a concrete code (or to "", which TWS
// resolves itself for single-account logins) before hitting the wire.
func (c *Connector) RequestAccountUpdates(account string) error {
	if !c.isConnected() {
		return ErrIBKRUnavailable
	}
	if !accountCodeConcrete(account) {
		account = c.conn.GetAccountCode()
	}
	if !accountCodeConcrete(account) {
		account = firstConcreteAccountCode(account)
	}
	now := c.acctUpdatesClock()
	c.acctUpdatesMu.Lock()
	c.acctUpdatesLastAt = now
	c.acctUpdatesAccount = account
	c.acctUpdatesMu.Unlock()
	return c.conn.RequestAccountUpdates(account)
}

// resubscribeAccountUpdates ends and re-issues the subscription with the
// account the stream is already bound to. The self-heal paths must not pass
// "": on a multi-account login that resolves through the raw managedAccounts
// list to the operator's pinned account and makes the pinned account's own
// frames look foreign.
//
// A scope conflict starts a fresh generation; every other repair keeps a
// same-session generation still staging (see Connection.RefreshAccountUpdates).
func (c *Connector) resubscribeAccountUpdates(reason accountUpdatesRepair) error {
	c.acctUpdatesMu.Lock()
	account := c.acctUpdatesAccount
	c.acctUpdatesMu.Unlock()
	if !accountCodeConcrete(account) || !c.isConnected() {
		return c.RequestAccountUpdates(account)
	}
	return c.conn.RefreshAccountUpdates(account, reason == repairScopeConflict)
}

// acctUpdatesResubscribeThrottle bounds the dead-stream self-heal below to
// one resubscribe attempt per window, counted from the last subscribe.
const acctUpdatesResubscribeThrottle = 30 * time.Second

// portfolioHeldWarnAfter is how long the repair below may run before the hold
// is reported with what was sent and what came back; portfolioHeldWarnEvery
// repeats the report while the hold lasts. The book held silently for seven
// minutes before one open and for 3h40m one night: a hold
// of the whole book is said within a minute and again until it ends. The
// daemon redials a session whose book stays held (see PortfolioHold).
const (
	portfolioHeldWarnAfter = time.Minute
	portfolioHeldWarnEvery = 5 * time.Minute
)

// SetAccountUpdatesClock sets the clock the account-updates repair is paced
// on (acctUpdatesResubscribeThrottle) and its held episode is stamped with;
// nil, the default, is the wall clock. Set it before the connector starts.
// Canary's simulated daemon sets the simulator's clock, so a scenario lets
// the repair's 30 seconds pass instead of waiting them out.
func (c *Connector) SetAccountUpdatesClock(now func() time.Time) {
	c.acctUpdatesNow = now
}

func (c *Connector) acctUpdatesClock() time.Time {
	if c.acctUpdatesNow != nil {
		return c.acctUpdatesNow()
	}
	return time.Now()
}

// accountUpdatesRepair names why a positions read asks for a fresh
// account-updates subscription.
type accountUpdatesRepair uint8

const (
	// repairEmptyCache: the cache is empty although the account summary
	// reports gross position value. The TWS account-updates stream
	// occasionally fails to start after a rapid reconnect while quotes and
	// the account summary flow normally; a flat account never triggers.
	repairEmptyCache accountUpdatesRepair = iota
	// repairScopeConflict: a rejected foreign-account frame latched the
	// stream. Retained rows remain context only until a new, account-scoped
	// subscription completes.
	repairScopeConflict
	// repairShortDownload: the end marker closed a generation that does not
	// account for the stream's gross position value. A fresh download
	// replaces the staged rows once TWS has loaded the whole account.
	repairShortDownload
)

// maybeResubscribeAccountUpdates re-issues the account+portfolio stream
// subscription for an empty cache; see repairEmptyCache.
func (c *Connector) maybeResubscribeAccountUpdates() {
	c.maybeResubscribeAccountUpdatesForReason(repairEmptyCache)
}

func (c *Connector) maybeResubscribeAccountUpdatesForReason(reason accountUpdatesRepair) {
	if !c.isConnected() {
		return
	}
	if reason == repairEmptyCache && !accountSummaryShowsPositions(c.conn.GetAccountSummary()) {
		return
	}
	now := c.acctUpdatesClock()
	c.acctUpdatesMu.Lock()
	if now.Sub(c.acctUpdatesLastAt) < acctUpdatesResubscribeThrottle {
		c.acctUpdatesMu.Unlock()
		return
	}
	c.acctUpdatesLastAt = now
	held := &c.acctUpdatesHeld
	first := held.since.IsZero()
	if first {
		*held = portfolioHeldEpisode{since: now, wire: c.conn.portfolioWireCounts()}
	}
	held.repairs++
	c.acctUpdatesMu.Unlock()
	logf := ibkrLogger.Debugf
	if first {
		logf = ibkrLogger.Warnf
	}
	switch reason {
	case repairScopeConflict:
		logf("portfolio stream account scope conflicted; resubscribing account updates")
	case repairShortDownload:
		logf("portfolio download does not account for gross position value; resubscribing account updates")
	default:
		logf("positions cache empty while account summary shows gross position value; resubscribing account updates")
	}
	c.noteHeldPortfolioRepair(now, c.resubscribeAccountUpdates(reason))
}

// portfolioHeldEpisode is one stretch of account-updates repairs, from the
// first resubscribe until a positions read sees a completed download. Its
// first repair warns and the rest log at debug; the hold is reported at
// portfolioHeldWarnAfter and every portfolioHeldWarnEvery after, with the
// evidence that tells a subscribe that never left from a Gateway that sent
// nothing back.
type portfolioHeldEpisode struct {
	since      time.Time
	repairs    int
	sendErrors int
	lastErr    error
	wire       portfolioWireCounts // as the first repair was sent
	reportedAt time.Time
}

// PortfolioHold is a held book: the account summary reports positions while
// the portfolio download does not account for them, and the connector has
// been repairing the stream since Since. The rows are not served as the book
// meanwhile.
type PortfolioHold struct {
	Since   time.Time
	Repairs int
}

// PortfolioHold reports the current session's held book, if any.
func (c *Connector) PortfolioHold() (PortfolioHold, bool) {
	if c == nil {
		return PortfolioHold{}, false
	}
	c.acctUpdatesMu.Lock()
	defer c.acctUpdatesMu.Unlock()
	held := c.acctUpdatesHeld
	if held.since.IsZero() {
		return PortfolioHold{}, false
	}
	return PortfolioHold{Since: held.since, Repairs: held.repairs}, true
}

func (c *Connector) noteHeldPortfolioRepair(now time.Time, err error) {
	c.acctUpdatesMu.Lock()
	held := &c.acctUpdatesHeld
	if held.since.IsZero() {
		c.acctUpdatesMu.Unlock()
		return // a new session reset the episode meanwhile
	}
	if err != nil {
		held.sendErrors++
		held.lastErr = err
	}
	due := now.Sub(held.since) >= portfolioHeldWarnAfter
	if !held.reportedAt.IsZero() {
		due = now.Sub(held.reportedAt) >= portfolioHeldWarnEvery
	}
	if !due {
		c.acctUpdatesMu.Unlock()
		return
	}
	held.reportedAt = now
	ep := *held
	c.acctUpdatesMu.Unlock()
	wire := c.conn.portfolioWireCounts().since(ep.wire)
	lastErr := ""
	if ep.lastErr != nil {
		lastErr = fmt.Sprintf(" (last: %v)", ep.lastErr)
	}
	hint := ""
	switch {
	case ep.sendErrors == ep.repairs:
		hint = "; none of the resubscribes reached IBKR"
	case wire.rowsAccepted == 0 && wire.rowsDropped == 0:
		hint = "; TWS is not sending the portfolio, so check it for an open dialog or restart it"
	}
	coverage := ""
	if share, ok := c.conn.stagedPortfolioCoverage(); ok {
		coverage = fmt.Sprintf("; staged rows cover %.0f%% of gross position value", share*100)
	}
	ibkrLogger.Warnf("Portfolio book held as not current for %s: %d resubscribes sent, %d failed to send%s; since the first, IBKR sent %d portfolio rows for this account (%d dropped for another account) and %d download end markers%s%s",
		now.Sub(ep.since).Round(time.Second), ep.repairs, ep.sendErrors, lastErr,
		wire.rowsAccepted, wire.rowsDropped, wire.endMarkers, coverage, hint)
}

// endHeldPortfolioEpisode closes the episode once a read sees a completed
// download. The recovery warns only when the hold itself was reported.
func (c *Connector) endHeldPortfolioEpisode(health PortfolioStreamHealth) {
	if health.InitialCompletedAt.IsZero() {
		return
	}
	c.acctUpdatesMu.Lock()
	ep := c.acctUpdatesHeld
	if ep.since.IsZero() {
		c.acctUpdatesMu.Unlock()
		return
	}
	c.acctUpdatesHeld = portfolioHeldEpisode{}
	c.acctUpdatesMu.Unlock()
	logf := ibkrLogger.Infof
	if !ep.reportedAt.IsZero() {
		logf = ibkrLogger.Warnf
	}
	logf("Portfolio book current again after %s; %d resubscribes sent during the hold",
		c.acctUpdatesClock().Sub(ep.since).Round(time.Second), ep.repairs)
}

// accountSummaryShowsPositions reports whether any GrossPositionValue
// entry in the summary map (keys may carry a currency suffix, e.g.
// "GrossPositionValue_EUR") parses to a positive value.
func accountSummaryShowsPositions(summary map[string]string) bool {
	for key, raw := range summary {
		if key != "GrossPositionValue" && !strings.HasPrefix(key, "GrossPositionValue_") {
			continue
		}
		if v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && v > 0 {
			return true
		}
	}
	return false
}

// CachedPositions returns the latest filtered portfolio cache without issuing
// a positions request. The returned slice is detached, but its [RawPosition]
// pointers refer to cached rows and must be treated as read-only. Zero-quantity
// rows and stock placeholders with ConID zero are omitted. A disconnected
// Connector returns nil, nil; freshness is not implied by a non-empty result.
func (c *Connector) CachedPositions() ([]*RawPosition, error) {
	if !c.isConnected() {
		return nil, nil
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return nil, nil
	}
	ibkrPositions := conn.GetPositions()
	result := c.filteredCachedPositions(ibkrPositions)
	if len(result) == 0 {
		// Self-heal a dead portfolio stream behind the read: consumers
		// poll this path constantly, so a failed account-updates
		// subscription recovers within a poll cycle.
		c.maybeResubscribeAccountUpdates()
	}
	return result, nil
}

// CachedPositionsWithHealth returns the same read-only cached rows as
// [Connector.CachedPositions] together with the latest stream completion and
// heartbeat receipts. It performs no positions snapshot request; a typed
// account-scope conflict may trigger the throttled stream resubscribe behind
// the read. A disconnected Connector returns nil rows, zero health, and a nil
// error.
func (c *Connector) CachedPositionsWithHealth() ([]*RawPosition, PortfolioStreamHealth, error) {
	if !c.isConnected() {
		return nil, PortfolioStreamHealth{}, nil
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return nil, PortfolioStreamHealth{}, nil
	}
	ibkrPositions, health := conn.GetPositionsWithPortfolioHealth()
	result := c.filteredCachedPositions(ibkrPositions)
	switch {
	case !health.ScopeConflictAt.IsZero() || !health.InvalidPayloadAt.IsZero():
		c.maybeResubscribeAccountUpdatesForReason(repairScopeConflict)
	case !health.DownloadShortAt.IsZero():
		c.maybeResubscribeAccountUpdatesForReason(repairShortDownload)
	case len(result) == 0 && accountSummaryShowsPositions(conn.GetAccountSummary()):
		c.maybeResubscribeAccountUpdates()
	default:
		c.endHeldPortfolioEpisode(health)
		return result, health, nil
	}
	// Rows and receipt must come from one capture: a download that completes
	// between two reads would otherwise label the older rows current.
	ibkrPositions, health = conn.GetPositionsWithPortfolioHealth()
	c.endHeldPortfolioEpisode(health)
	return c.filteredCachedPositions(ibkrPositions), health, nil
}

func (c *Connector) filteredCachedPositions(ibkrPositions map[string]*RawPosition) []*RawPosition {
	c.seedContractCacheFromPositions(ibkrPositions)
	result := make([]*RawPosition, 0, len(ibkrPositions))
	for _, pos := range ibkrPositions {
		if pos == nil {
			continue
		}
		if pos.Position == 0 {
			continue
		}
		if pos.Contract.SecType == "STK" && pos.Contract.ConID == 0 {
			continue
		}
		// Inactive marks never hide a held row: for a true delisting the
		// row is zero-value and stays visible anyway, so a mark-based skip
		// here fired almost exclusively on FALSE marks — silently hiding
		// healthy holdings during gateway-wide degradation.
		// A possibly-stale price beats a vanished position.
		result = append(result, pos)
	}
	return result
}

func isZeroValueStockPosition(pos *RawPosition) bool {
	if pos == nil || !strings.EqualFold(pos.Contract.SecType, "STK") {
		return false
	}
	if pos.Position == 0 {
		return false
	}
	return pos.MarketPrice <= 0 && math.Abs(pos.MarketValue) < 1e-9
}

// RefreshPositions captures the ready broker session and requests a completed,
// isolated positions snapshot within timeout.
func (c *Connector) RefreshPositions(timeout time.Duration) ([]*RawPosition, error) {
	binding, ok := c.CaptureSession()
	if !ok {
		return nil, ErrIBKRUnavailable
	}
	return c.RefreshPositionsForSession(context.Background(), binding, timeout)
}

// lockPositionsRefresh takes the one snapshot's turn, waiting for the snapshot
// in progress within the caller's budget and deadline. Only one subscription
// runs at a time, but several readers are normal: Reduce risk prices its choices
// at once, and refusing all but the first left its cards unpriced on any day
// with fills on held contracts.
func (c *Connector) lockPositionsRefresh(ctx context.Context, timeout time.Duration) error {
	if c.positionsRefreshMu.TryLock() {
		return nil
	}
	limit := time.NewTimer(timeout)
	defer limit.Stop()
	poll := time.NewTicker(positionsRefreshPoll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-limit.C:
			return fmt.Errorf("another positions snapshot is in progress")
		case <-poll.C:
			if c.positionsRefreshMu.TryLock() {
				return nil
			}
		}
	}
}

// positionsRefreshPoll is how often a waiting snapshot looks for its turn.
const positionsRefreshPoll = 20 * time.Millisecond

// ErrPositionsRefreshBlocked refuses a positions snapshot because an earlier
// one's subscription could not be cancelled and is not cancelled again. Only a
// new broker session ends it.
var ErrPositionsRefreshBlocked = errors.New("an earlier positions subscription could not be cancelled; only a new broker session clears it")

// positionsCancelOwed is a positions subscription whose cancel did not go out.
// Nothing new is subscribed until it does. One that is late was refused or ran
// out of time ahead of the wire, on a session that lives on: the next snapshot
// sends it again first. It names its own request and changes nothing else, so
// repeating it is safe.
type positionsCancelOwed struct {
	session ConnectorSessionBinding
	reqID   int
	late    bool
}

// RefreshPositionsForSession uses a correlated positions subscription on the
// captured session. reqPositions has no request ID and cannot distinguish
// queued updates from a retired subscription from a fresh initial snapshot.
// The subscription is canceled after completion or timeout, and rows never
// update the streaming portfolio projection.
func (c *Connector) RefreshPositionsForSession(ctx context.Context, binding ConnectorSessionBinding, timeout time.Duration) (rows []*RawPosition, resultErr error) {
	if ctx == nil || !c.SessionCurrent(binding) {
		return nil, ErrIBKRUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		return nil, fmt.Errorf("positions snapshot timeout must be positive")
	}
	if err := c.lockPositionsRefresh(ctx, timeout); err != nil {
		return nil, err
	}
	defer c.positionsRefreshMu.Unlock()
	conn := binding.connection
	// The current negotiated maximum is 203. Position Multi remains legacy
	// on these sessions; account protobuf begins at 207.
	if version := conn.ServerVersion(); version < 103 || version >= 207 {
		return nil, fmt.Errorf("positions snapshot protocol is unsupported")
	}
	expected := accountSummaryExpectedAccount(conn)
	if !expected.valid() {
		return nil, ErrAccountSummaryScopeConflict
	}
	guard := func() error {
		if !c.SessionCurrent(binding) {
			return ErrIBKRUnavailable
		}
		if !expected.equal(accountSummaryExpectedAccount(conn)) {
			return ErrAccountSummaryScopeConflict
		}
		return nil
	}
	// Cancellation needs its own bounded cleanup even when the reader's context
	// expired. The caller's budget also bounds this cleanup. One that fails is
	// owed: late when it never came to its write, or ran out of time. The send
	// disposition alone does not say so: it calls a cancel unknown that timed
	// out ahead of the write, and unsent one whose write failed before its first
	// byte, on a socket that is not to be trusted.
	cancelSubscription := func(reqID int) (late bool, err error) {
		cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		var writing atomic.Bool
		err = conn.sendMessageWithTypeContextForEpochGuarded(cancelCtx, conn.encodeMsg(cancelPositionsMulti, 1, reqID), RequestTypeGeneral, binding.epoch, true, func() error {
			err := guard()
			writing.Store(err == nil)
			return err
		})
		return err != nil && (!writing.Load() || errors.Is(err, context.DeadlineExceeded)), err
	}
	if owed := c.positionsRefreshUncancelled; owed.session == binding {
		if !owed.late {
			return nil, ErrPositionsRefreshBlocked
		}
		if late, err := cancelSubscription(owed.reqID); err != nil {
			c.positionsRefreshUncancelled.late = late
			return nil, fmt.Errorf("the prior positions subscription is not cancelled yet: %w", err)
		}
		c.positionsRefreshUncancelled = positionsCancelOwed{}
	}
	reqID, _, err := conn.reserveNextRequestIDForEpoch(binding.epoch)
	if err != nil {
		return nil, err
	}
	defer conn.discardRequestIDReservation(reqID)
	if _, err := conn.claimRequestIDForEpoch(reqID, binding.epoch); err != nil {
		return nil, err
	}
	var mu sync.Mutex
	terminal := false
	positions := make(map[int]*RawPosition)
	done := make(chan error, 1)
	finish := func(err error) {
		if !terminal {
			terminal = true
			done <- err
		}
	}
	rowHandler := conn.RegisterHandlerAtEpoch(msgPositionMulti, func(fields []string, epoch uint64) {
		if epoch != binding.epoch || len(fields) < 3 || fields[2] != strconv.Itoa(reqID) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if terminal {
			return
		}
		row, err := parsePositionMultiSnapshotRow(fields, string(expected))
		if err != nil {
			finish(err)
			return
		}
		if row.Position == 0 {
			delete(positions, row.Contract.ConID)
		} else {
			positions[row.Contract.ConID] = row
		}
	})
	endHandler := conn.RegisterHandlerAtEpoch(msgPositionMultiEnd, func(fields []string, epoch uint64) {
		if epoch != binding.epoch || len(fields) < 3 || fields[2] != strconv.Itoa(reqID) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if fields[1] != "1" || (len(fields) != 3 && (len(fields) != 4 || fields[3] != "")) {
			finish(fmt.Errorf("malformed positions snapshot end"))
			return
		}
		finish(nil)
	})
	defer conn.UnregisterHandler(msgPositionMulti, rowHandler)
	defer conn.UnregisterHandler(msgPositionMultiEnd, endHandler)
	sentPossible := false
	defer func() {
		mu.Lock()
		terminal = true
		mu.Unlock()
		if !sentPossible {
			return
		}
		if late, err := cancelSubscription(reqID); err != nil {
			c.positionsRefreshUncancelled = positionsCancelOwed{session: binding, reqID: reqID, late: late}
			rows, resultErr = nil, fmt.Errorf("cancel positions subscription: %w", err)
		}
		if err := guard(); err != nil {
			rows, resultErr = nil, err
		}
	}()
	readCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err = conn.sendMessageWithTypeContextForEpochGuarded(readCtx, conn.encodeMsg(reqPositionsMulti, 1, reqID, string(expected), ""), RequestTypeGeneral, binding.epoch, true, guard)
	sentPossible = err == nil || SendDispositionOf(err) != SendDispositionDefinitelyUnsent
	if err != nil {
		return nil, err
	}
	select {
	case err := <-done:
		if err != nil {
			return nil, err
		}
	case <-readCtx.Done():
		return nil, fmt.Errorf("waiting for positions snapshot: %w", readCtx.Err())
	}
	if err := readCtx.Err(); err != nil {
		return nil, err
	}
	if err := guard(); err != nil {
		return nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	rows = make([]*RawPosition, 0, len(positions))
	for _, row := range positions {
		rows = append(rows, row)
	}
	return rows, nil
}

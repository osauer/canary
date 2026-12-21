// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

const (
	proposalEventFileVersion = 1
	proposalOrderSource      = "trade_proposals"
)

type proposalEngine struct {
	optionExitSource       optionExitEvidenceSource // in-process synthetic evidence seam
	lastOptionExitEvidence optionExitBookEvidence
	mu                     sync.Mutex
	server                 *Server
	store                  *proposalStore
	cadence                time.Duration
	now                    func() time.Time
	// scope resolves the connected broker session identity. Test seam;
	// nil falls back to server.currentBrokerStateScope.
	scope func() brokerStateScope
	// budgetInput resolves the risk constitution and its capital verdict for
	// the premium budget governor. Test seam; nil reads the daemon's own
	// risk-policy manager and capital state.
	budgetInput func(acct *rpc.AccountResult, now time.Time) budgetGovernorInput
	// mandateInput resolves the kept mandate verdict and the order caps for
	// the forced reduction (mandate_reduction.go). Test seam; nil reads the
	// daemon's own verdict cache.
	mandateInput func(now time.Time) mandateReductionInput
	// coreInput resolves the core sleeve's verdict and contract for its
	// monthly row (core_rebalance.go). Test seam; nil evaluates the daemon's
	// own core target.
	coreInput func(now time.Time) coreRowInput
	// strategyInputs resolves every other register entry's input, by id;
	// a test seam like coreInput.
	strategyInputs func(now time.Time) []coreRowInput
	// resolve returns the proposal a preview or submit names. Test seam; nil
	// re-validates against a fresh refresh (revalidatedProposal).
	resolve  func(ctx context.Context, key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, error)
	snapshot rpc.TradeProposalSnapshot
	// cashAsOf is when a rebuild's cash-sweep and currency-leveling rows
	// were computed, by the rebuild's own time (proposal_cash_carry.go).
	cashAsOf            map[int64]time.Time
	lastPersisted       bool
	lastPersistedDigest [sha256.Size]byte
	lastPersistedStore  *proposalStore
	// cutStepNext paces the stepping attempts of a placed mandate cut, by
	// record key (mandate_cut_step.go).
	cutStepMu     sync.Mutex
	cutStepNext   map[string]time.Time
	cutStepLogged map[string]string
	// trailLive is what this process last read for each exit plan trail, by
	// queue id (owner_exit_plan_executor.go); never persisted.
	trailMu   sync.Mutex
	trailLive map[string]queuedTrailLive
	// ignored is keyed by scopedIgnoreKey (account|mode|proposal key):
	// proposal keys hash contract identity only, so an unscoped set would
	// suppress the same contract across paper/live sessions.
	ignored map[string]struct{}
	// refreshFailStreak counts consecutive refreshes that ended on a
	// transient session blocker (see proposalRefreshTransient), with the
	// streak start time and the latest failure's blocker codes alongside.
	// Observability only — Run's backoff keeps its own counter — but
	// without it a preserved-snapshot outage is invisible: the failures
	// return err == nil and the served as_of silently freezes (once 44
	// minutes stale with zero log lines).
	refreshFailStreak int
	refreshFailSince  time.Time
	refreshFailCodes  []string
	// refreshFailWarned records that the streak was warned, so its end is
	// warned too and the warn-level log shows both ends.
	refreshFailWarned bool
	trailVolCache     map[string]cachedStockTrailVolatility
	// levelingPairs caches currency leveling's resolved IDEALPRO pairs
	// (contract id and tick) for the daemon's life; a pair's contract id
	// never changes.
	levelingPairs currencyLevelingPairs
	// levelingRates keeps the interest rates measured from the broker's
	// statements for an hour; levelingRatesForTest replaces the read in tests.
	levelingRates        currencyLevelingRatesCache
	levelingRatesForTest func(now time.Time) (map[string]currencyLevelingRate, string, string)
	// indexLoss keeps the served rows' index-fall figures for one snapshot
	// and evaluation (proposal_index_loss.go).
	indexLoss proposalIndexLossCache
	// kick wakes Run for an immediate refresh (gateway reconnect). Lazily
	// created under mu by kickCh so tests constructing engines directly
	// need no extra setup. Buffered: senders never block.
	kick chan struct{}
	// passDone reports each completed executor pass to the simulator's
	// clock; nil in every daemon but a simulated one.
	passDone func()
	// automatic holds the pre-authorised submission records (see
	// proposal_automatic.go); startedAt lets restart recovery tell a
	// submitting record of this process from one a previous process left.
	automatic      *automaticSubmissionStore
	startedAt      time.Time
	latchedForTest func(brokerStateScope) bool
	// revalidateForTest replaces the live account/position revalidation
	// (which needs a gateway) in hermetic tests of the submit path.
	revalidateForTest func(ctx context.Context, key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, error)
	// mergedAutomatic holds the keys the last merge treated as rows Canary
	// places itself; a served snapshot that disagrees asks for a refresh
	// (kickIfCoverageStale).
	mergedAutomatic map[string]bool
	// queued holds the queued authorisations the owner armed for the open
	// (proposal_queue.go); the executor runs in Run after the automatic
	// cycle.
	queued *queuedAuthStore
	// billUnits holds the cash sweep's unit checks (cash_sweep_orders.go).
	billUnits cashSweepBillUnitLatch
	// sweepFees holds the sweep's fee per face from accepted previews
	// (cash_sweep_fee_memory.go).
	sweepFees cashSweepFeeMemory
	// queuedRefreshForTest replaces the executor's fresh refresh (which
	// needs a gateway) in hermetic tests of the queued send path.
	queuedRefreshForTest func(ctx context.Context) (rpc.TradeProposalSnapshot, error)
	// bundlesSending holds the prepared bundle ids whose one submission is
	// running in this process, so a status read can tell a send in progress
	// from one a stopped daemon left unfinished.
	bundlesSending sync.Map
}

// proposalSubmitOptions distinguishes the daemon's own pre-authorised and
// queued submissions from a human or agent request. beforePlace runs after
// the preview is minted and every pre-place gate has passed, immediately
// before the broker call; an error refuses the write. placeRefused receives
// the typed error of a refused place, which the result otherwise carries
// only as blocker text. A queued send names its record, the row the executor
// already revalidated by key (resolved), and the bound its limit is priced
// inside.
type proposalSubmitOptions struct {
	automatic    bool
	queued       *queuedAuthRecord
	resolved     *rpc.TradeProposal
	bounded      *rpc.OrderBoundedLimit
	beforePlace  func(preview *rpc.OrderPreviewResult) error
	placeRefused func(err error)
	// desk is Desk's controller sending one row under the standing mandate
	// (desk_execution_submit.go); deskEpisode the item's episode, which a
	// strategy row binds to its session.
	desk        *deskExecutionGrant
	deskEpisode string
}

type cachedStockTrailVolatility struct {
	value     stockTrailVolatility
	fetchedAt time.Time
}

type stockTrailVolatility struct {
	ATR14          *float64
	ATRPct         *float64
	AsOf           time.Time
	MissingReasons []string
}

const (
	stockTrailSizingMethod       = "atr-spread-policy"
	stockTrailSizingVersion      = "stock-trail-sizing-v1"
	stockTrailATRMultiplier      = 1.2
	stockTrailSpreadMultiplier   = 3.0
	stockTrailVolatilityDays     = 45
	stockTrailVolatilityTimeout  = 4 * time.Second
	stockTrailVolatilityCacheTTL = 4 * time.Hour
	optionExitQuoteTimeout       = 4 * time.Second
)

type proposalEvent struct {
	Broker             string                              `json:"broker,omitempty"`
	Version            int                                 `json:"version"`
	At                 time.Time                           `json:"at"`
	Type               string                              `json:"type"`
	Key                string                              `json:"key,omitempty"`
	Revision           string                              `json:"revision,omitempty"`
	Bucket             string                              `json:"bucket,omitempty"`
	AccountID          string                              `json:"account_id,omitempty"`
	AccountMode        string                              `json:"account_mode,omitempty"`
	PolicyID           string                              `json:"policy_id,omitempty"`
	PolicyVersion      int                                 `json:"policy_version,omitempty"`
	PolicyFingerprint  rpc.Fingerprint                     `json:"policy_fingerprint,omitzero"`
	PreviewTokenID     string                              `json:"preview_token_id,omitempty"`
	OrderRef           string                              `json:"order_ref,omitempty"`
	Message            string                              `json:"message,omitempty"`
	Reason             string                              `json:"reason,omitempty"`
	SourceFingerprints rpc.TradeProposalSourceFingerprints `json:"source_fingerprints,omitzero"`
	// Shadow records that the row was generated under a shadow-mode bucket,
	// so the journal distinguishes observation from an offer to act.
	Shadow bool `json:"shadow,omitempty"`
	// Strategy, Sleeve and ConID name a strategy_rebalance row's register
	// entry, its sleeve and its line.
	Strategy string `json:"strategy,omitempty"`
	Sleeve   string `json:"sleeve,omitempty"`
	ConID    int    `json:"con_id,omitempty"`
}

func (s *Server) installProposalEngine() {
	e := &proposalEngine{
		server:    s,
		store:     &proposalStore{},
		automatic: &automaticSubmissionStore{},
		queued:    &queuedAuthStore{},
		cadence:   s.cfg.AutoTrade.WithDefaults().ProposalCadenceDuration(),
		now:       s.now,
		ignored:   map[string]struct{}{},
	}
	if s.sim.simulator {
		// A simulated daemon's executor runs on the simulator's clock, which
		// a scenario advances instead of waiting real minutes (simulation.go).
		e.now, e.passDone = marketcal.SimulatedNow, marketcal.NoteSimulatedExecutorPass
	}
	e.startedAt = e.clock()
	s.engines.tradeProposals = e
}

// proposalRefreshRetryBase is the first quick-retry delay after a refresh
// that failed on a transient session condition (gateway still connecting,
// account/positions fetch failure, no concrete account identity yet). It
// doubles per consecutive transient failure and caps at the sustained-outage
// ceiling. Without it the startup refresh races the gateway connect and the
// cached "IBKR connection unavailable" blocker is served for a full cadence
// (the SPA protection panel sat on the error for 15 minutes after every
// `canary restart`).
const proposalRefreshRetryBase = 30 * time.Second

// proposalRefreshBackoffCap bounds sustained-failure retries independently of
// the healthy cadence. With a 30s clean cadence, capping failure waits at the
// cadence would mean a blocked attempt (and its warn line) twice a minute for
// the whole length of a gateway outage; capping at 15m keeps outage logs quiet.
// Post-outage recovery latency does not ride on this cap — the gateway
// reconnect kicks the loop directly (see Kick).
const proposalRefreshBackoffCap = 15 * time.Minute

func (e *proposalEngine) Run(ctx context.Context) {
	if e == nil {
		return
	}
	failures := 0
	for {
		snap, err := e.Refresh(ctx, false)
		if err != nil || proposalRefreshTransient(snap) {
			failures++
		} else {
			failures = 0
		}
		// Pre-authorised submission rides the same cadence: reconcile the
		// records against what was just generated, then place what is due.
		// Queued authorisations follow, and the wait ends early at the next
		// send window, arm deadline or window end.
		e.runAutomaticCycle(ctx)
		e.runQueuedCycle(ctx)
		// A mandate cut the scheduler placed that has not filled steps
		// toward the bid (mandate_cut_step.go).
		e.runMandateCutSteps(ctx)
		// The protective stop guard keeps Canary's own working sell stops no
		// larger than the long position they protect.
		e.server.runProtectiveStopGuard(ctx)
		// An entry whose attached stop the broker refused before the entry
		// was acknowledged is withdrawn (stock_entry_stop_lifecycle.go).
		e.server.withdrawUnprotectedEntries(ctx)
		wait := proposalRefreshWait(e.cadence, failures)
		if next, ok := e.queuedWake(e.clock()); ok {
			wait = min(wait, next)
		}
		switch e.waitForRefresh(ctx, wait) {
		case refreshWaitDone:
			return
		case refreshWaitKicked:
			// A fresh gateway handshake invalidates the escalated wait:
			// restart the quick-retry ladder so a transient failure on the
			// immediate post-reconnect refresh waits 30s, not the
			// accumulated outage backoff. The logging streak in
			// noteRefreshOutcome is deliberately untouched so the
			// "recovered after N blocked attempts" line still closes the
			// outage trail.
			failures = 0
		}
	}
}

type refreshWaitOutcome int

const (
	refreshWaitElapsed refreshWaitOutcome = iota
	refreshWaitKicked
	refreshWaitDone
)

// waitForRefresh waits up to wait for the next refresh. While an exit plan's
// trail is inside its window, the queued executor alone runs on the trail's
// own tick meanwhile (at most every ten seconds), so the stock is watched
// without refreshing proposals that often; with no trail in its window it
// only waits.
func (e *proposalEngine) waitForRefresh(ctx context.Context, wait time.Duration) refreshWaitOutcome {
	deadline := time.Now().Add(wait)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return refreshWaitElapsed
		}
		step, trail := e.queuedTrailTick(e.clock())
		if !trail || step >= remaining {
			step, trail = remaining, false
		}
		select {
		case <-ctx.Done():
			return refreshWaitDone
		case <-e.kickCh():
			return refreshWaitKicked
		case <-time.After(step):
		}
		if !trail {
			return refreshWaitElapsed
		}
		e.runQueuedCycleFor(ctx, func(r queuedAuthRecord) bool { return queuedPlanOf(r.Terms) != nil })
	}
}

// Kick wakes Run for an immediate refresh, dropping the wake when one is
// already pending. Called from postConnectSetup after RequestAccountUpdates
// so a gateway reconnect refreshes the panel within seconds instead of
// waiting out a backed-off timer (a gateway back at 10:53 left the panel
// stale until the 10:59:15 scheduled attempt).
func (e *proposalEngine) Kick() {
	if e == nil {
		return
	}
	select {
	case e.kickCh() <- struct{}{}:
	default:
	}
}

func (e *proposalEngine) kickCh() chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.kick == nil {
		e.kick = make(chan struct{}, 1)
	}
	return e.kick
}

// refreshBackoff paces a broker-state engine's automatic refresh retries
// during a sustained transient outage. It returns the full cadence after a
// clean refresh (failures == 0), then an escalating base<<(failures-1) backoff
// while refreshes keep failing, capped at max(cadence, backoffCap) so a
// slow-cadence override never retries faster on failure than on success. The
// proposal and opportunity engines share it so both broker-state feeds throttle
// their "refresh blocked" warn trail identically — once per escalation, then
// once per cap for the whole outage, not once per poll. Recovery is kick-driven
// (postConnectSetup kicks both engines), so a wide cap adds no recovery lag.
// The wait <= 0 branch guards shift overflow on absurd streaks, mirroring
// gammaRetryBackoff.
func refreshBackoff(cadence, base, backoffCap time.Duration, failures int) time.Duration {
	if failures <= 0 {
		return cadence
	}
	if cadence <= 0 {
		cadence = base
	}
	ceil := max(cadence, backoffCap)
	wait := base << (failures - 1)
	if wait <= 0 || wait > ceil {
		return ceil
	}
	return wait
}

// proposalRefreshWait returns the pause before the next automatic refresh:
// the full cadence after a clean refresh, an escalating 30s/1m/2m/… backoff
// while refreshes keep failing on transient session conditions, capped at
// proposalRefreshBackoffCap (or the cadence when that is longer). See
// refreshBackoff, which the opportunity engine shares.
func proposalRefreshWait(cadence time.Duration, failures int) time.Duration {
	return refreshBackoff(cadence, proposalRefreshRetryBase, proposalRefreshBackoffCap, failures)
}

// proposalPositionsUnprimed reports whether an empty positions list can be
// trusted as a flat book. A connected session serves an empty position
// cache (no error) until the account-updates portfolio burst lands, so
// only the stream's completed account-scoped receipt proves flatness —
// the account summary's gross position value cannot carry that burden,
// because an absent wire field flattens to numeric zero and would bless
// the unprimed stream as flat. A positive summary value stays as a second
// tripwire against a receipt that raced a stale projection. Generating
// "no proposals" from an untrusted empty list would replace a last-good
// snapshot with a silently wrong empty panel.
func proposalPositionsUnprimed(pos *rpc.PositionsResult, acct *rpc.AccountResult, health ibkrlib.PortfolioStreamHealth) bool {
	if pos == nil || len(pos.Stocks) != 0 || len(pos.Options) != 0 {
		return false
	}
	if health.InitialCompletedAt.IsZero() {
		return true
	}
	return acct != nil && acct.GrossPositionValue > 0
}

// proposalRefreshTransient reports whether the installed snapshot is
// blocked on a condition the next broker heartbeat can clear (connection
// not yet up, session identity not yet concrete, session switch still
// settling). Refresh failures that preserve a last-good snapshot return
// err == nil but still carry these blocker codes, so the codes are the
// signal, not the returned error. Persistent variants (a deliberately
// un-pinned data-only gateway stays account_identity_unscoped forever)
// converge to the cadence cap, where a scope-blocked refresh is one cheap
// no-broker-call pass.
func proposalRefreshTransient(snap rpc.TradeProposalSnapshot) bool {
	for _, b := range snap.Blockers {
		switch b.Code {
		case "account_identity_unscoped", "account_unavailable", "positions_unavailable", "positions_pending", "proposal_scope_mismatch":
			return true
		}
	}
	return false
}

func (e *proposalEngine) Snapshot(show bool) rpc.TradeProposalSnapshot {
	return e.snapshotForRead(show, true)
}

// Portfolio planning must not wake a refresh or its automatic submission cycle.
func (e *proposalEngine) snapshotForRead(show, refresh bool) rpc.TradeProposalSnapshot {
	if e == nil {
		return emptyProposalSnapshot(time.Now().UTC())
	}
	e.mu.Lock()
	snap := cloneProposalSnapshot(e.snapshot)
	e.mu.Unlock()
	if snap.Kind == "" {
		snap = emptyProposalSnapshot(e.clock())
	}
	// Serve guard: proposals are generated from one account/mode session
	// and must never surface under another (paper proposals shown on a
	// live session was the originating incident). Any account-bound snapshot
	// stays scoped, including budget/cash status with no generated proposals.
	// Only genuinely unscoped shells without financial evidence pass through.
	bound := strings.TrimSpace(snap.AccountID) != "" || strings.TrimSpace(snap.AccountMode) != ""
	if bound || len(snap.Proposals) > 0 || snap.CashSweep != nil || snap.CurrencyLeveling != nil || snap.BudgetReduction != nil || snap.MandateReduction != nil || snap.CoreRebalance != nil || len(snap.StrategyRebalance) > 0 || len(snap.OptionHedges) > 0 {
		scope := e.currentScope()
		if blockers := proposalScopeBlockers(snap.Broker, snap.AccountID, snap.AccountMode, scope); len(blockers) > 0 {
			shell := emptyProposalSnapshot(e.clock())
			if brokerScopeConcrete(scope) {
				shell.AccountID = scope.Account
				shell.AccountMode = scope.Mode
				shell.Broker = scope.brokerField()
			}
			shell.Blockers = blockers
			return shell
		}
	}
	if show {
		e.appendShownEvents(snap)
	}
	e.decorateAutomatic(&snap)
	e.decorateQueued(&snap)
	e.decorateReadiness(&snap)
	e.decorateIndexLoss(&snap)
	if refresh {
		e.kickIfCoverageStale(snap.Proposals)
	}
	return snap
}

// proposalRefreshWarnStreak is how many consecutive transient-failed
// refreshes stay quiet before the engine starts warning. The first
// refreshes after a daemon start routinely race the gateway connect and
// self-heal within the 30s/1m quick retries; warning from the third
// failure on keeps boot logs clean while a real outage surfaces within
// a few minutes.
const proposalRefreshWarnStreak = 3

func (e *proposalEngine) Refresh(ctx context.Context, show bool) (rpc.TradeProposalSnapshot, error) {
	return e.refreshServed(ctx, show, "")
}

// refreshServed is Refresh for a preparation of the row preparing names (""
// for every other caller): see carriedCashRows.
func (e *proposalEngine) refreshServed(ctx context.Context, show bool, preparing string) (rpc.TradeProposalSnapshot, error) {
	snap, err := e.refreshFor(ctx, show, preparing)
	e.noteRefreshOutcome(snap, err)
	e.decorateAutomatic(&snap)
	e.decorateQueued(&snap)
	e.decorateReadiness(&snap)
	e.decorateIndexLoss(&snap)
	return snap, err
}

// noteRefreshOutcome advances the transient-failure streak after every
// refresh, regardless of caller, and emits the throttled log trail.
// Transient failures preserve the last-good snapshot and return err == nil
// — the blocker codes are the only signal — so this is where a stalled
// panel becomes diagnosable. Quiet below proposalRefreshWarnStreak, then
// one warn per failed attempt: Run's backoff (refreshBackoff) paces those at
// 30s/1m/2m/… doubling up to proposalRefreshBackoffCap, so a persistent outage
// logs once per escalation and then once per cap (15m), not once per poll. One
// line closes the streak when a refresh finally lands, at warn when the
// streak warned.
func (e *proposalEngine) noteRefreshOutcome(snap rpc.TradeProposalSnapshot, err error) {
	failed := err != nil || proposalRefreshTransient(snap)
	now := e.clock()
	e.mu.Lock()
	if !failed {
		streak, since, warned := e.refreshFailStreak, e.refreshFailSince, e.refreshFailWarned
		e.refreshFailStreak, e.refreshFailSince, e.refreshFailCodes, e.refreshFailWarned = 0, time.Time{}, nil, false
		e.mu.Unlock()
		if streak >= proposalRefreshWarnStreak && e.server != nil {
			logf := e.server.infof
			if warned {
				logf = e.server.warnf
			}
			logf("trade proposals: refresh recovered after %d blocked attempts over %s", streak, now.Sub(since).Round(time.Second))
		}
		return
	}
	e.refreshFailStreak++
	if e.refreshFailStreak == 1 {
		e.refreshFailSince = now
	}
	e.refreshFailCodes = proposalBlockerCodes(snap, err)
	streak, since, codes := e.refreshFailStreak, e.refreshFailSince, e.refreshFailCodes
	e.mu.Unlock()
	if streak < proposalRefreshWarnStreak || e.server == nil {
		return
	}
	if len(codes) == 1 && codes[0] == "account_unavailable" && e.server.logGatewayDependency("account refresh blocked") {
		return
	}
	// e.mu was released for logGatewayDependency; another caller's refresh
	// may have closed this streak meanwhile and logged its recovery. Warn
	// only for the streak that is still open, so the warning never follows
	// its own recovery and never marks a later streak as warned.
	e.mu.Lock()
	if !e.refreshFailSince.Equal(since) || e.refreshFailStreak < streak {
		e.mu.Unlock()
		return
	}
	e.refreshFailWarned = true
	e.mu.Unlock()
	e.server.warnf("trade proposals: refresh blocked %d consecutive times over %s (codes: %s); serving snapshot as_of %s (%s old)",
		streak, now.Sub(since).Round(time.Second), strings.Join(codes, ","),
		snap.AsOf.Format(time.RFC3339), now.Sub(snap.AsOf).Round(time.Second))
}

// proposalBlockerCodes flattens the installed snapshot's blocker codes for
// the refresh-streak trail; the raw fetch error stands in when a failure
// path produced no blockers.
func proposalBlockerCodes(snap rpc.TradeProposalSnapshot, err error) []string {
	var out []string
	for _, b := range snap.Blockers {
		if b.Code != "" && !slices.Contains(out, b.Code) {
			out = append(out, b.Code)
		}
	}
	if len(out) == 0 && err != nil {
		out = append(out, err.Error())
	}
	return out
}

// proposalRefreshHealth is the engine's refresh-streak view for the
// status.health proposals subsystem row.
type proposalRefreshHealth struct {
	Streak     int
	Since      time.Time
	Codes      []string
	ServedAsOf time.Time
}

// RefreshHealth reports the current transient-failure streak and the as_of
// of the snapshot being served. Zero streak means the last refresh
// installed cleanly.
func (e *proposalEngine) RefreshHealth() proposalRefreshHealth {
	if e == nil {
		return proposalRefreshHealth{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return proposalRefreshHealth{
		Streak:     e.refreshFailStreak,
		Since:      e.refreshFailSince,
		Codes:      append([]string(nil), e.refreshFailCodes...),
		ServedAsOf: e.snapshot.AsOf,
	}
}

func (e *proposalEngine) refreshFor(ctx context.Context, show bool, preparing string) (rpc.TradeProposalSnapshot, error) {
	now := e.clock()
	cfg := e.server.cfg.AutoTrade.WithDefaults()
	autoStatus := e.server.autoTradeStatus()
	if !cfg.ProposalsEnabledResolved() {
		snap := emptyProposalSnapshot(now)
		snap.AutoTrade = autoStatus
		snap.PolicyStatus = autoStatus.Policy
		snap.Blockers = []rpc.TradingBlocker{{Code: "proposals_disabled", Message: "manual protection proposals are disabled by config"}}
		if err := e.installSnapshot(snap, show); err != nil {
			return e.Snapshot(false), err
		}
		return snap, nil
	}
	policy, policyStatus := e.server.policies.protectionPolicies.Active()
	if policyStatus.Status == rpc.ProtectionPolicyStatusDrift || policyStatus.Status == rpc.ProtectionPolicyStatusError {
		// A drifted or unreadable file never blocks risk reduction: the
		// policy in force keeps generating reduce-only proposals below, and
		// only pre-authorised submission pauses. The event records the state
		// on each refresh.
		if err := e.appendEvent(proposalEvent{At: now, Type: "policy-" + policyStatus.Status, PolicyID: policyStatus.PolicyID, PolicyVersion: policyStatus.PolicyVersion, PolicyFingerprint: policyStatus.Fingerprint, Message: policyStatus.Message}); err != nil && e.server != nil && e.server.logger != nil {
			e.server.logger.Warnf("protection policy %s event not journaled: %v", policyStatus.Status, err)
		}
	}
	// Bind the refresh to the connected session identity before touching
	// any account data. The aggregate "All" (or an empty / multi-account
	// managedAccounts list, or an unknown paper/live mode) is not an
	// account identity — proposals scoped to it would survive paper/live
	// session switches, which is exactly the leak this gate prevents.
	scope := e.currentScope()
	if !brokerScopeConcrete(scope) {
		snap := emptyProposalSnapshot(now)
		snap.AutoTrade = autoStatus
		snap.PolicyStatus = policyStatus
		snap.Blockers = []rpc.TradingBlocker{proposalScopeUnscopedBlocker(scope)}
		if err := e.installSnapshot(snap, show); err != nil {
			return e.Snapshot(false), err
		}
		return snap, nil
	}
	acct, err := e.server.handleAccountSummary(ctx)
	if err != nil {
		blockers := []rpc.TradingBlocker{{Code: "account_unavailable", Message: err.Error()}}
		if snap, ok := e.preserveSnapshotOnRefreshFailure(scope, autoStatus, policyStatus, blockers, show); ok {
			return snap, nil
		}
		snap := emptyProposalSnapshot(now)
		snap.AutoTrade = autoStatus
		snap.PolicyStatus = policyStatus
		snap.AccountID = scope.Account
		snap.AccountMode = scope.Mode
		snap.Broker = scope.brokerField()
		snap.Blockers = blockers
		if installErr := e.installSnapshot(snap, show); installErr != nil {
			return e.Snapshot(false), installErr
		}
		return snap, err
	}
	var portfolioHealth ibkrlib.PortfolioStreamHealth
	pos, err := e.server.handlePositionsListCaptured(ctx, &rpc.Request{}, &portfolioHealth)
	if err != nil {
		blockers := []rpc.TradingBlocker{{Code: "positions_unavailable", Message: err.Error()}}
		if snap, ok := e.preserveSnapshotOnRefreshFailure(scope, autoStatus, policyStatus, blockers, show); ok {
			return snap, nil
		}
		snap := emptyProposalSnapshot(now)
		snap.AutoTrade = autoStatus
		snap.PolicyStatus = policyStatus
		snap.AccountID = scope.Account
		snap.AccountMode = scope.Mode
		snap.Broker = scope.brokerField()
		snap.Blockers = blockers
		if installErr := e.installSnapshot(snap, show); installErr != nil {
			return e.Snapshot(false), installErr
		}
		return snap, err
	}
	pos = e.server.analysisPositions(pos, now)
	if proposalPositionsUnprimed(pos, acct, portfolioHealth) {
		blockers := []rpc.TradingBlocker{{Code: "positions_pending", Message: "portfolio stream not yet primed; an empty position list needs a completed account-scoped receipt and no contradicting account summary"}}
		if snap, ok := e.preserveSnapshotOnRefreshFailure(scope, autoStatus, policyStatus, blockers, show); ok {
			return snap, nil
		}
		snap := emptyProposalSnapshot(now)
		snap.AutoTrade = autoStatus
		snap.PolicyStatus = policyStatus
		snap.AccountID = scope.Account
		snap.AccountMode = scope.Mode
		snap.Broker = scope.brokerField()
		snap.Blockers = blockers
		if err := e.installSnapshot(snap, show); err != nil {
			return e.Snapshot(false), err
		}
		return snap, nil
	}
	accountFP := rpc.BuildAccountFingerprint(acct)
	planningPolicy := e.server.portfolioPlanningPolicyFingerprint(now)
	positionsFP := rpc.BuildPositionsFingerprint(pos, acct.NetLiquidation)
	rulebookPolicy := e.rulebookPolicy()
	rulebookFP := rpc.Fingerprint{Version: rpc.RulebookPolicyFingerprintVersion, Key: rulebookPolicy.FingerprintKey()}
	rulebookEffective := rpc.Fingerprint{Version: rpc.EffectivePolicyFingerprintVersion, Key: rulebookPolicy.EffectiveFingerprintKey()}
	sources := rpc.TradeProposalSourceFingerprints{Account: &accountFP, Positions: &positionsFP, Rulebook: &rulebookFP, EffectiveRulebook: rulebookEffective}
	if fp, ok := e.regimeFingerprint(ctx); ok {
		sources.Regime = &fp
	}
	marketEvents := e.marketEventsSnapshot(ctx, pos)
	if marketEvents != nil {
		fp := marketEvents.Fingerprint
		if fp.Key == "" {
			fp = rpc.BuildMarketEventsFingerprint(marketEvents)
		}
		sources.MarketEvents = &fp
	}
	proposals, thetaSuppressions, hedges, budget, mandateStatus, coreStatus, strategyStatus := e.generateBookWithStrategies(ctx, policy, policyStatus, acct, pos, sources, marketEvents, scope, now)
	cashRows, sweep, leveling, cashAsOf, carried := e.carriedCashRows(preparing, policyStatus, scope, now)
	if !carried {
		var levelingRows []rpc.TradeProposal
		cashRows, sweep = e.cashSweepProposals(ctx, policy, policyStatus, acct, pos, sources, scope, now)
		levelingRows, leveling = e.currencyLevelingProposals(ctx, policy, policyStatus, acct, sources, scope, now)
		cashRows = append(cashRows, levelingRows...)
		cashAsOf = now
	}
	e.noteCashAsOf(now, cashAsOf)
	proposals = append(proposals, cashRows...)
	slices.SortStableFunc(proposals, func(a, b rpc.TradeProposal) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		ap, bp := a.CashSweep != nil && a.CashSweep.PriorityRank > 0, b.CashSweep != nil && b.CashSweep.PriorityRank > 0
		if ap && bp {
			if a.CashSweep.PriorityRank < b.CashSweep.PriorityRank {
				return -1
			}
			if a.CashSweep.PriorityRank > b.CashSweep.PriorityRank {
				return 1
			}
		}
		// Keep other same-score risk actions ahead of opted-in sweep rows;
		// grouping also keeps the comparator transitive across mixed buckets.
		if ap && !bp {
			return 1
		}
		if bp && !ap {
			return -1
		}
		return strings.Compare(a.Key, b.Key)
	})
	e.mu.Lock()
	previous := e.snapshot
	e.mu.Unlock()
	revision, effectiveRevision := proposalPolicyRevision(previous, policyStatus, sources, scope, proposals)
	for i := range proposals {
		proposals[i].Rank = i + 1
		proposals[i].Revision = revision
		if proposals[i].Bucket != rpc.TradeProposalBucketCashSweep {
			proposals[i].Revision = e.rowRevision(policyStatus.EffectiveFingerprint, sources, scope, proposals[i], previous)
		}
	}
	// One actionable row per exact contract and side, carrying every reason
	// (proposal_same_contract.go). It runs once the revision is known, so each
	// pre-authorised row is judged by its own automatic record; coverage
	// changes no key, quantity or effect, so the revision stands.
	e.mergeSameContract(proposals)
	// A leveling bundle's revision binds its rows' revisions, known only now.
	currencyLevelingBundleRevisions(leveling, proposals)
	snap := rpc.TradeProposalSnapshot{
		Kind:                       rpc.TradeProposalSnapshotKind,
		SchemaVersion:              rpc.TradeProposalSnapshotSchemaVersion,
		AsOf:                       now,
		Revision:                   revision,
		EffectiveRevision:          effectiveRevision,
		AccountID:                  scope.Account,
		AccountMode:                scope.Mode,
		Broker:                     scope.brokerField(),
		PolicyID:                   policy.PolicyID,
		PolicyVersion:              policy.PolicyVersion,
		PolicyFingerprint:          policyStatus.Fingerprint,
		EffectivePolicyFingerprint: policyStatus.EffectiveFingerprint,
		PolicyStatus:               policyStatus,
		AutoTrade:                  autoStatus,
		Trading:                    autoStatus.Trading,
		SourceFingerprints:         sources,
		MarketEvents:               marketEvents,
		Proposals:                  proposals,
		OptionHedges:               hedges,
		BudgetReduction:            budget,
		MandateReduction:           mandateStatus,
		CoreRebalance:              coreStatus,
		StrategyRebalance:          strategyStatus,
		Counts:                     proposalCounts(proposals, protectionCoverageBaseCurrency(pos)),
	}
	snap.Counts.OptionHedges = len(hedges)
	if planningPolicy != "" && planningPolicy == e.server.portfolioPlanningPolicyFingerprint(e.clock()) {
		snap.PlanningEvidence = portfolioPlanBookFingerprint(acct, pos)
		snap.PlanningAuthority = pos.Authority
		snap.PlanningPolicyFingerprint = planningPolicy
	}
	snap.CashSweep = sweep
	snap.Counts.CashSweep, snap.Counts.CashSweepShadow = cashSweepCounts(proposals)
	snap.CurrencyLeveling = leveling
	snap.Counts.CurrencyLeveling = currencyLevelingCounts(proposals)
	return e.installScoped(snap, scope, show, thetaSuppressions)
}

func proposalSnapshotContentDigest(snap rpc.TradeProposalSnapshot) ([sha256.Size]byte, bool) {
	snap.AsOf = time.Time{}
	raw, err := json.Marshal(snap)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(raw), true
}

// installScoped re-resolves the broker scope immediately before publishing a
// generated snapshot. The un-pinned gateway can reconnect to a different TWS
// session while Refresh fetches account/position data; installing that data
// under the scope resolved at refresh start would persist proposals labeled
// with one session's identity but built from another's positions. Fail
// closed with a proposal-free shell instead.
func (e *proposalEngine) installScoped(snap rpc.TradeProposalSnapshot, scope brokerStateScope, show bool, thetaSuppressions []thetaSuppression) (rpc.TradeProposalSnapshot, error) {
	if current := e.currentScope(); !sameBrokerScope(current, scope) {
		shell := emptyProposalSnapshot(snap.AsOf)
		shell.AutoTrade = snap.AutoTrade
		shell.PolicyStatus = snap.PolicyStatus
		shell.Blockers = proposalScopeBlockers(scope.brokerField(), scope.Account, scope.Mode, current)
		if err := e.installSnapshot(shell, show); err != nil {
			return e.Snapshot(false), err
		}
		return shell, nil
	}
	if err := e.installSnapshot(snap, show, e.thetaSuppressionEvents(snap, thetaSuppressions)...); err != nil {
		return e.Snapshot(false), err
	}
	return snap, nil
}

// thetaSuppressionEvents records near-expiry options that were deliberately
// not turned into close proposals. installSnapshot applies the revision-change
// gate and commits these events atomically with the current snapshot.
func (e *proposalEngine) thetaSuppressionEvents(snap rpc.TradeProposalSnapshot, suppressions []thetaSuppression) []proposalEvent {
	if len(suppressions) == 0 {
		return nil
	}
	events := make([]proposalEvent, 0, len(suppressions))
	for _, s := range suppressions {
		events = append(events, proposalEvent{
			At:                 snap.AsOf,
			Type:               "theta-suppressed",
			Key:                s.Key,
			Bucket:             rpc.TradeProposalBucketThetaHygiene,
			AccountID:          snap.AccountID,
			AccountMode:        snap.AccountMode,
			Broker:             snap.Broker,
			PolicyID:           snap.PolicyID,
			PolicyVersion:      snap.PolicyVersion,
			PolicyFingerprint:  snap.PolicyFingerprint,
			Reason:             s.Reason,
			Message:            s.Message,
			SourceFingerprints: snap.SourceFingerprints,
		})
	}
	return events
}

func (e *proposalEngine) generate(ctx context.Context, policy protectionPolicy, status rpc.ProtectionPolicyStatus, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, marketEvents *rpc.MarketEventsResult, scope brokerStateScope, now time.Time) ([]rpc.TradeProposal, []thetaSuppression) {
	proposals, suppressions, _, _, _, _ := e.generateBook(ctx, policy, status, acct, pos, sources, marketEvents, scope, now)
	e.mergeSameContract(proposals)
	return proposals, suppressions
}

// generateBook is generate with the book's standing protection records: the
// held long options the engine skips as hedges are returned beside the
// proposals, so a consumer can show a hedge as what it is instead of nothing.
// The fourth value is the premium budget governor's status, nil while its
// bucket is not enabled; the fifth the mandate's forced-reduction status,
// nil while the constitution carries no [mandate]; the sixth the core
// sleeve's row status, nil while it carries no [mandate.core].
func (e *proposalEngine) generateBook(ctx context.Context, policy protectionPolicy, status rpc.ProtectionPolicyStatus, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, marketEvents *rpc.MarketEventsResult, scope brokerStateScope, now time.Time) ([]rpc.TradeProposal, []thetaSuppression, []rpc.OptionHedge, *rpc.TradeProposalBudgetStatus, *rpc.TradeProposalMandateStatus, *rpc.TradeProposalCoreStatus) {
	out, suppressions, hedges, budget, mandateStatus, coreStatus, _ := e.generateBookWithStrategies(ctx, policy, status, acct, pos, sources, marketEvents, scope, now)
	return out, suppressions, hedges, budget, mandateStatus, coreStatus
}

// generateBookWithStrategies is generateBook with a seventh value: every
// other register entry's row status, by id (core_rebalance.go).
func (e *proposalEngine) generateBookWithStrategies(ctx context.Context, policy protectionPolicy, status rpc.ProtectionPolicyStatus, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, marketEvents *rpc.MarketEventsResult, scope brokerStateScope, now time.Time) ([]rpc.TradeProposal, []thetaSuppression, []rpc.OptionHedge, *rpc.TradeProposalBudgetStatus, *rpc.TradeProposalMandateStatus, *rpc.TradeProposalCoreStatus, []rpc.TradeProposalCoreStatus) {
	var strategyStatus []rpc.TradeProposalCoreStatus
	var hedges []rpc.OptionHedge
	var out []rpc.TradeProposal
	var suppressions []thetaSuppression
	var budget *rpc.TradeProposalBudgetStatus
	var mandateStatus *rpc.TradeProposalMandateStatus
	var coreStatus *rpc.TradeProposalCoreStatus
	baseCcy := protectionCoverageBaseCurrency(pos)
	if policy.Buckets.ThetaHygiene.Enabled {
		for _, row := range pos.Options {
			p, ok, supp := thetaProposal(policy, status, row, sources, now)
			if ok {
				if rate, rateOK := positionBaseRate(row, baseCcy); rateOK && p.ThetaPerDay > 0 {
					base := p.ThetaPerDay * rate
					p.ThetaPerDayBase = &base
				}
				enrichProposalPositionContext(&p, row, acct)
				applyMarketEventFlagsToProposal(&p, marketEvents)
				if !e.isIgnored(scope, p.Key) {
					out = append(out, p)
				}
			} else if supp != nil {
				suppressions = append(suppressions, *supp)
			}
		}
	}
	if policy.Buckets.RiskReduction.Enabled {
		trims := e.riskReductionProposals(ctx, policy, status, acct, pos, sources, now)
		// Rule 12's trim of over-sized index protection shares the bucket
		// (proposal_hedge_trim.go).
		trims = append(trims, e.hedgeTrimProposals(ctx, policy, status, acct, pos, sources, now)...)
		for _, p := range trims {
			applyMarketEventFlagsToProposal(&p, marketEvents)
			if !e.isIgnored(scope, p.Key) {
				out = append(out, p)
			}
		}
	}
	if policy.Buckets.BudgetReduction.enabled() {
		rows, st := e.budgetReductionProposals(policy, status, e.resolveBudgetInput(acct, now), acct, pos, sources, marketEvents, scope, now)
		out = append(out, rows...)
		budget = st
	}
	// The mandate's forced reduction needs no bucket table: it runs whenever
	// the risk constitution carries [mandate] (mandate_reduction.go).
	if rows, st := e.mandateReductionProposals(policy, status, e.resolveMandateInput(ctx, policy, pos, scope, now), acct, pos, sources, marketEvents, now); st != nil {
		out = append(out, rows...)
		mandateStatus = st
	}
	// The core sleeve's monthly row needs no bucket table either: it runs
	// whenever the constitution carries [mandate.core] and the core is live
	// (core_rebalance.go).
	if rows, st := e.coreRebalanceProposals(ctx, policy, status, e.resolveCoreInput(ctx, scope, mandateStatus, out, now), sources, now); st != nil {
		out = append(out, rows...)
		coreStatus = st
	}
	// Every other live register entry's month is served the same way, one
	// row per entry and decision at most, after the core's.
	for _, in := range e.resolveStrategyInputs(ctx, scope, mandateStatus, out, now) {
		if rows, st := e.coreRebalanceProposals(ctx, policy, status, in, sources, now); st != nil {
			out = append(out, rows...)
			strategyStatus = append(strategyStatus, *st)
		}
	}
	if policy.Buckets.TrailingStop.Enabled {
		stockEnabled := true
		if e != nil && e.server != nil {
			stockEnabled = e.server.stockProtectionEnabled()
		}
		if policy.Buckets.TrailingStop.StockETF.Enabled {
			var exitBook protectiveExitBook
			coverPos, coverErr := pos, error(nil)
			if e != nil && e.server != nil {
				coverPos, coverErr = e.server.positionsWithPendingSoldCalls(ctx, pos, scope, &exitBook)
				if coverPos == nil {
					coverPos = pos
				}
			}
			for _, row := range pos.Stocks {
				trailSizing := e.stockTrailSizing(ctx, policy.Buckets.TrailingStop.StockETF, row, now)
				if p, ok := trailingStopStockProposal(policy, status, row, sources, now, stockEnabled, e.resolveRowMinTick(row), sharesCoveringShortOptions(coverPos, row), trailSizing); ok {
					enrichProtectiveStopProposal(&p, row, acct)
					enrichProposalPositionContext(&p, row, acct)
					applyMarketEventFlagsToProposal(&p, marketEvents)
					if coverErr != nil {
						proposalBlockWith(&p, []rpc.TradingBlocker{{
							Code:    previewUncoveredShortCode,
							Message: "Canary cannot tell whether these shares cover a pending short call: " + coverErr.Error(),
							Action:  "Refresh open orders and check the staging record before placing a stock stop.",
						}})
					}
					for _, b := range e.duplicateProtectiveBlockers(ctx, p, pos) {
						proposalBlock(&p, b.Code, b.Message)
					}
					if b, ok := e.protectiveExitRowBlocker(ctx, p, &exitBook); ok {
						proposalBlockWith(&p, []rpc.TradingBlocker{b})
					}
					if !e.isIgnored(scope, p.Key) {
						out = append(out, p)
					}
				}
			}
		}
		if policy.Buckets.TrailingStop.Options.Enabled {
			intents := directionalOptionIntents(policy.Buckets.TrailingStop.Options)
			strategyLegs, ambiguousStrategies := optionExitStrategyScope(pos, intents, now)
			rulebookPolicy := e.rulebookPolicy()
			// Every current strategy and every ambiguous underlying is one unit,
			// evaluated as one position; its legs never raise per-leg questions.
			units := optionExitUnitsFromBook(pos, strategyLegs, ambiguousStrategies)
			unitCovered := optionExitUnitCovered(units)
			var economicEvidence optionExitBookEvidence
			needEvidence := len(units) > 0
			for _, row := range pos.Options {
				purpose := optionExitPurpose(policy.Buckets.TrailingStop.Options, row, pos, strategyLegs, ambiguousStrategies, rulebookPolicy, now)
				if purpose != "unconfirmed" && row.Quantity > 0 && !unitCovered[row.ConID] {
					needEvidence = true
					break
				}
			}
			if needEvidence {
				// One complete book per refresh; independent exits and units
				// participate together in the same exposure calculation.
				economicEvidence = e.optionExitEvidence(ctx, pos, now)
			}
			for _, row := range pos.Options {
				if row.Quantity == 0 || unitCovered[row.ConID] {
					continue
				}
				intent := intents[row.ConID]
				purpose := optionExitPurpose(policy.Buckets.TrailingStop.Options, row, pos, strategyLegs, ambiguousStrategies, rulebookPolicy, now)
				exactRow := optionExitWithoutQuote(row)
				standalone := !strategyLegs[row.ConID] && !ambiguousStrategies[strings.ToUpper(strings.TrimSpace(row.Symbol))]
				rowEvidence := optionExitEvidenceAt(economicEvidence, e.clock())
				roleAllowed, economicRole := optionExitEconomicRole(row, rulebookPolicy, rowEvidence)
				if economicEvidence.Closed && e.optionExitPreviouslyProtection(row.ConID) {
					roleAllowed, economicRole = false, risk.IndexPutRoleProtection
				}
				// The standing index-put default is the fallback for an unmeasured
				// role. A complete current measurement of the whole book outranks
				// it: a put the book does not need as a hedge is a directional
				// position and is managed as one. No owner declaration is involved.
				measuredDirectional := purpose == "protection" && row.Right == "P" && rulebookPolicy.IsHedgeSymbol(row.Symbol) && roleAllowed && economicRole == risk.IndexPutRoleDirectional
				if measuredDirectional {
					purpose = "directional"
				}
				if purpose == "protection" {
					// Standing protection purpose is not a directional exit task.
					// Missing measurements remain source-health work; they do not
					// turn a retained hedge into a routine owner declaration. The
					// hedge is still a held fact: record it so it is visible.
					hedges = append(hedges, optionHedgeRecord(row, pos, rulebookPolicy, economicRole, economicEvidence, now))
					continue
				}
				intentCurrent := purpose == "directional"
				// Missing intent still creates review work, without spending a
				// broker quote request on a contract that cannot yet qualify.
				// The evaluator is told so; a quote that was never requested
				// is not reported as a quote failure.
				quoteRequested := intentCurrent && row.Quantity > 0 && !economicEvidence.Closed
				quoteFailure := ""
				if quoteRequested {
					exactRow, quoteFailure = e.optionExitExactQuote(ctx, row)
				}
				// The expiry window reads moneyness from this refresh's exact
				// book evidence only, and the profit trail resumes from the high
				// water its last published row carried.
				decision := evaluateOptionExitRow(policy.Buckets.TrailingStop.Options, exactRow, now, optionExitRowContext{
					directionalIntent: intentCurrent, standalone: standalone, roleAllowed: roleAllowed, quoteSkipped: !quoteRequested,
					lossExitPct: rulebookPolicy.ExitActLossPct, expiryCloseDTE: rulebookPolicy.RunwayActDTE,
					underlying: optionExitUnderlying(rowEvidence, row.ConID), highWater: e.legHighWater(optionExitTrailKey(row)),
				})
				if decision.Action == "" && len(decision.Blockers) == 0 {
					continue
				}
				minTick := 0.0
				if decision.Action == risk.OptionExitActionProfitTrail {
					minTick = e.resolveRowMinTick(exactRow)
				}
				if p, ok := optionExitProposal(policy, status, exactRow, sources, now, decision, economicRole, minTick, rulebookPolicy); ok {
					p.OptionExit.Intent = purpose
					if measuredDirectional {
						p.Details = append(p.Details, "Standing policy treats this index put as protection; current complete portfolio evidence classifies it as directional, which applies. Exact-contract quote, risk, and broker-write checks still apply.")
					} else if intentCurrent && optionExitIntentState(policy.Buckets.TrailingStop.Options, row.ConID, now) != "directional" {
						p.Details = append(p.Details, "Standing policy classifies this ordinary long call as directional; exact-contract quote, risk, and broker-write checks still apply.")
					}
					explainOptionExitEconomicBlocker(&p, rowEvidence)
					leadWithQuoteReadFailure(&p, quoteFailure, policy.Buckets.TrailingStop.Options)
					if rowEvidence.Fingerprint != "" {
						p.OptionExit.EconomicEvidence = &rpc.OptionExitEconomicEvidence{Scope: rowEvidence.Scope, Fingerprint: rowEvidence.Fingerprint, AsOf: rowEvidence.AsOf, PortfolioGeneration: rowEvidence.Generation, TerminalFingerprint: rowEvidence.TerminalFingerprint}
					}
					p.OptionExit.ExitManagement = "standalone"
					if !standalone {
						p.OptionExit.ExitManagement = "grouped_or_unresolved"
					} else if intentCurrent && intent.IndependentExit {
						p.OptionExit.ExitManagement = "independent"
						p.Details = append(p.Details, "Operator-approved independent exit for this exact contract; underlying exposure remains combined for review.")
					}
					if p.Trail != nil {
						p.ExecutionSemantics = buildProposalExecutionSemantics(p, "bid", decision.ReferencePrice, exactRow.PriceAt)
					}
					enrichProposalPositionContext(&p, exactRow, acct)
					applyMarketEventFlagsToProposal(&p, marketEvents)
					if decision.Action != "" {
						for _, b := range e.duplicateProtectiveBlockers(ctx, p, pos) {
							proposalBlock(&p, b.Code, b.Message)
						}
					}
					if !e.isIgnored(scope, p.Key) {
						setOptionExitReadiness(&p, rowEvidence.Closed)
						out = append(out, p)
					}
				}
			}
			out = append(out, e.unitExitProposals(ctx, policy, status, pos, sources, marketEvents, scope, now, economicEvidence, rulebookPolicy, units, rulebookPolicy.ExitActLossPct)...)
		}
	}
	// No row is a single-contract order for a leg of a held strategy,
	// whichever rule raised it (proposal_strategy_legs.go).
	holdStrategyLegs(out, pos, policy, now)
	// Theta hygiene, issuer trims and budget reductions net against working
	// broker orders like the exits and stops above. A shadow row never
	// previews, so it reads no order evidence.
	for i := range out {
		if proposalIsReduction(out[i]) && !out[i].Shadow {
			proposalBlockWith(&out[i], e.duplicateProtectiveBlockers(ctx, out[i], pos))
		}
	}
	// While [order_limits] misses a key the trading gate refuses every order
	// preview, so no row reads ready.
	if e != nil && e.server != nil {
		if limits := e.server.orderLimitsInForce(""); !limits.Complete {
			b := orderRiskLimitBlocker(limits, orderLimitsIncompleteError(limits))
			for i := range out {
				if !out[i].Shadow {
					proposalBlockWith(&out[i], []rpc.TradingBlocker{b})
				}
			}
		}
	}
	return out, suppressions, hedges, budget, mandateStatus, coreStatus, strategyStatus
}

// optionHedgeRecord describes one held long option the engine holds as
// protection. A hedge-listed put covers the book and carries the Rulebook's
// whole-book verdict; any other protection leg covers a stock of its own
// underlying, which is structural and needs no measurement.
func optionHedgeRecord(row rpc.PositionView, pos *rpc.PositionsResult, pol risk.RulebookPolicy, economicRole string, evidence optionExitBookEvidence, now time.Time) rpc.OptionHedge {
	secType := positionWireSecType(row.SecType)
	out := rpc.OptionHedge{
		Symbol:            strings.ToUpper(strings.TrimSpace(row.Symbol)),
		SecType:           secType,
		Contract:          proposalContractFromPosition(row, secType),
		Quantity:          row.Quantity,
		Purpose:           "protection",
		Role:              risk.IndexPutRoleProtection,
		RoleEvidence:      rpc.OptionHedgeEvidenceStructural,
		DTE:               optionExitDTE(row, now),
		Mark:              row.Mark,
		MarketValueBase:   cloneFloat64Ptr(row.MarketValueBase),
		MarketValuePctNLV: protectionCoverageMarketValuePct(row, pos),
	}
	if row.Multiplier > 0 && row.AvgCost > 0 {
		out.CostBasisPremium = row.AvgCost / float64(row.Multiplier)
	}
	indexPut := pol.IsHedgeSymbol(row.Symbol) && strings.EqualFold(strings.TrimSpace(row.Right), "P")
	switch {
	case indexPut:
		out.Covers = "book"
		switch {
		// The check is Canary's own work and asks nothing of the owner; the
		// sentence says so in plain words and names the standing rule that
		// applies meanwhile.
		case economicRole == risk.IndexPutRoleProtection:
			out.Role, out.RoleEvidence = risk.IndexPutRoleProtection, rpc.OptionHedgeEvidenceMeasured
			out.Detail = "Standing policy holds this index put as portfolio protection, and Canary's check of the whole book confirms it."
		case evidence.Closed:
			out.Role, out.RoleEvidence = risk.IndexPutRoleUnclassified, rpc.OptionHedgeEvidenceClosedMarket
			out.Detail = "Standing policy holds this index put as portfolio protection. Canary checks the whole book during the options session; the standing rule applies until then."
		default:
			out.Role, out.RoleEvidence = risk.IndexPutRoleUnclassified, rpc.OptionHedgeEvidenceUnmeasured
			out.Detail = "Standing policy holds this index put as portfolio protection. Canary's check of the whole book has not completed"
			if evidence.Failure != "" {
				out.Detail += " (" + evidence.Failure + ")"
			}
			out.Detail += "; the standing rule applies."
		}
	case pol.IsHedgeSymbol(row.Symbol):
		out.Covers = "book"
		out.Detail = "This index option covers a short stock position in the book."
	default:
		out.Covers = out.Symbol
		if strings.EqualFold(strings.TrimSpace(row.Right), "P") {
			out.Detail = "This put covers the long " + out.Symbol + " stock position."
		} else {
			out.Detail = "This call covers the short " + out.Symbol + " stock position."
		}
	}
	return out
}

func (e *proposalEngine) marketEventsSnapshot(ctx context.Context, pos *rpc.PositionsResult) *rpc.MarketEventsResult {
	if e == nil || e.server == nil {
		return nil
	}
	symbols := e.server.canonicalMarketEventSymbols(pos)
	if len(symbols) == 0 {
		return nil
	}
	eventsCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	res := e.server.marketEventsForSymbols(eventsCtx, symbols)
	return &res
}

func (e *proposalEngine) stockTrailSizing(ctx context.Context, cfg protectionTrailAssetPolicy, row rpc.PositionView, now time.Time) *rpc.TradeProposalTrailSizing {
	reference, source, refAt := trailingStopReference(row, trailActionForPosition(row.Quantity))
	vol := e.stockTrailVolatility(ctx, row, now)
	return buildStockTrailSizing(cfg, row, reference, source, refAt, vol, now)
}

func trailActionForPosition(qty float64) string {
	if qty < 0 {
		return rpc.OrderActionBuy
	}
	return rpc.OrderActionSell
}

func (e *proposalEngine) stockTrailVolatility(ctx context.Context, row rpc.PositionView, now time.Time) stockTrailVolatility {
	key := stockTrailVolatilityKey(row)
	if key == "" {
		return stockTrailVolatility{MissingReasons: []string{"volatility_symbol_missing"}}
	}
	e.mu.Lock()
	if e.trailVolCache != nil {
		if cached, ok := e.trailVolCache[key]; ok && now.Sub(cached.fetchedAt) < stockTrailVolatilityCacheTTL {
			e.mu.Unlock()
			return cached.value
		}
	}
	e.mu.Unlock()

	value := e.fetchStockTrailVolatility(ctx, row, now)
	e.mu.Lock()
	if e.trailVolCache == nil {
		e.trailVolCache = map[string]cachedStockTrailVolatility{}
	}
	e.trailVolCache[key] = cachedStockTrailVolatility{value: value, fetchedAt: now}
	e.mu.Unlock()
	return value
}

func (e *proposalEngine) fetchStockTrailVolatility(ctx context.Context, row rpc.PositionView, now time.Time) stockTrailVolatility {
	if e == nil || e.server == nil {
		return stockTrailVolatility{MissingReasons: []string{"volatility_daemon_unavailable"}}
	}
	c := e.server.gatewayConnector()
	if c == nil {
		return stockTrailVolatility{MissingReasons: []string{"volatility_gateway_unavailable"}}
	}
	fetchCtx, cancel := context.WithTimeout(ctx, stockTrailVolatilityTimeout)
	defer cancel()
	contractParams := proposalContractFromPosition(row, positionWireSecType(row.SecType))
	contract, _, _, err := normaliseStockQuoteContract(contractParams)
	var bars []ibkrlib.HistoricalBar
	if err == nil {
		bars, err = c.FetchHistoricalDailyBarsWithContract(fetchCtx, contract, stockTrailVolatilityDays, 0)
	}
	if err != nil {
		bars, err = c.FetchHistoricalDailyBars(fetchCtx, row.Symbol, stockTrailVolatilityDays, 0)
	}
	if err != nil {
		return stockTrailVolatility{MissingReasons: []string{"atr_14_unavailable", "history_unavailable"}}
	}
	atr := technicalATR(bars, 14)
	latest, ok := latestTechnicalBar(bars)
	if atr <= 0 || !ok || latest.Close <= 0 {
		return stockTrailVolatility{MissingReasons: []string{"atr_14_unavailable"}}
	}
	atrPct := atr / latest.Close * 100
	asOf := now
	if !latest.Time.IsZero() {
		asOf = latest.Time
	}
	return stockTrailVolatility{ATR14: &atr, ATRPct: &atrPct, AsOf: asOf}
}

func stockTrailVolatilityKey(row rpc.PositionView) string {
	if row.ConID != 0 {
		return "conid:" + strconv.Itoa(row.ConID)
	}
	symbol := strings.ToUpper(strings.TrimSpace(row.Symbol))
	if symbol == "" {
		return ""
	}
	return strings.Join([]string{
		"symbol",
		symbol,
		strings.ToUpper(strings.TrimSpace(row.Currency)),
		strings.ToUpper(strings.TrimSpace(row.Exchange)),
		strings.ToUpper(strings.TrimSpace(row.LocalSymbol)),
		strings.ToUpper(strings.TrimSpace(row.TradingClass)),
	}, ":")
}

func buildStockTrailSizing(cfg protectionTrailAssetPolicy, row rpc.PositionView, reference float64, source string, refAt time.Time, vol stockTrailVolatility, now time.Time) *rpc.TradeProposalTrailSizing {
	fallbackPct := cfg.FallbackPct
	if fallbackPct <= 0 {
		fallbackPct = 10
	}
	sizing := &rpc.TradeProposalTrailSizing{
		Method:            stockTrailSizingMethod,
		Version:           stockTrailSizingVersion,
		ReferenceSource:   source,
		ReferenceAsOf:     refAt,
		PolicyMinPct:      cfg.MinPct,
		PolicyDefaultPct:  cfg.DefaultPct,
		PolicyFallbackPct: fallbackPct,
		PolicyMaxPct:      cfg.MaxPct,
		ATRMultiplier:     new(stockTrailATRMultiplier),
		SpreadMultiplier:  new(stockTrailSpreadMultiplier),
		SpreadPct:         cloneFloat64Ptr(row.SpreadPct),
		MissingReasons:    append([]string(nil), vol.MissingReasons...),
		AsOf:              now,
	}
	if reference > 0 {
		sizing.ReferencePrice = new(reference)
	}
	if vol.ATR14 != nil && vol.ATRPct != nil && *vol.ATRPct > 0 {
		sizing.ATR14 = cloneFloat64Ptr(vol.ATR14)
		sizing.ATRPct = cloneFloat64Ptr(vol.ATRPct)
		sizing.AsOf = nonZeroTime(vol.AsOf, now)
		atrCandidate := *vol.ATRPct * stockTrailATRMultiplier
		sizing.ATRCandidatePct = new(atrCandidate)
	}
	if row.SpreadPct != nil && *row.SpreadPct > 0 {
		spreadFloor := *row.SpreadPct * stockTrailSpreadMultiplier
		sizing.SpreadFloorPct = new(spreadFloor)
	}
	chosen, selected := fallbackPct, "fallback"
	if sizing.ATRCandidatePct != nil {
		chosen, selected = cfg.DefaultPct, "policy_default"
		if *sizing.ATRCandidatePct > chosen {
			chosen, selected = *sizing.ATRCandidatePct, "atr"
		}
	}
	if sizing.SpreadFloorPct != nil && *sizing.SpreadFloorPct > chosen {
		chosen, selected = *sizing.SpreadFloorPct, "spread_floor"
	}
	if chosen < cfg.MinPct {
		chosen = cfg.MinPct
		selected = "policy_min"
	}
	if chosen > cfg.MaxPct {
		chosen = cfg.MaxPct
		sizing.Capped = true
	}
	sizing.ChosenPct = chosen
	sizing.SelectedBy = selected
	sizing.Fallback = selected == "fallback"
	if sizing.Fallback {
		sizing.DataQuality = "fallback"
		if len(sizing.MissingReasons) == 0 {
			sizing.MissingReasons = append(sizing.MissingReasons, "atr_14_unavailable")
		}
	} else if len(sizing.MissingReasons) > 0 {
		sizing.DataQuality = "partial"
	} else {
		sizing.DataQuality = "ok"
	}
	return sizing
}

func nonZeroTime(v, fallback time.Time) time.Time {
	if v.IsZero() {
		return fallback
	}
	return v
}

func (e *proposalEngine) regimeFingerprint(ctx context.Context) (rpc.Fingerprint, bool) {
	if e == nil || e.server == nil {
		return rpc.Fingerprint{}, false
	}
	regimeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	regime, err := e.server.handleRegimeSnapshot(regimeCtx, &rpc.Request{})
	if err != nil || regime == nil {
		return rpc.Fingerprint{}, false
	}
	fp := regime.Fingerprint
	if fp.Key == "" {
		fp = rpc.BuildRegimeFingerprint(regime)
	}
	return fp, fp.Key != ""
}

// thetaSuppression records a near-expiry option that cleared the DTE and dust
// floors but was deliberately NOT turned into a close proposal — almost always
// because it is intrinsic-dominated. It is journaled (not served) so the
// extrinsic floor can be calibrated against real holdings.
type thetaSuppression struct {
	Key     string
	Reason  string
	Message string
}

// thetaProposal evaluates one held option for theta hygiene. It returns at most
// one of: a proposal (ok=true; possibly State=Blocked with a remediation
// blocker) or a suppression record to journal. Theta only erodes EXTRINSIC
// (time) value, so the materiality test is the extrinsic share of the premium —
// not absolute dollar theta, which merely scales with position size and price.
func thetaProposal(policy protectionPolicy, status rpc.ProtectionPolicyStatus, row rpc.PositionView, sources rpc.TradeProposalSourceFingerprints, now time.Time) (rpc.TradeProposal, bool, *thetaSuppression) {
	if !strings.EqualFold(row.SecType, "OPTION") && !strings.EqualFold(row.SecType, "OPT") || row.Quantity == 0 || row.Theta == nil {
		return rpc.TradeProposal{}, false, nil
	}
	dte, ok := optionDTE(row.Expiry, now)
	if !ok || dte > policy.Buckets.ThetaHygiene.MaxDTE {
		return rpc.TradeProposal{}, false, nil
	}
	mult := float64(max(row.Multiplier, 1))
	qtyAbs := math.Abs(row.Quantity)
	thetaPerDay := math.Abs(*row.Theta * row.Quantity * mult)
	// Dust floor: cheaply skip trivially small positions before the extrinsic
	// math. This is NOT the materiality gate (see protectionThetaPolicy).
	if thetaPerDay < policy.Buckets.ThetaHygiene.MinAbsThetaPerDay {
		return rpc.TradeProposal{}, false, nil
	}

	qty := int(math.Ceil(qtyAbs))
	action := rpc.OrderActionSell
	if row.Quantity < 0 {
		action = rpc.OrderActionBuy
	}

	// Extrinsic decomposition from fields already on the row. If the
	// underlying spot or a usable mark is missing or the row is stale, we
	// cannot separate intrinsic from time value and therefore cannot assert
	// the close is non-destructive. Surface a blocked row with remediation
	// rather than silently dropping what was previously a visible proposal.
	mark := row.Mark
	if mark <= 0 {
		mark = row.ValuationMark
	}
	if row.Underlying == nil || mark <= 0 || row.Stale {
		p := baseProposal(policy, status, sources, now, rpc.TradeProposalBucketThetaHygiene, row, action, qty, rpc.OrderPositionEffectClose, fmt.Sprintf("option expires in %d DTE; time-value at risk is unknown without a fresh quote", dte))
		p.ThetaPerDay = thetaPerDay
		p.Score = thetaPerDay
		p.Details = []string{fmt.Sprintf("dte=%d", dte)}
		p.State = rpc.TradeProposalStateBlocked
		p.Blockers = []rpc.TradingBlocker{{Code: "extrinsic_uncomputable", Message: "underlying spot or option mark is unavailable or stale; refresh during 09:30-16:00 ET so the Greeks and underlying tick are present before assessing theta hygiene"}}
		return p, true, nil
	}

	intrinsicPerShare := optionIntrinsicPerShare(row.Right, *row.Underlying, row.Strike)
	extrinsicPerShare := mark - intrinsicPerShare
	extrinsicPctOfMark := extrinsicPerShare / mark * 100
	if extrinsicPerShare <= 0 || extrinsicPctOfMark < policy.Buckets.ThetaHygiene.MinExtrinsicPctOfMark {
		// Intrinsic-dominated (or a stale mark sitting below intrinsic).
		// Closing forfeits intrinsic value and delta exposure to "save" a
		// decay that is mostly not at risk; theta hygiene does not apply. This
		// is also the correct outcome for a SHORT option whose extrinsic has
		// already decayed away — there is no time value left to harvest by
		// buying it back. Suppress and journal for floor calibration.
		key := proposalKey(rpc.TradeProposalBucketThetaHygiene, proposalContractFromPosition(row, positionWireSecType(row.SecType)), action)
		msg := fmt.Sprintf("%s suppressed reason=intrinsic_dominated extrinsic_pct=%.1f dte=%d theta_per_day=%.0f qty=%.0f", strings.ToUpper(strings.TrimSpace(row.Symbol)), extrinsicPctOfMark, dte, thetaPerDay, row.Quantity)
		return rpc.TradeProposal{}, false, &thetaSuppression{Key: key, Reason: "intrinsic_dominated", Message: msg}
	}

	// Genuine time-value bleed. Rank by the forfeitable extrinsic dollars over
	// the remaining life — bounded by projected decay so a thin-theta leg
	// cannot out-rank a fast-decaying near-expiry one. Absolute dollar theta is
	// kept only as the rendered headline (counts/CLI/SPA), never as the rank.
	extrinsicTotal := extrinsicPerShare * qtyAbs * mult
	extrinsicAtRisk := math.Min(extrinsicTotal, thetaPerDay*float64(max(dte, 1)))
	thetaPctOfExtrinsic := math.Abs(*row.Theta) / extrinsicPerShare * 100

	p := baseProposal(policy, status, sources, now, rpc.TradeProposalBucketThetaHygiene, row, action, qty, rpc.OrderPositionEffectClose, fmt.Sprintf("%.0f%% of premium is time value decaying into %d DTE; ~$%.0f extrinsic at risk (intrinsic value and delta are unaffected)", extrinsicPctOfMark, dte, extrinsicAtRisk))
	p.ThetaPerDay = thetaPerDay
	p.Score = extrinsicAtRisk
	p.Details = []string{
		fmt.Sprintf("dte=%d", dte),
		fmt.Sprintf("extrinsic_pct=%.0f", extrinsicPctOfMark),
		fmt.Sprintf("extrinsic_at_risk=%.0f", extrinsicAtRisk),
		fmt.Sprintf("theta_pct_extrinsic=%.0f", thetaPctOfExtrinsic),
	}
	// Transaction-cost guard. row.SpreadPct is never populated for option legs
	// (only the stock-quote enrichment path sets it), so compute the spread
	// from the option's own bid/ask: a close that crosses a spread wider than
	// policy can cost more than the extrinsic it would save.
	if spreadPct, ok := optionSpreadPct(row); ok && spreadPct > policy.Buckets.ThetaHygiene.MaxSpreadPctOfMid {
		p.State = rpc.TradeProposalStateBlocked
		p.Blockers = []rpc.TradingBlocker{{Code: "wide_spread", Message: fmt.Sprintf("option spread %.1f%% exceeds policy max %.1f%% of mid; the round-trip exit cost likely exceeds the extrinsic this would save", spreadPct, policy.Buckets.ThetaHygiene.MaxSpreadPctOfMid)}}
	}
	return p, true, nil
}

// optionIntrinsicPerShare is the per-share in-the-money amount; 0 for an
// out-of-the-money option or an unrecognized right.
func optionIntrinsicPerShare(right string, underlying, strike float64) float64 {
	switch strings.ToUpper(strings.TrimSpace(right)) {
	case "C", "CALL":
		return math.Max(0, underlying-strike)
	case "P", "PUT":
		return math.Max(0, strike-underlying)
	default:
		return 0
	}
}

// optionSpreadPct is the bid/ask spread as a percentage of mid, computed from
// the option leg's own quote. Returns ok=false when the quote is missing or
// crossed/locked.
func optionSpreadPct(row rpc.PositionView) (float64, bool) {
	if row.OptionBid == nil || row.OptionAsk == nil {
		return 0, false
	}
	bid, ask := *row.OptionBid, *row.OptionAsk
	mid := (bid + ask) / 2
	if mid <= 0 || ask < bid {
		return 0, false
	}
	return (ask - bid) / mid * 100, true
}

// stockStopCoverCode blocks a stock stop row whose every share covers a
// short option.
const stockStopCoverCode = "shares_cover_short_options"

func trailingStopStockProposal(policy protectionPolicy, status rpc.ProtectionPolicyStatus, row rpc.PositionView, sources rpc.TradeProposalSourceFingerprints, now time.Time, stockProtectionEnabled bool, minTick float64, covering float64, sizingInput ...*rpc.TradeProposalTrailSizing) (rpc.TradeProposal, bool) {
	secType := strings.ToUpper(strings.TrimSpace(row.SecType))
	if secType != rpc.SecTypeStock && secType != "STK" && secType != "ETF" || row.Quantity == 0 {
		return rpc.TradeProposal{}, false
	}
	cfg := policy.Buckets.TrailingStop.StockETF
	qty, fractionalRemainder := closeReduceQuantity(row.Quantity)
	if qty == 0 {
		return rpc.TradeProposal{}, false
	}
	// Shares that cover a short option stay out of the stop: sold on a
	// trigger, they would leave the option uncovered. covering comes from
	// sharesCoveringShortOptions; a line it covers whole gets a blocked row
	// that says so instead of no row.
	effect, fullyCovered := rpc.OrderPositionEffectClose, false
	if covering > 0 {
		if free, _ := closeReduceQuantity(math.Abs(row.Quantity) - covering); free >= 1 {
			qty, fractionalRemainder, effect = free, 0, rpc.OrderPositionEffectReduce
		} else {
			fullyCovered = true
		}
	}
	action := rpc.OrderActionSell
	if row.Quantity < 0 {
		action = rpc.OrderActionBuy
	}
	reference, refSource, refAt := trailingStopReference(row, action)
	if reference <= 0 && stockPositionLooksInactive(row) {
		return rpc.TradeProposal{}, false
	}
	sizing := firstStockTrailSizing(sizingInput)
	if sizing == nil {
		sizing = buildStockTrailSizing(cfg, row, reference, refSource, refAt, stockTrailVolatility{MissingReasons: []string{"atr_14_unavailable"}}, now)
	}
	trailPct := cfg.DefaultPct
	if sizing.ChosenPct > 0 {
		trailPct = sizing.ChosenPct
	}
	p := baseProposal(policy, status, sources, now, rpc.TradeProposalBucketTrailingStop, row, action, qty, effect, fmt.Sprintf("broker-side trailing stop at %.1f%% below/above the instrument price", trailPct))
	p.Contract.MinTick = minTick
	if covering > 0 {
		kind := "calls"
		if row.Quantity < 0 {
			kind = "puts"
		}
		if fullyCovered {
			proposalBlock(&p, stockStopCoverCode, fmt.Sprintf("all %.4g shares of %s cover short %s; a stop on them would leave the %s uncovered, so none is proposed", math.Abs(row.Quantity), p.Symbol, kind, kind))
		} else {
			p.Details = append(p.Details, fmt.Sprintf("%.4g of the %.4g shares cover short %s and are left out of this stop; sold on a trigger they would leave the %s uncovered", covering, math.Abs(row.Quantity), kind, kind))
		}
	}
	p.TIF = policy.Buckets.TrailingStop.effectiveTIF()
	if fractionalRemainder > 0 {
		p.Details = append(p.Details, fmt.Sprintf("fractional %.4g shares stay unprotected under the integer order path", fractionalRemainder))
	}
	applyTrailToProposal(&p, cfg.OrderType, trailPct, reference, action, cfg.LimitOffsetAbs)
	completeTrailSizingFromProposal(sizing, p.Trail)
	p.TrailSizing = sizing
	p.TriggerMethod = rpc.OrderTriggerMethodLast
	p.Score = math.Abs(row.MarketValue)
	p.Details = append(p.Details, trailingStopTrailDetail(trailPct, p.Trail, p.Contract.Currency))
	if detail := trailingStopSizingDetail(p.TrailSizing); detail != "" {
		p.Details = append(p.Details, detail)
	}
	p.Details = append(p.Details, trailingStopTIFDetail(p.TIF, false))
	enrichProtectiveStopProposal(&p, row, nil)
	if !stockProtectionEnabled {
		proposalBlock(&p, "stock_protection_disabled", "stock/ETF protection is disabled in platform settings")
	}
	if reference <= 0 {
		proposalBlock(&p, "missing_reference_price", "stock/ETF trailing stop requires bid/ask or a positive portfolio mark")
	}
	// 23/5 mixed-mark policy: do not seed a stock/ETF trailing stop from a
	// thin overnight quote. The clock decides, not the last trade's phase: a
	// stock that has not traded tonight still carries its after-hours trade
	// while its bid and ask are the night's. The 20:00 pause, weekends and
	// holidays are not the night session and keep the rule they had; outside
	// the calendar Canary holds the phase is unknown and nothing is blocked.
	if overnightUSStock(row, now) {
		proposalBlock(&p, "overnight_stock_quote", "stock/ETF trailing stop is not seeded from an overnight (23/5) quote; wait for regular or extended-hours liquidity")
	}
	if row.SpreadPct != nil && *row.SpreadPct > cfg.MaxSpreadPctOfMid {
		proposalBlock(&p, "wide_spread", fmt.Sprintf("stock/ETF spread %.1f%% exceeds policy max %.1f%% of mid", *row.SpreadPct, cfg.MaxSpreadPctOfMid))
	}
	return p, true
}

func firstStockTrailSizing(in []*rpc.TradeProposalTrailSizing) *rpc.TradeProposalTrailSizing {
	if len(in) == 0 {
		return nil
	}
	return cloneTrailSizing(in[0])
}

// optionExitProposal turns one exact-contract decision into its row. The loss
// exit, the expiry close and the profit take are full DAY patient limit
// closes; the profit trail is a DAY TRAIL LIMIT measured from its high water;
// anything unmeasured or held back is a blocked review row. The Rulebook
// supplies the loss line and the expiry act level.
func optionExitProposal(policy protectionPolicy, status rpc.ProtectionPolicyStatus, row rpc.PositionView, sources rpc.TradeProposalSourceFingerprints, now time.Time, decision risk.OptionExitDecision, economicRole string, minTick float64, rulebook risk.RulebookPolicy) (rpc.TradeProposal, bool) {
	if !strings.EqualFold(row.SecType, "OPTION") && !strings.EqualFold(row.SecType, "OPT") || row.Quantity == 0 {
		return rpc.TradeProposal{}, false
	}
	cfg := policy.Buckets.TrailingStop.Options
	lossExitPct := rulebook.ExitActLossPct
	dte := optionExitDTE(row, now)
	qty, remainder := 0, 0.0
	if !math.IsNaN(row.Quantity) && !math.IsInf(row.Quantity, 0) {
		qty, remainder = closeReduceQuantity(row.Quantity)
	}
	bucket, reason := rpc.TradeProposalBucketOptionExitReview,
		"option exit needs review; current intent or exact-contract evidence is incomplete"
	switch decision.Action {
	case risk.OptionExitActionLoss:
		bucket = rpc.TradeProposalBucketOptionLossExit
		reason = fmt.Sprintf("fresh executable bid is %.1f%% below cost; Rulebook exits the full directional option at %.1f%% loss", math.Abs(decision.ReturnPct), lossExitPct)
	case risk.OptionExitActionExpiryClose:
		bucket = rpc.TradeProposalBucketOptionExpiryClose
		reason = fmt.Sprintf("in-the-money long option, %d days to expiry; closing avoids exercise at expiry", dte)
	case risk.OptionExitActionProfitTrail:
		bucket = rpc.TradeProposalBucketTrailingStop
		reason = fmt.Sprintf("directional option gained %.1f%% versus cost; profit trail armed at %.1f%%", decision.ReturnPct, cfg.ProfitArmGainPct)
		if decision.HighWater > decision.ReferencePrice {
			reason += fmt.Sprintf(" trails from its high water of %.2f", decision.HighWater)
		}
	case risk.OptionExitActionProfitTake:
		// The take shares the trail's bucket and key, so the next refresh
		// carries the same high water whichever of the two was published.
		bucket = rpc.TradeProposalBucketTrailingStop
		reason = fmt.Sprintf("profit trail from the high water of %.2f was hit", decision.HighWater)
	default:
		if decision.Measured {
			reason = optionExitHeldReason(decision, cfg, dte)
		}
	}
	action := rpc.OrderActionSell
	if row.Quantity < 0 {
		action = rpc.OrderActionBuy
	}
	p := baseProposal(policy, status, sources, now, bucket, row, action, qty, rpc.OrderPositionEffectClose, reason)
	p.Contract.MinTick = minTick
	p.TIF = cfg.effectiveTIF()
	p.LimitPrice = nil
	p.Score = math.Abs(row.MarketValue)
	p.OptionExit = &rpc.TradeProposalOptionExit{
		Kind: nonEmptyString(decision.Action, "review"), Intent: optionExitIntentState(cfg, row.ConID, now), EconomicRole: economicRole,
		DTE: dte, MinDTE: cfg.MinDTE, ExpiryCloseDTE: rulebook.RunwayActDTE, LossExitPct: lossExitPct, ProfitArmGainPct: cfg.ProfitArmGainPct,
		LockedGainPct: cfg.LockedGainPct, ProfitTrailPct: cfg.DefaultPct, MinTrailPct: cfg.MinPct,
		MaxTrailPct: cfg.MaxPct, MaxSpreadPctOfMid: cfg.MaxSpreadPctOfMid, MinTrailAbs: cfg.MinTrailAbs,
		SpreadMultiple: cfg.SpreadMultiple, Method: "fresh_bid_vs_multiplier_adjusted_cost",
	}
	if positiveFinite(decision.CostPremium) {
		p.OptionExit.CostBasisPremium = cloneFloat64Ptr(&decision.CostPremium)
	}
	if positiveFinite(decision.ReferencePrice) {
		p.OptionExit.ReferencePrice = cloneFloat64Ptr(&decision.ReferencePrice)
		// A held row was measured; only an unmeasured one has no return.
		if decision.Action != "" || decision.Measured {
			p.OptionExit.ReturnPct = cloneFloat64Ptr(&decision.ReturnPct)
		}
	}
	if positiveFinite(decision.Underlying) {
		p.OptionExit.UnderlyingPrice = cloneFloat64Ptr(&decision.Underlying)
	}
	if positiveFinite(decision.HighWater) {
		p.OptionExit.HighWaterPerShare = cloneFloat64Ptr(&decision.HighWater)
	}
	if remainder > 0 || qty <= 0 {
		optionExitBlock(&p, "whole_contract_quantity_required", "option exits require a positive whole-contract position quantity")
	}
	for _, code := range decision.Blockers {
		optionExitBlock(&p, code, optionExitBlockerMessage(code, cfg))
	}
	if decision.Action == "" {
		// A measured row held back by a later rule names that rule; only an
		// unmeasured row reports incomplete evidence.
		if !decision.Measured {
			optionExitBlock(&p, "option_exit_measurement_unavailable", "exact-contract option exit evidence is incomplete; no threshold or order may be inferred")
		}
		p.LimitPrice = nil
		return p, true
	}
	switch decision.Action {
	case risk.OptionExitActionLoss:
		p.Details = append(p.Details,
			fmt.Sprintf("rulebook_loss_exit=%.1f%% from multiplier-adjusted cost on fresh bid", lossExitPct),
			"order=DAY patient midpoint limit; may remain unfilled; no resting loss stop and no overnight loss guarantee")
		return p, true
	case risk.OptionExitActionExpiryClose:
		right := "call"
		if strings.EqualFold(strings.TrimSpace(row.Right), "P") {
			right = "put"
		}
		p.Details = append(p.Details,
			fmt.Sprintf("expiry_close: %s strike %g, underlying %.2f from the exact-contract risk receipt; %d DTE, at or below the Rulebook expiry act level of %d", right, row.Strike, decision.Underlying, dte, rulebook.RunwayActDTE),
			"order=DAY patient midpoint limit; may remain unfilled, and an unfilled in-the-money option can still be exercised at expiry")
		return p, true
	case risk.OptionExitActionProfitTake:
		p.Details = append(p.Details,
			fmt.Sprintf("profit_trail: high_water=%.2f trail=%.2f (%.1f%%) stop=%.2f locks %+.1f%% over cost; the fresh bid %.2f is at or below the stop", decision.HighWater, decision.TrailAmount, decision.TrailPct, decision.InitialStop, decision.InitialLockPct, decision.ReferencePrice),
			"order=DAY patient midpoint limit close, because a broker trail placed now would trigger on arrival; may remain unfilled")
		return p, true
	}

	// The trail's distance, native percentage and initial stop are measured
	// from its high water, the fresh bid unless a higher mark was carried.
	trailRef := decision.HighWater
	if !positiveFinite(trailRef) {
		trailRef = decision.ReferencePrice
	}
	trailAmount := ceilPriceToTick(decision.TrailAmount, trailMinimumTick(p.Contract, trailRef))
	chosenPct := 0.0
	if trailRef > 0 {
		chosenPct = trailAmount / trailRef * 100
	}
	applyNativeTrailPercentToProposal(&p, cfg.OrderType, chosenPct, trailAmount, trailRef, rpc.OrderActionSell, cfg.LimitOffsetAbs)
	initialLockPct := 0.0
	if decision.CostPremium > 0 && p.Trail != nil {
		initialLockPct = (p.Trail.InitialStopPrice/decision.CostPremium - 1) * 100
		p.OptionExit.InitialLockedGainPct = cloneFloat64Ptr(&initialLockPct)
	}
	if p.Trail == nil || !risk.OptionExitLockedGainMet(decision.CostPremium, p.Trail.InitialStopPrice, cfg.LockedGainPct) {
		optionExitBlock(&p, "option_trail_locked_gain_not_met", fmt.Sprintf("rounded initial stop must retain at least %.1f%% over cost; wider spread/tick floors cannot weaken that invariant", cfg.LockedGainPct))
	}
	if !risk.OptionExitTrailPctWithinBounds(trailRef, trailAmount, cfg.MinPct, cfg.MaxPct) {
		optionExitBlock(&p, "option_trail_outside_policy_bounds", fmt.Sprintf("rounded premium trail must stay within the %.1f%% to %.1f%% approved range", cfg.MinPct, cfg.MaxPct))
	}
	referenceSource := "bid"
	if trailRef > decision.ReferencePrice {
		referenceSource = "high_water"
	}
	p.TrailSizing = &rpc.TradeProposalTrailSizing{
		Method: "option-profit-lock-v1", Version: "option-profit-lock-v1", SelectedBy: optionTrailSelectedBy(cfg, decision),
		ReferencePrice: cloneFloat64Ptr(&trailRef), ReferenceSource: referenceSource, ReferenceAsOf: row.PriceAt,
		PolicyMinPct: cfg.MinPct, PolicyDefaultPct: cfg.DefaultPct, PolicyMaxPct: cfg.MaxPct,
		ChosenPct: chosenPct, ChosenAmount: cloneFloat64Ptr(&trailAmount), InitialStopPrice: cloneFloat64Ptr(&p.Trail.InitialStopPrice),
		SpreadPct: cloneFloat64Ptr(&decision.SpreadPctOfMid), SpreadMultiplier: cloneFloat64Ptr(&cfg.SpreadMultiple), AsOf: now,
	}
	p.Details = append(p.Details,
		trailingStopPremiumTrailDetail(chosenPct, p.Trail, p.Contract.Currency),
		fmt.Sprintf("profit_arm=+%.1f%% locked_gain>=+%.1f%% initial=+%.1f%%", cfg.ProfitArmGainPct, cfg.LockedGainPct, initialLockPct),
		trailingStopTIFDetail(p.TIF, true))
	if referenceSource == "high_water" {
		p.Details = append(p.Details, fmt.Sprintf("high_water=%.2f carried from the last published row (fresh bid %.2f); it resets when the cost basis or quantity changes, when a refresh cannot measure this option, and on a daemon restart", trailRef, decision.ReferencePrice))
	}
	return p, true
}

// optionExitHeldReason explains a measured row that a later rule holds back:
// the profit trail below its DTE floor, or an expiry window whose moneyness
// cannot be read.
func optionExitHeldReason(decision risk.OptionExitDecision, cfg protectionTrailOptionPolicy, dte int) string {
	switch {
	case slices.Contains(decision.Blockers, "option_expiry_underlying_unavailable"):
		return fmt.Sprintf("option is %d days from expiry and its underlying price is unavailable; Canary cannot tell whether it is in the money", dte)
	case slices.Contains(decision.Blockers, "option_exit_min_dte"):
		return fmt.Sprintf("directional option is %+.1f%% versus cost; the profit trail needs at least %d DTE (%d left) while the loss exit still applies until expiry", decision.ReturnPct, cfg.MinDTE, dte)
	default:
		return "option exit needs review; current intent or exact-contract evidence is incomplete"
	}
}

// applyNativeTrailPercentToProposal sends the option profit-lock distance as
// IBKR's broker-managed percentage trail. initialAmount is the exact-tick
// activation distance used to seed and verify the initial stop; it is not sent
// as a second trail field because IBKR requires amount xor percentage.
func applyNativeTrailPercentToProposal(p *rpc.TradeProposal, orderType string, pct, initialAmount, reference float64, action string, limitOffset float64) {
	if p == nil {
		return
	}
	p.OrderType = strings.ToUpper(strings.TrimSpace(orderType))
	p.Trail = &rpc.OrderTrailSpec{
		Basis:            rpc.OrderTrailBasisInstrumentPrice,
		OffsetType:       rpc.OrderTrailOffsetPercent,
		TrailingPercent:  cloneFloat64Ptr(&pct),
		InitialStopPrice: trailingStopInitialPriceForContract(action, reference, initialAmount, p.Contract),
	}
	if strings.EqualFold(p.OrderType, rpc.OrderTypeTRAILLIMIT) && limitOffset > 0 {
		p.Trail.LimitOffset = cloneFloat64Ptr(&limitOffset)
	}
	p.LimitPrice = nil
}

func applyTrailToProposal(p *rpc.TradeProposal, orderType string, pct, reference float64, action string, limitOffset float64) {
	if p == nil {
		return
	}
	p.OrderType = strings.ToUpper(strings.TrimSpace(orderType))
	if p.OrderType == "" {
		p.OrderType = rpc.OrderTypeTRAIL
	}
	trail := &rpc.OrderTrailSpec{
		Basis:      rpc.OrderTrailBasisInstrumentPrice,
		OffsetType: rpc.OrderTrailOffsetPercent,
	}
	if reference > 0 {
		amount := ceilPriceToTick(reference*pct/100, trailMinimumTick(p.Contract, reference))
		trail.OffsetType = rpc.OrderTrailOffsetAmount
		trail.TrailingAmount = cloneFloat64Ptr(&amount)
		trail.InitialStopPrice = trailingStopInitialPriceForContract(action, reference, amount, p.Contract)
	} else {
		trail.TrailingPercent = cloneFloat64Ptr(&pct)
	}
	if strings.EqualFold(p.OrderType, rpc.OrderTypeTRAILLIMIT) && limitOffset > 0 {
		trail.LimitOffset = cloneFloat64Ptr(&limitOffset)
	}
	p.Trail = trail
	if isTrailOrderType(p.OrderType) {
		p.LimitPrice = nil
	}
}

func trailingStopTrailDetail(pct float64, trail *rpc.OrderTrailSpec, currency string) string {
	return trailingStopTrailDetailWithLabel("trail", pct, trail, currency)
}

func trailingStopPremiumTrailDetail(pct float64, trail *rpc.OrderTrailSpec, currency string) string {
	return trailingStopTrailDetailWithLabel("premium trail", pct, trail, currency)
}

func trailingStopTrailDetailWithLabel(label string, pct float64, trail *rpc.OrderTrailSpec, currency string) string {
	if trail != nil && trail.TrailingAmount != nil {
		unit := strings.ToUpper(strings.TrimSpace(currency))
		if unit == "" {
			unit = "currency"
		}
		return fmt.Sprintf("%s=%.1f%% initial -> fixed %.2f %s broker trail", label, pct, *trail.TrailingAmount, unit)
	}
	return fmt.Sprintf("%s=%.1f%%", label, pct)
}

func trailingStopReference(row rpc.PositionView, action string) (float64, string, time.Time) {
	at := row.QuotePriceAt
	if at.IsZero() {
		at = row.PriceAt
	}
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		if row.Ask != nil && *row.Ask > 0 {
			return *row.Ask, "ask", at
		}
	} else if row.Bid != nil && *row.Bid > 0 {
		return *row.Bid, "bid", at
	}
	if row.QuotePrice != nil && *row.QuotePrice > 0 {
		source := strings.TrimSpace(row.QuotePriceSource)
		if source == "" {
			source = "quote_price"
		}
		return *row.QuotePrice, source, row.QuotePriceAt
	}
	if row.Mark > 0 {
		return row.Mark, "mark", row.PriceAt
	}
	if row.ValuationMark > 0 {
		return row.ValuationMark, "valuation_mark", row.PriceAt
	}
	return 0, "", time.Time{}
}

func completeTrailSizingFromProposal(sizing *rpc.TradeProposalTrailSizing, trail *rpc.OrderTrailSpec) {
	if sizing == nil || trail == nil {
		return
	}
	sizing.ChosenAmount = cloneFloat64Ptr(trail.TrailingAmount)
	if trail.InitialStopPrice > 0 {
		sizing.InitialStopPrice = new(trail.InitialStopPrice)
	}
}

func trailingStopSizingDetail(sizing *rpc.TradeProposalTrailSizing) string {
	if sizing == nil {
		return ""
	}
	if sizing.Fallback {
		fallbackPct := sizing.PolicyFallbackPct
		if fallbackPct <= 0 {
			fallbackPct = sizing.ChosenPct
		}
		return fmt.Sprintf("trail_sizing=fallback %.1f%%: ATR unavailable, %.1f%% policy fallback used", sizing.ChosenPct, fallbackPct)
	}
	if sizing.Capped {
		return fmt.Sprintf("trail_sizing=%s %.1f%% capped at policy max %.1f%%", sizing.SelectedBy, sizing.ChosenPct, sizing.PolicyMaxPct)
	}
	if sizing.SelectedBy != "" {
		return fmt.Sprintf("trail_sizing=%s %.1f%%", sizing.SelectedBy, sizing.ChosenPct)
	}
	return ""
}

func stockPositionLooksInactive(row rpc.PositionView) bool {
	return row.Mark <= 0 &&
		row.ValuationMark <= 0 &&
		row.MarketValue == 0 &&
		(row.QuotePrice == nil || *row.QuotePrice <= 0) &&
		(row.Bid == nil || *row.Bid <= 0) &&
		(row.Ask == nil || *row.Ask <= 0)
}

func optionTrailReference(row rpc.PositionView, action string) (reference float64, spreadAbs float64, ok bool) {
	if row.OptionBid == nil || row.OptionAsk == nil || *row.OptionBid <= 0 || *row.OptionAsk <= 0 || *row.OptionAsk < *row.OptionBid {
		return 0, 0, false
	}
	spreadAbs = *row.OptionAsk - *row.OptionBid
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		return *row.OptionAsk, spreadAbs, true
	}
	return *row.OptionBid, spreadAbs, true
}

func directionalOptionIntents(cfg protectionTrailOptionPolicy) map[int]protectionOptionDirectionalIntent {
	out := make(map[int]protectionOptionDirectionalIntent, len(cfg.DirectionalIntents))
	for _, intent := range cfg.DirectionalIntents {
		if intent.ConID > 0 {
			out[intent.ConID] = intent
		}
	}
	return out
}

// optionExitPurpose applies standing policy only to an ordinary, ungrouped
// contract with no exact override. An expired override remains an exception;
// defaults cannot silently renew it or dissolve a strategy.
func optionExitPurpose(cfg protectionTrailOptionPolicy, row rpc.PositionView, pos *rpc.PositionsResult, legs map[int]bool, ambiguous map[string]bool, pol risk.RulebookPolicy, now time.Time) string {
	for _, intent := range cfg.DirectionalIntents {
		if intent.ConID == row.ConID && row.ConID > 0 {
			return optionExitIntentState(cfg, row.ConID, now)
		}
	}
	contract, valid := optionExitContract(row)
	if !valid || contract.SecType != "OPT" || row.Quantity <= 0 || row.Multiplier != 100 || legs[row.ConID] || ambiguous[normSym(row.Symbol)] || pos == nil {
		return "unconfirmed"
	}
	if cfg.DefaultIndexPutsProtection && row.Right == "P" && pol.IsHedgeSymbol(row.Symbol) {
		return "protection"
	}
	if cfg.DefaultLongCallsDirectional && (row.Right == "C" || row.Right == "P") {
		// A long option is a hedge only where there is something it can cover:
		// a call over a short stock of its own underlying, a put over a long
		// stock of its own underlying, or, for an index option, such a stock
		// anywhere in the book. A holding elsewhere is unrelated exposure and
		// does not turn every long option into an open question. A short
		// option of the same underlying is already a spread or an ambiguous
		// set above. An invalid quantity anywhere leaves the book
		// unclassifiable. Hedge-listed puts were classified above when the
		// protection default is on; with it off they follow the same rule.
		if !optionExitBookQuantitiesValid(pos) {
			return "unconfirmed"
		}
		if optionExitCallHedge(row, pos, pol) || optionExitPutHedge(row, pos, pol) {
			return "protection"
		}
		return "directional"
	}
	return "unconfirmed"
}

// optionExitBookQuantitiesValid reports whether every held quantity is a
// number; a NaN or infinite quantity anywhere leaves the book unclassifiable.
func optionExitBookQuantitiesValid(pos *rpc.PositionsResult) bool {
	for _, holdings := range [][]rpc.PositionView{pos.Stocks, pos.Options} {
		for _, holding := range holdings {
			if math.IsNaN(holding.Quantity) || math.IsInf(holding.Quantity, 0) {
				return false
			}
		}
	}
	return true
}

// optionExitStrategyScope preserves confirmed or unresolved strategy membership.
// An inferred pair of long options may be managed independently only when both
// exact contracts have current operator declarations. Group exposure is unchanged.
// A strategy of one option leg (a call written against shares) is a name for
// the position, not a unit: its call stays a contract of its own here.
func optionExitStrategyScope(pos *rpc.PositionsResult, intents map[int]protectionOptionDirectionalIntent, now time.Time) (map[int]bool, map[string]bool) {
	legs := make(map[int]bool)
	ambiguous := make(map[string]bool)
	if pos == nil {
		return legs, ambiguous
	}
	memberships := make(map[int]int)
	for _, strategy := range pos.Strategies {
		if len(strategy.Legs) < 2 && strategy.Stock != nil {
			continue
		}
		for _, leg := range strategy.Legs {
			memberships[leg.Contract.ConID]++
		}
	}
	for _, strategy := range pos.Strategies {
		if len(strategy.Legs) < 2 && strategy.Stock != nil {
			continue
		}
		independent := optionExitIndependentInferredPair(strategy, intents, now)
		for _, leg := range strategy.Legs {
			if memberships[leg.Contract.ConID] != 1 {
				independent = false
			}
		}
		if independent {
			continue
		}
		for _, leg := range strategy.Legs {
			if leg.Contract.ConID > 0 {
				legs[leg.Contract.ConID] = true
			}
		}
	}
	for _, issue := range pos.StrategyIssues {
		if underlying := strings.ToUpper(strings.TrimSpace(issue.Underlying)); underlying != "" {
			ambiguous[underlying] = true
		}
	}
	return legs, ambiguous
}

func optionExitIndependentInferredPair(strategy rpc.PositionStrategy, intents map[int]protectionOptionDirectionalIntent, now time.Time) bool {
	if strategy.Source != rpc.PositionStrategySourceInferred || strategy.Status != rpc.PositionStrategyStatusCurrent ||
		strategy.GuaranteedCombo || len(strategy.Legs) != 2 {
		return false
	}
	first := 0
	for _, leg := range strategy.Legs {
		id := leg.Contract.ConID
		intent, ok := intents[id]
		if id <= 0 || id == first || !ok || intent.ConID != id || !intent.IndependentExit ||
			intent.ApprovedAt.IsZero() || now.Before(intent.ApprovedAt) || !now.Before(intent.ExpiresAt) ||
			leg.Quantity <= 0 || math.IsNaN(leg.Quantity) || math.IsInf(leg.Quantity, 0) ||
			math.Abs(leg.Quantity-math.Round(leg.Quantity)) > 1e-9 {
			return false
		}
		first = id
	}
	return true
}

// optionExitEconomicRole refuses to infer intent from a hedge-listed put's
// product shape. Such a contract must be economically directional under the
// current Rulebook as well as explicitly declared directional by the operator.
func optionExitEconomicRole(row rpc.PositionView, pol risk.RulebookPolicy, evidence ...optionExitBookEvidence) (bool, string) {
	if !pol.IsHedgeSymbol(row.Symbol) || !strings.EqualFold(strings.TrimSpace(row.Right), "P") {
		return true, risk.IndexPutRoleDirectional
	}
	if len(evidence) == 1 && evidence[0].Scope != "" && evidence[0].Fingerprint != "" && !evidence[0].AsOf.IsZero() {
		role := evidence[0].Roles[row.ConID]
		if role == risk.IndexPutRoleDirectional || role == risk.IndexPutRoleProtection {
			return role == risk.IndexPutRoleDirectional, role
		}
	}
	return false, risk.IndexPutRoleUnclassified
}

// Blocker codes for an exact option quote that was requested and never read.
// They lead the quote requirements the failure leaves unmet, so a broker
// outage does not read as a missing market.
const (
	optionQuoteBrokerUnavailable = "option_quote_broker_unavailable"
	optionQuoteRequestFailed     = "option_quote_request_failed"
)

// errOptionExitBrokerUnavailable marks a quote read that ended because the
// broker connection changed or was not ready, rather than a request the
// broker refused or did not answer in time.
var errOptionExitBrokerUnavailable = errors.New("broker connection changed or not ready")

// optionExitExactQuote discards any symbol/Greeks-cache quote fields and reads
// a new non-sharing subscription keyed by the held contract's positive ConID.
// This keeps SPX/SPXW and other trading-class distinctions exact and carries
// the broker tick receipt time into the decision row. When no quote was read
// it also returns the fixed blocker code naming why; broker error text never
// leaves this function.
func (e *proposalEngine) optionExitExactQuote(ctx context.Context, row rpc.PositionView) (rpc.PositionView, string) {
	row = optionExitWithoutQuote(row)
	if e == nil || e.server == nil || row.ConID <= 0 {
		return row, ""
	}
	contract := proposalContractFromPosition(row, positionWireSecType(row.SecType))
	var quote rpc.OrderQuoteSnapshot
	var err error
	if e.optionExitSource != nil {
		quote, err = e.optionExitSource.quote(ctx, contract)
	} else {
		authority, captureErr := e.server.captureOrderPreviewBrokerAuthority()
		if captureErr != nil || authority == nil {
			return row, optionQuoteBrokerUnavailable
		}
		quote, err = (optionExitBrokerSource{server: e.server, authority: authority}).quote(ctx, contract)
	}
	if errors.Is(err, errOptionExitBrokerUnavailable) {
		return row, optionQuoteBrokerUnavailable
	}
	if err != nil {
		return row, optionQuoteRequestFailed
	}
	row.OptionBid = cloneFloat64Ptr(quote.Bid)
	row.OptionAsk = cloneFloat64Ptr(quote.Ask)
	row.DataType = quote.DataType
	row.PriceAt = quote.PriceAt
	row.PriceAsOf = quote.PriceAsOf
	row.Stale = quote.Stale
	row.StaleReason = quote.StaleReason
	row.SessionContext = quote.SessionContext
	return row, ""
}

// leadWithQuoteReadFailure puts the reason no quote was read ahead of every
// other blocker. The quote requirements it leaves unmet stay in the payload
// for adapters that classify on them.
func leadWithQuoteReadFailure(p *rpc.TradeProposal, code string, cfg protectionTrailOptionPolicy) {
	if p == nil || code == "" {
		return
	}
	p.State = rpc.TradeProposalStateBlocked
	p.Blockers = slices.Insert(p.Blockers, 0, rpc.TradingBlocker{Code: code, Message: optionExitBlockerMessage(code, cfg), Action: optionExitBlockerAction(code)})
}

func optionExitWithoutQuote(row rpc.PositionView) rpc.PositionView {
	row.OptionBid = nil
	row.OptionAsk = nil
	row.DataType = ""
	row.PriceAt = time.Time{}
	row.PriceAsOf = ""
	row.Stale = true
	row.StaleReason = "exact option quote unavailable"
	row.SessionContext = nil
	return row
}

// optionExitRowContext is what one row's evaluation needs beyond the position:
// its resolved purpose, grouping and role, whether a quote was requested, the
// Rulebook's loss line and expiry act level, the fresh underlying price from
// this refresh's exact evidence and the profit trail's carried high water.
type optionExitRowContext struct {
	directionalIntent bool
	standalone        bool
	roleAllowed       bool
	// quoteSkipped means the engine requested no broker quote for this row.
	quoteSkipped   bool
	lossExitPct    float64
	expiryCloseDTE int
	underlying     float64
	highWater      risk.OptionExitHighWater
}

// evaluateOptionExit evaluates a row whose quote was requested, under the
// standard Rulebook expiry act level, with no underlying price or carried
// high water.
func evaluateOptionExit(cfg protectionTrailOptionPolicy, row rpc.PositionView, now time.Time, directionalIntent, standalone, roleAllowed bool, lossExitPct float64) risk.OptionExitDecision {
	return evaluateOptionExitRow(cfg, row, now, optionExitRowContext{
		directionalIntent: directionalIntent, standalone: standalone, roleAllowed: roleAllowed,
		lossExitPct: lossExitPct, expiryCloseDTE: risk.DefaultRulebookPolicy().RunwayActDTE,
	})
}

func evaluateOptionExitRow(cfg protectionTrailOptionPolicy, row rpc.PositionView, now time.Time, rc optionExitRowContext) risk.OptionExitDecision {
	dte := optionExitDTE(row, now)
	sessionOpen := optionSessionOpen(now)
	if row.SessionContext != nil {
		sessionOpen = row.SessionContext.IsOpen
	}
	in := risk.OptionExitInput{
		ConID: row.ConID, Quantity: row.Quantity, Multiplier: row.Multiplier, AvgCost: row.AvgCost,
		DTE: dte, DirectionalIntent: rc.directionalIntent, Standalone: rc.standalone, EconomicRoleAllowed: rc.roleAllowed,
		QuoteLive: rpc.IsLiveDataType(row.DataType), QuoteFresh: !row.Stale && !row.PriceAt.IsZero(),
		SessionOpen: sessionOpen, QuoteSkipped: rc.quoteSkipped,
		Right: row.Right, Strike: row.Strike, Underlying: rc.underlying, CarriedHighWater: rc.highWater,
	}
	if row.OptionBid != nil {
		in.Bid = *row.OptionBid
	}
	if row.OptionAsk != nil {
		in.Ask = *row.OptionAsk
	}
	return risk.EvaluateOptionExit(in, risk.OptionExitPolicy{
		MinDTE: cfg.MinDTE, LossExitPct: rc.lossExitPct, ProfitArmGainPct: cfg.ProfitArmGainPct,
		ProfitTrailPct: cfg.DefaultPct, LockedGainPct: cfg.LockedGainPct, MinTrailPct: cfg.MinPct,
		MaxTrailPct: cfg.MaxPct, MaxSpreadPctOfMid: cfg.MaxSpreadPctOfMid,
		MinTrailAbs: cfg.MinTrailAbs, SpreadMultiple: cfg.SpreadMultiple, ExpiryCloseDTE: rc.expiryCloseDTE,
	})
}

// optionExitTrailKey is the key a long leg's profit trail and profit take
// publish under: the trailing-stop bucket's sell close of the exact contract.
func optionExitTrailKey(row rpc.PositionView) string {
	return proposalKey(rpc.TradeProposalBucketTrailingStop, proposalContractFromPosition(row, positionWireSecType(row.SecType)), rpc.OrderActionSell)
}

// legHighWater carries a single option's profit-trail high-water mark across
// refreshes from the last published row of the same leg, with the cost basis
// and quantity it was recorded against, exactly as unitHighWater does for a
// unit. The evaluator drops it when either changed. A daemon restart starts it
// again from the current bid.
func (e *proposalEngine) legHighWater(key string) risk.OptionExitHighWater {
	if e == nil {
		return risk.OptionExitHighWater{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range e.snapshot.Proposals {
		if p.Key == key && p.OptionExit != nil && p.OptionExit.HighWaterPerShare != nil {
			out := risk.OptionExitHighWater{PerShare: *p.OptionExit.HighWaterPerShare, Quantity: p.PositionQuantity}
			if p.OptionExit.CostBasisPremium != nil {
				out.CostPremium = *p.OptionExit.CostBasisPremium
			}
			return out
		}
	}
	return risk.OptionExitHighWater{}
}

func optionExitDTE(row rpc.PositionView, now time.Time) int {
	if dte, ok := optionDTE(row.Expiry, now); ok {
		return dte
	}
	return -1
}

func optionExitIntentState(cfg protectionTrailOptionPolicy, conID int, now time.Time) string {
	for _, intent := range cfg.DirectionalIntents {
		if intent.ConID == conID && conID > 0 && !now.Before(intent.ApprovedAt) && now.Before(intent.ExpiresAt) {
			return "directional"
		}
	}
	return "unconfirmed"
}

func optionExitBlock(p *rpc.TradeProposal, code, message string) {
	proposalBlock(p, code, message)
	for i := range p.Blockers {
		if p.Blockers[i].Code == code {
			p.Blockers[i].Action = optionExitBlockerAction(code)
		}
	}
}

func optionExitBlockerAction(code string) string {
	switch code {
	case "directional_intent_required":
		return "Operator: confirm whether this exact option is a directional trade or portfolio protection; record directional intent only if that is its actual purpose."
	case "standalone_option_required":
		return "Operator: review the legs together. Only current independent-exit declarations for both exact long legs can resolve an inferred pair; confirmed strategy lineage and unresolved grouping still require the strategy workflow."
	case "directional_role_not_confirmed":
		return "Canary needs fresh broker Greeks tied to each exact contract and a complete portfolio exposure check. Shared Greeks or another intent approval cannot clear this blocker."
	case "long_option_required":
		return "Review this short option through the strategy or short-position workflow; the approved option exit policy covers long positions only."
	case "exact_contract_required", "whole_contract_quantity_required", "option_cost_basis_unavailable", "option_numeric_input_invalid":
		return "Refresh broker positions and resolve the missing or invalid contract, quantity or cost evidence before considering an exit."
	case optionQuoteBrokerUnavailable:
		return "This says nothing about the contract's market. Canary reads the quote again on its next refresh once the broker connection is ready; `canary status` shows the connection."
	case optionQuoteRequestFailed:
		return "Canary requests the quote again on its next refresh. If this repeats while the options session is open, check `canary status` and the options market-data subscription; a contract without a two-sided market stays blocked."
	case "live_option_quote_required", "fresh_option_quote_required", "two_sided_option_quote_required", "option_spread_too_wide":
		return "Once intent is current, refresh during the listed-options session with live two-sided quotes for this exact contract. Canary must verify freshness and spread."
	case "option_rth_closed":
		return "Re-evaluate when the regular listed-options session opens; a closed-market review does not establish an executable exit."
	case "option_exit_min_dte":
		return "Nothing to fix: the profit trail needs its approved minimum DTE, and the loss exit still applies until expiry. Close the position yourself if you want to keep the gain now."
	case "option_expiry_underlying_unavailable":
		return "Canary reads the underlying price from the exact-contract risk data it collects for the whole book during the options session; refresh once that data is complete. Until then, check yourself whether the option is in the money before it expires."
	case "option_trail_outside_policy_bounds", "option_trail_locked_gain_not_met":
		return "Review an alternative exit. Current spread and tick constraints cannot produce the approved profit trail; do not widen its limits automatically."
	case "option_exit_policy_invalid":
		return "Correct the invalid option policy before refreshing proposals; do not substitute unapproved numeric defaults."
	default:
		return "Resolve the specific blockers above and refresh proposals. This review row is not a measured action, a working stop or permission to trade."
	}
}

func optionExitBlockerMessage(code string, cfg protectionTrailOptionPolicy) string {
	switch code {
	case "exact_contract_required":
		return "option exits require a positive exact broker contract id"
	case "directional_intent_required":
		return "option purpose is not confirmed by a current exact-contract directional declaration (missing, future or expired)"
	case "standalone_option_required":
		return "option belongs to or may belong to a multi-leg strategy; close it through the strategy workflow"
	case "directional_role_not_confirmed":
		return "exact-contract risk evidence has not confirmed directional exposure; current shared Greeks cannot establish this role, and declared intent alone cannot authorize removing possible protection"
	case "long_option_required":
		return "option exit V1 supports long option positions only"
	case "whole_contract_quantity_required":
		return "option exits require a positive whole-contract position quantity"
	case "option_exit_min_dte":
		return fmt.Sprintf("the profit trail requires at least %d calendar DTE; the loss exit still applies up to and including expiry day", cfg.MinDTE)
	case "option_expiry_underlying_unavailable":
		return "the option is inside the Rulebook expiry window, but no fresh underlying price from this refresh's exact-contract evidence shows whether it is in the money"
	case "option_cost_basis_unavailable":
		return "option exit requires positive multiplier-adjusted broker cost basis"
	case optionQuoteBrokerUnavailable:
		return "no option quote was read: the broker connection changed or was not ready"
	case optionQuoteRequestFailed:
		return fmt.Sprintf("no option quote was read: the exact-contract request failed or no two-sided quote arrived within %s", optionExitQuoteTimeout)
	case "live_option_quote_required":
		return "option exit requires live option market data"
	case "fresh_option_quote_required":
		return "option exit requires a fresh timestamped option quote"
	case "option_rth_closed":
		return "option exit proposals require the regular listed-options session to be open"
	case "two_sided_option_quote_required":
		return "option exit requires a positive two-sided option bid/ask"
	case "option_spread_too_wide":
		return fmt.Sprintf("option spread exceeds the %.1f%% of mid outer data-quality limit", cfg.MaxSpreadPctOfMid)
	case "option_trail_outside_policy_bounds":
		return fmt.Sprintf("computed premium trail falls outside the %.1f%% to %.1f%% policy bounds", cfg.MinPct, cfg.MaxPct)
	case "option_trail_locked_gain_not_met":
		return fmt.Sprintf("initial trail stop must retain at least %.1f%% over cost after spread and tick floors", cfg.LockedGainPct)
	case "option_numeric_input_invalid":
		return "option exit received a non-finite position, cost, or quote value and is blocked"
	case "option_exit_policy_invalid":
		return "option exit policy contains a non-finite numeric value and is blocked"
	default:
		return "option exit policy requirement is not satisfied"
	}
}

func optionTrailSelectedBy(cfg protectionTrailOptionPolicy, decision risk.OptionExitDecision) string {
	const eps = 1e-9
	reference := decision.HighWater
	if !positiveFinite(reference) {
		reference = decision.ReferencePrice
	}
	defaultAmount := reference * cfg.DefaultPct / 100
	spreadFloor := cfg.SpreadMultiple * decision.SpreadAbs
	if spreadFloor > defaultAmount+eps && spreadFloor >= cfg.MinTrailAbs-eps {
		return "spread_floor"
	}
	if cfg.MinTrailAbs > defaultAmount+eps && cfg.MinTrailAbs >= spreadFloor-eps {
		return "absolute_floor"
	}
	return "policy_default"
}

func proposalBlock(p *rpc.TradeProposal, code, message string) {
	if p == nil {
		return
	}
	p.State = rpc.TradeProposalStateBlocked
	p.Blockers = appendTradingBlockerOnce(p.Blockers, rpc.TradingBlocker{Code: code, Message: message})
}

// positionWireSecType maps PositionView.SecType — the canonical AssetType
// enum carried on position rows ("STOCK", "OPTION", …; positionSecType is
// the forward mapping) — to the IBKR wire security type for broker contract
// fields. The enum forms are not valid on the wire: TWS rejects secType
// "STOCK" with error 321 "Please enter a valid security type".
func positionWireSecType(raw string) string {
	switch {
	case strings.EqualFold(raw, "OPTION") || strings.EqualFold(raw, "OPT"):
		return "OPT"
	case strings.EqualFold(raw, "ETF"):
		return "ETF"
	case strings.EqualFold(raw, rpc.SecTypeFuture) || strings.EqualFold(raw, "FUT"):
		// A held future keeps its type: only the index hedge's own path
		// trades one (index_hedge_order.go); every other gate refuses it.
		return "FUT"
	case ibkrlib.IsBillOrBond(raw):
		// A held bill or bond keeps its own type: proposal gates refuse it
		// (unsupported_security_type) outside a cash_sweep row's own bill.
		return ibkrlib.BillOrBondSecType(raw)
	default:
		return "STK"
	}
}

func baseProposal(policy protectionPolicy, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, bucket string, row rpc.PositionView, action string, qty int, effect string, reason string) rpc.TradeProposal {
	secType := positionWireSecType(row.SecType)
	contract := proposalContractFromPosition(row, secType)
	maxQuantity := 0
	if !math.IsNaN(row.Quantity) && !math.IsInf(row.Quantity, 0) {
		maxQuantity = int(math.Ceil(math.Abs(row.Quantity)))
	}
	p := rpc.TradeProposal{Key: proposalKey(bucket, contract, action), State: rpc.TradeProposalStateGenerated, Bucket: bucket, Symbol: contract.Symbol, SecType: secType, Action: action, Quantity: qty, MaxQuantity: maxQuantity, PositionQuantity: row.Quantity, PositionEffect: effect, OrderType: rpc.OrderTypeLMT, TIF: rpc.OrderTIFDay, Contract: contract, Reason: reason, PolicyID: policy.PolicyID, PolicyVersion: policy.PolicyVersion, PolicyFingerprint: status.Fingerprint, SourceFingerprints: sources, CreatedAt: now}
	if row.Mark > 0 {
		v := row.Mark
		p.LimitPrice = &v
		p.Notional = math.Abs(row.Mark) * float64(qty) * float64(max(row.Multiplier, 1))
	}
	return p
}

func proposalContractFromPosition(row rpc.PositionView, secType string) rpc.ContractParams {
	contract := rpc.ContractParams{
		ConID:        row.ConID,
		Symbol:       strings.ToUpper(strings.TrimSpace(row.Symbol)),
		SecType:      secType,
		Exchange:     nonEmptyString(row.Exchange, "SMART"),
		Currency:     nonEmptyString(row.Currency, "USD"),
		LocalSymbol:  row.LocalSymbol,
		TradingClass: row.TradingClass,
		Expiry:       row.Expiry,
		Strike:       row.Strike,
		Right:        row.Right,
		Multiplier:   row.Multiplier,
	}
	if secType == "STK" || secType == "ETF" {
		// msgPortfolioValue stores the *primary* exchange under row.Exchange
		// (documented wire quirk); routing a protective order directly to it
		// forfeits SMART routing. Route SMART and keep the venue as
		// PrimaryExch — ConID anchors contract identity either way.
		primary := strings.ToUpper(strings.TrimSpace(row.Exchange))
		if primary != "" && primary != "SMART" {
			contract.PrimaryExch = primary
		}
		contract.Exchange = "SMART"
		if primary == "IBIS" || primary == "IBIS2" {
			contract.Market = "de"
			contract.Currency = nonEmptyString(row.Currency, "EUR")
		}
	}
	if secType == "FUT" {
		// A future is ordered on its listing exchange, never SMART, and the
		// portfolio stream names that exchange only as the primary one: a
		// held hedge's row has no Exchange. Without either the contract
		// stays unnamed and the future preview says so.
		contract.Exchange = strings.ToUpper(strings.TrimSpace(row.Exchange))
		if contract.Exchange == "" || contract.Exchange == "SMART" {
			contract.Exchange = strings.ToUpper(strings.TrimSpace(row.PrimaryExch))
		}
	}
	return contract
}

func applyMarketEventFlagsToProposal(prop *rpc.TradeProposal, events *rpc.MarketEventsResult) {
	if prop == nil || events == nil {
		return
	}
	flags := proposalMarketEventFlags(*prop, events)
	if len(flags) == 0 {
		return
	}
	prop.MarketFlags = flags
	for _, flag := range flags {
		switch {
		case flag.ID == rpc.MarketEventHaltRegulatoryOrNews && flag.Status == rpc.MarketEventStatusActive:
			marketEventBlockProposal(prop, flag, "active halt")
		case flag.ID == rpc.MarketEventLULDRecent && flag.Status == rpc.MarketEventStatusActive:
			marketEventBlockProposal(prop, flag, "active LULD pause")
		}
	}
}

func proposalMarketEventFlags(prop rpc.TradeProposal, events *rpc.MarketEventsResult) []rpc.MarketEventFlag {
	if events == nil || events.BySymbol == nil {
		return nil
	}
	symbol := strings.ToUpper(strings.TrimSpace(prop.Symbol))
	if symbol == "" {
		return nil
	}
	out := []rpc.MarketEventFlag{}
	for _, flag := range events.BySymbol[symbol] {
		if !proposalMarketEventFlagApplies(prop, flag) {
			continue
		}
		out = append(out, flag)
	}
	slices.SortFunc(out, func(a, b rpc.MarketEventFlag) int {
		if c := cmpMarketEventSeverity(a.Severity, b.Severity); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func proposalMarketEventFlagApplies(prop rpc.TradeProposal, flag rpc.MarketEventFlag) bool {
	switch flag.ID {
	case rpc.MarketEventHaltRegulatoryOrNews, rpc.MarketEventLULDRecent:
		return flag.Status == rpc.MarketEventStatusActive || flag.Status == rpc.MarketEventStatusRecent
	case rpc.MarketEventRegSHOThreshold:
		return proposalCloseReduceEffect(prop.PositionEffect)
	case rpc.MarketEventBorrowInventoryTight, rpc.MarketEventBorrowFeeExtreme:
		return prop.PositionQuantity < 0 &&
			strings.EqualFold(prop.Action, rpc.OrderActionBuy) &&
			proposalCloseReduceEffect(prop.PositionEffect)
	default:
		return flag.Status == rpc.MarketEventStatusActive || flag.Status == rpc.MarketEventStatusRecent
	}
}

func marketEventBlockProposal(prop *rpc.TradeProposal, flag rpc.MarketEventFlag, reason string) {
	prop.State = rpc.TradeProposalStateBlocked
	code := "market_event_" + flag.ID
	message := fmt.Sprintf("%s is %s for %s", flag.Label, reason, flag.Symbol)
	if flag.Source != "" {
		message += " (" + flag.Source + ")"
	}
	prop.Blockers = appendTradingBlockerOnce(prop.Blockers, rpc.TradingBlocker{
		Code:    code,
		Message: message + "; refresh proposals after the market event clears.",
		Action:  "Wait for fresh tradability context before previewing or submitting this protection proposal.",
	})
}

func (e *proposalEngine) Preview(ctx context.Context, p rpc.TradeProposalPreviewParams) (rpc.TradeProposalPreviewResult, error) {
	started := time.Now()
	out, err := e.preview(ctx, p, nil, nil)
	d := proposalDecision{event: "preview", prop: out.Proposal, key: p.Key, rev: p.Revision, accepted: out.Accepted, accept: decisionPreviewed,
		blockers: out.Blockers, err: err, readiness: out.Readiness, tokenID: out.PreviewTokenID, mode: e.decisionMode(out.Preview), started: started}
	if out.Preview != nil {
		d.orderRef = out.Preview.Draft.OrderRef
	}
	e.recordDecision(d)
	return out, err
}

// preview classifies every refusal it returns: Readiness is set whenever the
// result is not accepted. gate, when set, refuses the resolved row before any
// broker call.
func (e *proposalEngine) preview(ctx context.Context, p rpc.TradeProposalPreviewParams, gate func(rpc.TradeProposal) []rpc.TradingBlocker, retain func(rpc.TradeProposal, *rpc.OrderPreviewResult) error) (out rpc.TradeProposalPreviewResult, err error) {
	defer func() {
		if !out.Accepted {
			out.Readiness = e.refusalReadiness(out.Proposal, out.Blockers, err)
		}
	}()
	prop, blockers, err := e.previewProposal(ctx, p)
	now := e.clock()
	// A sweep row a unit check blocked is previewed anyway: only a clean
	// preview clears it.
	blockers = withoutBillUnitLatch(blockers)
	if len(blockers) > 0 || err != nil {
		e.appendBlocked(prop, p.Key, p.Revision, blockers, err)
		return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: now}, err
	}
	// A shadow row is observation, never an order: refuse before any broker
	// preview, whatever blockers the row itself carried.
	if blockers := shadowProposalBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	// A held mandate row waits for a fresh verdict; nobody previews it.
	if blockers := mandateHeldBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	if gate != nil {
		if blockers := gate(prop); len(blockers) > 0 {
			e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
			return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
		}
	}
	if blockers := unitProposalOrderBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	params := proposalOrderPreviewParams(prop, selectedProposalQty(prop, p.Quantity), p.TimeoutMs)
	// Review the proposed whole order once. Fees may refuse an unsafe cash
	// envelope, but never silently change the quantity under review.
	preview, err := e.server.previewOrder(ctx, params)
	if err != nil {
		blockers := previewFailureBlockers(err)
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, err)
		return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	e.appendEvent(proposalEventForProposal("previewed", prop, now, preview.PreviewTokenID, preview.Draft.OrderRef, "proposal previewed"))
	e.noteBillUnitCheck(prop, preview)
	e.noteSweepFee(ctx, prop, preview, now)
	if blockers := append(proposalPreviewSafetyBlockers(prop, preview), coreDueBlockers(prop, now)...); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, PreviewTokenID: preview.PreviewTokenID, PreviewTokenExpiresAt: preview.PreviewTokenExpiresAt, Preview: sanitizeProposalPreviewForProposal(preview, prop), Blockers: blockers, AsOf: now}, nil
	}
	if blockers := e.duplicateProtectiveBlockers(ctx, prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, PreviewTokenID: preview.PreviewTokenID, PreviewTokenExpiresAt: preview.PreviewTokenExpiresAt, Preview: sanitizeProposalPreviewForProposal(preview, prop), Blockers: blockers, AsOf: now}, nil
	}
	if blockers := e.queuedIntentGateBlockers(prop, nil); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, PreviewTokenID: preview.PreviewTokenID, PreviewTokenExpiresAt: preview.PreviewTokenExpiresAt, Preview: sanitizeProposalPreviewForProposal(preview, prop), Blockers: blockers, AsOf: now}, nil
	}
	if !preview.SubmitEligible {
		blockers := previewNotSubmitEligibleBlockers(preview)
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, PreviewTokenID: preview.PreviewTokenID, PreviewTokenExpiresAt: preview.PreviewTokenExpiresAt, SubmitEligible: false, Preview: sanitizeProposalPreviewForProposal(preview, prop), Blockers: blockers, AsOf: now}, nil
	}
	if blockers := e.revalidateOptionExitEconomics(ctx, prop, preview); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: e.clock()}, nil
	}
	if retain != nil {
		if err := retain(prop, preview); err != nil {
			return rpc.TradeProposalPreviewResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), Blockers: []rpc.TradingBlocker{{Code: "preparation_not_persisted", Message: "The exact preview could not be retained; nothing can be submitted from this preparation."}}, AsOf: e.clock()}, err
		}
	}
	return rpc.TradeProposalPreviewResult{Accepted: true, Proposal: prop, PreviewTokenID: preview.PreviewTokenID, PreviewTokenExpiresAt: preview.PreviewTokenExpiresAt, SubmitEligible: preview.SubmitEligible, Preview: sanitizeProposalPreviewForProposal(preview, prop), AsOf: now}, nil
}

func (e *proposalEngine) previewProposal(ctx context.Context, p rpc.TradeProposalPreviewParams) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
	if p.FastPath {
		if prop, blockers, ok := e.fastPathPreviewProposal(p.Key, p.Revision); ok {
			return prop, blockers, nil
		}
	}
	return e.resolveForPreparation(ctx, p.Key, p.Revision)
}

func (e *proposalEngine) submitProposal(ctx context.Context, p rpc.TradeProposalSubmitParams, fastPathEnabled bool) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
	if p.FastPath && fastPathEnabled {
		if prop, blockers, ok := e.fastPathSubmitProposal(p.Key, p.Revision); ok {
			return prop, blockers, nil
		}
	}
	return e.resolveProposal(ctx, p.Key, p.Revision)
}

// resolveProposal is the one seam behind preview and submit: the injected
// resolver (budget tests) or the injected revalidation (pre-authorisation
// tests) when set, otherwise the live account and position revalidation.
func (e *proposalEngine) resolveProposal(ctx context.Context, key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
	return e.resolveRow(ctx, key, revision, false)
}

// resolveForPreparation is resolveProposal for a step that sends nothing: a
// preview, a preparation, a queue preparation. Its rebuild may keep the last
// rebuild's cash rows (carriedCashRows); a submit never does.
func (e *proposalEngine) resolveForPreparation(ctx context.Context, key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
	return e.resolveRow(ctx, key, revision, true)
}

func (e *proposalEngine) resolveRow(ctx context.Context, key, revision string, forPreparation bool) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
	if e != nil && e.resolve != nil {
		return e.resolve(ctx, key, revision)
	}
	if e != nil && e.revalidateForTest != nil {
		return e.revalidateForTest(ctx, key, revision)
	}
	return e.revalidatedProposal(ctx, key, revision, forPreparation)
}

func (e *proposalEngine) fastPathPreviewProposal(key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, bool) {
	return e.fastPathCachedProposal(key, revision)
}

func (e *proposalEngine) fastPathSubmitProposal(key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, bool) {
	return e.fastPathCachedProposal(key, revision)
}

func (e *proposalEngine) fastPathCachedProposal(key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, bool) {
	key, revision = strings.TrimSpace(key), strings.TrimSpace(revision)
	if key == "" || revision == "" {
		return rpc.TradeProposal{}, []rpc.TradingBlocker{{Code: "bad_request", Message: "proposal key and revision are required"}}, true
	}
	e.mu.Lock()
	snap := cloneProposalSnapshot(e.snapshot)
	e.mu.Unlock()
	if snap.Kind == "" || snap.Revision == "" {
		return rpc.TradeProposal{}, nil, false
	}
	// The fast path serves the cached snapshot; cap its age so a daemon
	// restart (LoadedFromState) or a stalled refresh can never preview
	// against arbitrarily old trail numbers. Falling out of the fast path
	// lands on full revalidation, which is the safe slow path.
	if snap.LoadedFromState || e.clock().Sub(snap.AsOf) > e.snapshotMaxAge() {
		return rpc.TradeProposal{}, nil, false
	}
	// The fast path may only act on a cached snapshot generated under the
	// currently-connected account/mode session. Mismatch or an unscoped
	// session fails closed; proposal-free shells carry session-independent
	// blockers and are handled below.
	if len(snap.Proposals) > 0 {
		if blockers := proposalScopeBlockers(snap.Broker, snap.AccountID, snap.AccountMode, e.currentScope()); len(blockers) > 0 {
			return rpc.TradeProposal{}, blockers, true
		}
	}
	if len(snap.Blockers) > 0 && len(snap.Proposals) == 0 {
		return rpc.TradeProposal{}, snap.Blockers, true
	}
	if len(snap.AutoTrade.Blockers) > 0 {
		return rpc.TradeProposal{}, snap.AutoTrade.Blockers, true
	}
	prop, ok := servedProposal(snap, key)
	if !ok {
		return rpc.TradeProposal{}, []rpc.TradingBlocker{{Code: "proposal_not_found", Message: "proposal key is not present in the current snapshot"}}, true
	}
	// Directional-option exits depend on a current executable bid versus
	// cost and must always re-evaluate the arm/loss/locked-gain invariants.
	// The cached fast path remains stock/ETF protective-stop only; every
	// other row, current or not, takes the revalidating path.
	if prop.Bucket != rpc.TradeProposalBucketTrailingStop || prop.OptionExit != nil {
		return rpc.TradeProposal{}, nil, false
	}
	if prop.Revision != revision {
		return rpc.TradeProposal{}, []rpc.TradingBlocker{{Code: "stale_revision", Message: "proposal revision is stale; refresh proposals before preview or submit"}}, true
	}
	if len(snap.Blockers) > 0 {
		return prop, mergeTradingBlockers(snap.Blockers, prop.Blockers), true
	}
	return prop, prop.Blockers, true
}

func (e *proposalEngine) Submit(ctx context.Context, p rpc.TradeProposalSubmitParams) (rpc.TradeProposalSubmitResult, error) {
	if p.PreparedRef != "" {
		return e.submitPrepared(ctx, p)
	}
	return e.submit(ctx, p, proposalSubmitOptions{})
}

func (e *proposalEngine) submit(ctx context.Context, p rpc.TradeProposalSubmitParams, opts proposalSubmitOptions) (out rpc.TradeProposalSubmitResult, err error) {
	started := time.Now()
	defer func() {
		event := "submit"
		switch {
		case opts.automatic:
			event = "submit_automatic"
		case opts.queued != nil:
			event = "submit_queued"
		}
		e.finishSubmit(event, p, &out, err, started)
	}()
	now := e.clock()
	cfg := e.server.cfg.AutoTrade.WithDefaults()
	var prop rpc.TradeProposal
	var blockers []rpc.TradingBlocker
	if opts.resolved != nil {
		prop = *opts.resolved
	} else {
		prop, blockers, err = e.submitProposal(ctx, p, cfg.FastPathEnabledResolved())
	}
	if len(blockers) > 0 || err != nil {
		e.appendBlocked(prop, p.Key, p.Revision, blockers, err)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, err
	}
	if blockers := shadowProposalBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	// A held mandate row is sent by nobody until a fresh verdict confirms
	// its sizing; the scheduler holds its record instead (submitDueAutomatic).
	if blockers := mandateHeldBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	if blockers := unitProposalOrderBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	// A conversion that is part of a bundle is only ever sent with it.
	if blockers := currencyLevelingSingleApprovalBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	if opts.automatic {
		// The daemon's own submission always revalidates; it never uses the
		// cached fast path, and the fast-path toggle (a one-confirm UX
		// setting for humans) does not govern it. The bucket must still be
		// pre-authorised by the policy active at this moment.
		if blockers := e.automaticSubmitBlockers(prop); len(blockers) > 0 {
			e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
			return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
		}
	} else if opts.queued != nil {
		// A queued send carries the owner's signature for this record; it
		// needs the executor's grant and proposal submit still enabled.
		if blockers := e.queuedSubmitBlockers(prop, opts.queued); len(blockers) > 0 {
			e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
			return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
		}
	} else if opts.desk != nil {
		// Desk's controller under the standing mandate: always revalidated,
		// never the cached fast path; the grant must name this row and
		// Canary's own class of it, and the wire guard re-reads the mandate.
		if blockers := e.deskSubmitBlockers(prop, opts.desk, opts.deskEpisode); len(blockers) > 0 {
			e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
			return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
		}
	} else if !cfg.FastPathEnabledResolved() || !p.FastPath {
		blockers := []rpc.TradingBlocker{{Code: "fast_path_disabled", Message: "proposal submit requires fast_path=true and [auto_trade].fast_path_enabled=true"}}
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	if blockers := e.server.proposalSubmitWriteBlockers(p.Origin); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	params := proposalOrderPreviewParams(prop, selectedProposalQty(prop, p.Quantity), p.TimeoutMs)
	patient := params
	given := false
	if opts.bounded != nil {
		params.Strategy, params.Bounded = rpc.OrderStrategyBoundedLimit, opts.bounded
	} else if opts.automatic {
		if bound := e.mandateReductionGive(prop); bound != nil {
			params.Strategy, params.Bounded, given = rpc.OrderStrategyBoundedLimit, bound, true
		}
	}
	preview, err := e.server.previewOrder(ctx, params)
	if err != nil && given && mandateGiveRefused(err) {
		// Beyond the line's spread cap, an option cut whose give is small
		// against the loss it removes goes at the bid ([mandate.reduction]
		// cheap_leg_give_pct_of_loss); otherwise, or past its worst price,
		// the cut gives nothing and goes at the mid, as before the give.
		if cheap, why := e.mandateCheapLeg(ctx, prop, params, err); cheap != nil {
			e.appendEvent(proposalEventForProposal("priced_at_bid", prop, now, "", "", "mandate reduction priced at the bid: "+why))
			preview, err = cheap, nil
		} else {
			e.appendEvent(proposalEventForProposal("priced_at_mid", prop, now, "", "", "mandate reduction priced at the mid: "+nonEmptyString(why, err.Error())))
			preview, err = e.server.previewOrder(ctx, patient)
		}
	}
	if err != nil {
		blockers := previewFailureBlockers(err)
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, err)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	e.appendEvent(proposalEventForProposal("previewed", prop, now, preview.PreviewTokenID, preview.Draft.OrderRef, "proposal fast-path previewed"))
	e.noteBillUnitCheck(prop, preview)
	e.noteSweepFee(ctx, prop, preview, now)
	if blockers := append(proposalPreviewSafetyBlockers(prop, preview), coreDueBlockers(prop, now)...); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), PreviewTokenID: preview.PreviewTokenID, Blockers: blockers, AsOf: now}, nil
	}
	if blockers := e.duplicateProtectiveBlockers(ctx, prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), PreviewTokenID: preview.PreviewTokenID, Blockers: blockers, AsOf: now}, nil
	}
	// A live queued authorisation for this contract and side admits only the
	// executor's own send of it; a manual, prepared or pre-authorised submit
	// of the same row waits (the row's own key included).
	if blockers := e.queuedIntentGateBlockers(prop, opts.queued); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), PreviewTokenID: preview.PreviewTokenID, Blockers: blockers, AsOf: now}, nil
	}
	if !preview.SubmitEligible {
		blockers := previewNotSubmitEligibleBlockers(preview)
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), PreviewTokenID: preview.PreviewTokenID, Blockers: blockers, AsOf: now}, nil
	}
	if blockers := e.revalidateOptionExitEconomics(ctx, prop, preview); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: e.clock()}, nil
	}
	if blockers := cashSweepCurrentEvidenceBlockers(prop, e.clock()); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: e.clock()}, nil
	}
	if opts.beforePlace != nil {
		if err := opts.beforePlace(preview); err != nil {
			blockers := []rpc.TradingBlocker{{Code: "submit_intent_not_persisted", Message: err.Error()}}
			e.appendBlocked(prop, prop.Key, prop.Revision, blockers, err)
			return rpc.TradeProposalSubmitResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), PreviewTokenID: preview.PreviewTokenID, Blockers: blockers, AsOf: now}, nil
		}
	}
	place, err := e.server.proposalPlaceOrder(ctx, rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken, TimeoutMs: p.TimeoutMs, Origin: p.Origin})
	if err != nil {
		if opts.placeRefused != nil {
			opts.placeRefused(err)
		}
		blockers := []rpc.TradingBlocker{{Code: "submit_failed", Message: err.Error()}}
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, err)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), PreviewTokenID: preview.PreviewTokenID, Blockers: blockers, AsOf: now}, nil
	}
	e.appendEvent(proposalEventForProposal("submitted", prop, now, preview.PreviewTokenID, place.OrderRef, "proposal submitted through preview-backed fast path"))
	if e.server.engines.proposalOutcomes != nil {
		if err := e.server.engines.proposalOutcomes.AppendMark(proposalOutcomeSubmitted(prop, preview, place, now)); err != nil {
			e.server.warnf("trade proposal outcomes: append submitted mark: %v", err)
		}
	}
	return rpc.TradeProposalSubmitResult{Accepted: place.Accepted, Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), Place: place, PreviewTokenID: preview.PreviewTokenID, OrderRef: place.OrderRef, Message: place.Message, AsOf: e.clock()}, nil
}

// resolveRowMinTick returns the broker-reported minimum increment for a held
// position's contract, fetched once per conID and cached for the daemon
// lifetime. Generation and preview must round trail prices on the same grid:
// the proposal-vs-preview drift gate compares them exactly — so the fetch
// uses the same contract shape proposals carry into previews, with
// row.SecType mapped to its wire code. Passing the row's enum form
// ("STOCK") verbatim made TWS reject the contract-details request with
// error 321 on every refresh: the failure is never cached, so each held
// stock row re-burned a request plus the full fetch timeout per cadence
// (five names at a 15-minute proposal cadence).
func (e *proposalEngine) resolveRowMinTick(row rpc.PositionView) float64 {
	if e == nil || e.server == nil {
		return 0
	}
	contract := proposalContractFromPosition(row, positionWireSecType(row.SecType))
	return e.server.resolveContractMinTick(context.Background(), contract, previewMinTickTimeout)
}

// closeReduceQuantity sizes a close/reduce order for a possibly fractional
// position: floor the magnitude (protect 10 of 10.5 shares) instead of
// ceiling it, which would classify as a flip and be blocked with errors that
// never mention fractions. The remainder is surfaced in proposal details.
func closeReduceQuantity(position float64) (int, float64) {
	abs := math.Abs(position)
	qty := int(math.Floor(abs + 1e-9))
	remainder := abs - float64(qty)
	if remainder < 1e-9 {
		remainder = 0
	}
	return qty, remainder
}

// duplicateProtectiveBlockers prevents two broker-working exits from
// competing for the same position. Stock/ETF trails retain their stop-like
// duplicate rule and also wait for a working sale Canary proposed; an option
// loss exit or profit trail conflicts with any open same-side exact-contract
// close order; a theta, issuer-trim or budget row conflicts with any
// same-side order working for its exact contract (reductionOrderBlockers).
func (e *proposalEngine) duplicateProtectiveBlockers(ctx context.Context, p rpc.TradeProposal, currentPositions ...*rpc.PositionsResult) []rpc.TradingBlocker {
	if e == nil || e.server == nil {
		return nil
	}
	if p.Bucket == rpc.TradeProposalBucketCurrencyLeveling {
		if ctx == nil {
			ctx = context.Background()
		}
		if blockers := e.liveIntentBlockers(p); len(blockers) > 0 {
			return blockers
		}
		return e.currencyLevelingOrderBlockers(ctx, p, len(currentPositions) == 0)
	}
	optionExit := proposalIsOptionExit(p)
	// A sweep row nets like a reduction: an order already working (or sent
	// and not yet acknowledged) for its exact bill and side holds it, so a
	// buy or a redemption is never sent twice.
	reduction := proposalIsReduction(p) || p.Bucket == rpc.TradeProposalBucketCashSweep
	if !optionExit && !reduction && (p.Bucket != "" && p.Bucket != rpc.TradeProposalBucketTrailingStop || !isTrailOrderType(p.OrderType)) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if blockers := e.liveIntentBlockers(p); len(blockers) > 0 {
		return blockers
	}
	if optionExit {
		return e.optionExitBrokerOrderBlockers(ctx, p, len(currentPositions) == 0)
	}
	if reduction {
		return e.reductionOrderBlockers(ctx, p, len(currentPositions) == 0)
	}
	var views []rpc.OrderView
	var err error
	if len(currentPositions) > 0 && currentPositions[0] != nil {
		views, err = e.server.loadOrderViewList()
	} else {
		views, _, err = e.server.loadOrderViewsReconciled(ctx)
	}
	if err != nil {
		return []rpc.TradingBlocker{{
			Code: "protective_order_evidence_unavailable", Message: "current protective-order evidence is unavailable",
			Action: "Refresh and retry after order evidence recovers.",
		}}
	}
	if len(currentPositions) > 0 && currentPositions[0] != nil {
		reconcileFlatPositionProtectiveOrders(views, currentPositions[0], e.clock())
	}
	for _, v := range views {
		if optionExit {
			if !proposalDuplicateOrderIsOptionExit(v, p) {
				continue
			}
			return []rpc.TradingBlocker{{
				Code:    "existing_option_exit_order",
				Message: fmt.Sprintf("open order %s already works an exit for this exact option contract", v.OrderRef),
				Action:  fmt.Sprintf("Keep the standing exit, or cancel it first with `canary order cancel %s` before submitting a replacement.", v.OrderRef),
			}}
		}
		if proposalDuplicateOrderIsCanaryReduction(v, p) {
			return []rpc.TradingBlocker{{
				Code:    reductionOrderExistingCode,
				Message: fmt.Sprintf("Canary's sale %s is working for this position; the trailing stop waits until it fills or is cancelled, then re-proposes for what is left", v.OrderRef),
				Action:  fmt.Sprintf("Keep the sale, or cancel it first with `canary order cancel %s`; the stop then re-proposes.", v.OrderRef),
			}}
		}
		if !proposalDuplicateOrderIsProtective(v, p) {
			continue
		}
		return []rpc.TradingBlocker{{
			Code:    "existing_protective_order",
			Message: fmt.Sprintf("open order %s already works %s %s (%s)", v.OrderRef, p.Action, p.Symbol, nonEmptyString(v.OrderType, "order")),
			Action:  fmt.Sprintf("Keep the standing protection, or cancel it first with `canary order cancel %s` before submitting a replacement.", v.OrderRef),
		}}
	}
	return nil
}

func (e *proposalEngine) optionExitBrokerOrderBlockers(ctx context.Context, p rpc.TradeProposal, forceCurrent bool) []rpc.TradingBlocker {
	block := func(code, message string) []rpc.TradingBlocker {
		return []rpc.TradingBlocker{{Code: code, Message: message, Action: "Refresh and retry only after current broker open-order evidence is complete."}}
	}
	if e == nil || e.server == nil || p.Contract.ConID <= 0 {
		return block("option_exit_order_evidence_unavailable", "exact-contract broker open-order evidence is unavailable")
	}
	snapshot, scope, err := e.server.brokerOpenOrderInventory(ctx, forceCurrent)
	if err != nil {
		switch openOrderInventoryFailure(err) {
		case "unbound":
			return block("option_exit_order_evidence_unavailable", "broker open-order authority is not bound to a concrete account session")
		case "changed":
			return block("option_exit_order_snapshot_changed", "broker order session changed during the open-order inventory read")
		default:
			return block("option_exit_order_snapshot_unavailable", "complete current all-client API open-order inventory is unavailable")
		}
	}
	if _, found, unknown := sameContractWorkingOrder(snapshot, scope, p); found {
		return block("existing_option_exit_order", "a broker-working close order already exists for this exact option contract")
	} else if unknown {
		return block("option_exit_order_identity_unknown", "a broker-working option close may match this contract but lacks exact positive contract identity")
	}
	if _, staged, err := e.sameContractUnacknowledgedOrder(p, scope); err != nil {
		return block("option_exit_order_evidence_unavailable", "Canary's own order journal is unreadable, so a close it sent a moment ago cannot be ruled out")
	} else if staged {
		return block("existing_option_exit_order", "Canary sent a close for this exact option contract that the broker has not confirmed yet")
	}
	return nil
}

func optionExitSnapshotContractCouldMatch(order ibkrlib.OrderLifecycleEvent, contract rpc.ContractParams) bool {
	conflicts := func(left, right string) bool {
		left, right = strings.ToUpper(strings.TrimSpace(left)), strings.ToUpper(strings.TrimSpace(right))
		return left != "" && right != "" && left != right
	}
	if conflicts(order.Symbol, contract.Symbol) || conflicts(order.Currency, contract.Currency) ||
		conflicts(order.Expiry, contract.Expiry) || conflicts(order.Right, contract.Right) ||
		conflicts(order.LocalSymbol, contract.LocalSymbol) || conflicts(order.TradingClass, contract.TradingClass) {
		return false
	}
	if order.Strike > 0 && contract.Strike > 0 && math.Abs(order.Strike-contract.Strike) > 1e-9 {
		return false
	}
	// With no contradictory field, even a partially parsed same-symbol order
	// is plausible competition for the full close and must block.
	return strings.TrimSpace(order.Symbol) == "" || strings.EqualFold(strings.TrimSpace(order.Symbol), strings.TrimSpace(contract.Symbol))
}

func optionExitSnapshotRemaining(order ibkrlib.OrderLifecycleEvent) float64 {
	if order.Remaining > 0 {
		return order.Remaining
	}
	if remaining := order.TotalQuantity - order.Filled; remaining > 0 {
		return remaining
	}
	return 0
}

func proposalIsOptionExit(p rpc.TradeProposal) bool {
	option := strings.EqualFold(p.SecType, "OPT") || strings.EqualFold(p.SecType, "OPTION") ||
		strings.EqualFold(p.Contract.SecType, "OPT") || strings.EqualFold(p.Contract.SecType, "OPTION")
	return option && (p.Bucket == rpc.TradeProposalBucketOptionLossExit || p.Bucket == rpc.TradeProposalBucketOptionExpiryClose ||
		p.Bucket == rpc.TradeProposalBucketOptionExitReview || p.Bucket == rpc.TradeProposalBucketTrailingStop && p.OptionExit != nil)
}

func proposalDuplicateOrderIsOptionExit(v rpc.OrderView, p rpc.TradeProposal) bool {
	if !v.Open || !strings.EqualFold(v.Action, p.Action) || !orderViewMatchesProposalContract(v, p) {
		return false
	}
	return orderViewRemainingQuantity(v) > 0
}

func proposalDuplicateOrderIsProtective(v rpc.OrderView, p rpc.TradeProposal) bool {
	if !v.Open || !strings.EqualFold(v.Action, p.Action) {
		return false
	}
	if !protectionCoverageOrderIsStopLike(v) || protectionCoverageOrderIsProblem(v) {
		return false
	}
	if !strings.EqualFold(v.OpenClose, "C") && !strings.EqualFold(v.Source, proposalOrderSource) {
		return false
	}
	if !orderViewMatchesProposalContract(v, p) {
		return false
	}
	return orderViewActionCanCloseQuantity(v, p.PositionQuantity, orderViewRemainingQuantity(v))
}

func orderViewMatchesProposalContract(v rpc.OrderView, p rpc.TradeProposal) bool {
	if v.ConID != 0 && p.Contract.ConID != 0 {
		return v.ConID == p.Contract.ConID
	}
	if strings.EqualFold(v.SecType, "OPT") || strings.EqualFold(v.SecType, "OPTION") ||
		strings.EqualFold(p.SecType, "OPT") || strings.EqualFold(p.SecType, "OPTION") ||
		strings.EqualFold(p.Contract.SecType, "OPT") || strings.EqualFold(p.Contract.SecType, "OPTION") {
		if v.LocalSymbol != "" && p.Contract.LocalSymbol != "" {
			return strings.EqualFold(v.LocalSymbol, p.Contract.LocalSymbol)
		}
		return strings.EqualFold(v.Symbol, p.Symbol) &&
			equivalentStockSecType(v.SecType, p.SecType) &&
			strings.EqualFold(v.Expiry, p.Contract.Expiry) &&
			strings.EqualFold(v.Right, p.Contract.Right) &&
			math.Abs(v.Strike-p.Contract.Strike) < 1e-9
	}
	return strings.EqualFold(v.Symbol, p.Symbol) && equivalentStockSecType(v.SecType, p.SecType)
}

func equivalentStockSecType(a, b string) bool {
	norm := func(s string) string {
		s = strings.ToUpper(strings.TrimSpace(s))
		// Position rows carry the wire label "STOCK"; order views carry
		// "STK". Both must normalize together or conid-less orders (manual
		// CLI previews, especially non-US) match no position and get falsely
		// classified as uncovered (seen live in a paper rehearsal).
		if s == "ETF" || s == "STOCK" {
			return "STK"
		}
		return s
	}
	return norm(a) == norm(b)
}

// previewNotSubmitEligibleBlockers keeps the stable blocker code but carries
// the broker's own WhatIf verdict as the message when one exists — "error
// code 110: price does not conform to the minimum price variation" is
// actionable, "did not make this submit-eligible" is not. Every surface that
// renders blockers (SPA leg rows, CLI JSON) gets the concrete cause for free.
func previewNotSubmitEligibleBlockers(preview *rpc.OrderPreviewResult) []rpc.TradingBlocker {
	blocker := rpc.TradingBlocker{
		Code:    "preview_not_submit_eligible",
		Message: "broker WhatIf did not make this proposal submit-eligible",
		Action:  "Resolve broker WhatIf availability and preview again before submitting a broker-managed stop.",
	}
	if preview != nil {
		if cause := strings.TrimSpace(preview.WhatIf.Message); cause != "" {
			blocker.Message = truncateBlockerCause(cause)
		}
		if action := strings.TrimSpace(preview.WhatIf.Action); action != "" {
			blocker.Action = action
		}
	}
	return []rpc.TradingBlocker{blocker}
}

// truncateBlockerCause bounds broker-originated text so a verbose reject
// cannot flood the mobile leg rows or the journal.
func truncateBlockerCause(s string) string {
	const maxRunes = 200
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}

func (e *proposalEngine) Ignore(p rpc.TradeProposalIgnoreParams) rpc.TradeProposalIgnoreResult {
	now := e.clock()
	key := strings.TrimSpace(p.Key)
	revision := strings.TrimSpace(p.Revision)
	if key == "" {
		return rpc.TradeProposalIgnoreResult{Accepted: false, Message: "proposal key is required", AsOf: now}
	}
	scope := e.currentScope()
	if !brokerScopeConcrete(scope) {
		return rpc.TradeProposalIgnoreResult{Accepted: false, Key: key, Revision: strings.TrimSpace(p.Revision), Message: "proposal ignore requires a concrete account and paper/live mode", AsOf: now}
	}
	snap := e.Snapshot(false)
	refuse := func(message string) rpc.TradeProposalIgnoreResult {
		return rpc.TradeProposalIgnoreResult{Accepted: false, Key: key, Revision: revision, Message: message, AsOf: now}
	}
	if snap.LoadedFromState || !sameBrokerScope(recordScope(snap.Broker, snap.AccountID, snap.AccountMode), scope) {
		return refuse("proposal ignore requires a current snapshot for the connected account and mode; refresh proposals")
	}
	if snap.Revision == "" {
		return refuse("proposal revision is stale; refresh proposals before ignoring")
	}
	served, ok := servedProposal(snap, key)
	if ok && revision != "" && revision != served.Revision {
		return refuse("proposal revision is stale; refresh proposals before ignoring")
	}
	if !ok || served.Revision == "" {
		return refuse("proposal key is not present in the current snapshot")
	}
	// An omitted revision means the currently served proposal, never an
	// arbitrary future key. Persist the revision the dismissal actually saw.
	revision = served.Revision
	ev := proposalEvent{At: now, Type: "ignored", Key: key, Revision: revision, Reason: strings.TrimSpace(p.Reason), Message: "proposal ignored",
		AccountID:   scope.Account,
		AccountMode: scope.Mode,
		Broker:      scope.brokerField()}
	if err := e.appendEvent(ev); err != nil {
		return rpc.TradeProposalIgnoreResult{Accepted: false, Key: key, Revision: strings.TrimSpace(p.Revision), Message: "proposal ignore was not persisted", AsOf: now}
	}
	e.mu.Lock()
	if e.ignored == nil {
		e.ignored = map[string]struct{}{}
	}
	e.ignored[scopedIgnoreKey(scope, key)] = struct{}{}
	e.mu.Unlock()
	return rpc.TradeProposalIgnoreResult{Accepted: true, Key: key, Revision: revision, Message: "proposal ignored", AsOf: now}
}

func (e *proposalEngine) revalidatedProposal(ctx context.Context, key, revision string, forPreparation bool) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
	key, revision = strings.TrimSpace(key), strings.TrimSpace(revision)
	if key == "" || revision == "" {
		return rpc.TradeProposal{}, []rpc.TradingBlocker{{Code: "bad_request", Message: "proposal key and revision are required"}}, nil
	}
	preparing := ""
	if forPreparation {
		preparing = key
	}
	snap, err := e.refreshServed(ctx, false, preparing)
	if err != nil && len(snap.Proposals) == 0 {
		return rpc.TradeProposal{}, snap.Blockers, err
	}
	if len(snap.Blockers) > 0 && len(snap.Proposals) == 0 {
		return rpc.TradeProposal{}, snap.Blockers, nil
	}
	if len(snap.AutoTrade.Blockers) > 0 {
		return rpc.TradeProposal{}, snap.AutoTrade.Blockers, nil
	}
	prop, ok := servedProposal(snap, key)
	if !ok {
		return rpc.TradeProposal{}, []rpc.TradingBlocker{{Code: "proposal_not_found", Message: "proposal key is not present in the current snapshot"}}, nil
	}
	if prop.Revision != revision {
		return rpc.TradeProposal{}, []rpc.TradingBlocker{{Code: "stale_revision", Message: "proposal revision is stale; refresh proposals before preview or submit"}}, nil
	}
	if len(snap.Blockers) > 0 {
		return prop, mergeTradingBlockers(snap.Blockers, prop.Blockers), nil
	}
	return prop, prop.Blockers, nil
}

func proposalOrderPreviewParams(prop rpc.TradeProposal, qty, timeoutMs int) rpc.OrderPreviewParams {
	orderType := strings.ToUpper(strings.TrimSpace(prop.OrderType))
	if orderType == "" {
		orderType = rpc.OrderTypeLMT
	}
	strategy := rpc.OrderStrategyPatientLimit
	if orderType == rpc.OrderTypeTRAIL || orderType == rpc.OrderTypeTRAILLIMIT {
		strategy = rpc.OrderStrategyBrokerTrail
	}
	trail := cloneTrailSpec(prop.Trail)
	params := rpc.OrderPreviewParams{Action: prop.Action, Contract: prop.Contract, Quantity: qty, OrderType: orderType, Trail: trail, TriggerMethod: proposalTriggerMethod(prop), Strategy: strategy, TIF: proposalTIF(prop), OutsideRTH: prop.OutsideRTH, TimeoutMs: timeoutMs, Source: proposalOrderSource,
		Bond: cashSweepOrderTerms(prop), FX: currencyLevelingOrderTerms(prop)}
	if prop.Bucket == rpc.TradeProposalBucketStrategyRebalance && prop.Core != nil {
		// The entry's own row: the mandate gate places its units in the
		// entry's sleeve (strategy_placement.go), never by contract alone.
		params.RegisterEntry = prop.Core.Strategy
	}
	if isIndexFutureContract(prop.Contract) {
		// The reduction's close of the hedge: at the ask, the mirror of the
		// sale at the bid, and the only way the future's path prices a limit.
		params.Strategy, params.Allowance = rpc.OrderStrategyAllowanceLimit, &rpc.OrderAllowanceLimit{}
	}
	return params
}

// proposalTIF normalizes a proposal's TIF for preview params and the
// drift gate; proposals persisted before the field existed mean DAY.
func proposalTIF(prop rpc.TradeProposal) string {
	tif := strings.ToUpper(strings.TrimSpace(prop.TIF))
	if tif == "" {
		return rpc.OrderTIFDay
	}
	return tif
}

func proposalTriggerMethod(prop rpc.TradeProposal) int {
	if prop.TriggerMethod != rpc.OrderTriggerMethodDefault {
		return prop.TriggerMethod
	}
	if isTrailOrderType(prop.OrderType) && trailTriggerDefaultsToLast(prop.Contract) {
		return rpc.OrderTriggerMethodLast
	}
	return rpc.OrderTriggerMethodDefault
}

// trailingStopTIFDetail spells out the lifetime consequence of the bucket
// TIF on the proposal itself, where the operator reviews it.
func trailingStopTIFDetail(tif string, optionPremiumTrail bool) string {
	if strings.EqualFold(tif, rpc.OrderTIFGTC) {
		if optionPremiumTrail {
			return "tif=GTC: stop persists until filled or cancelled; theta decay alone walks the premium into the stop eventually"
		}
		return "tif=GTC: stop persists across sessions until filled or cancelled"
	}
	if optionPremiumTrail {
		return "tif=DAY: option trail expires at the session close and provides no overnight order; GTC is unsupported in option-exit V1"
	}
	return "tif=DAY: stop expires at the session close and does not cover overnight gaps; set tif = \"GTC\" in [buckets.trailing_stop] to persist"
}

func selectedProposalQty(prop rpc.TradeProposal, requested int) int {
	if requested <= 0 {
		return prop.Quantity
	}
	return max(1, min(requested, prop.MaxQuantity))
}

// cashAdmission is a cash row's typed bounds, checked against its preview.
type cashAdmission interface {
	previewBlockers(preview *rpc.OrderPreviewResult) []rpc.TradingBlocker
}

// cashAuthorityAdmission returns the typed bounds the [cash] authority admits
// prop under: a currency_leveling conversion, whose effect on the pair says
// nothing about a currency balance, or a cash_sweep bill buy, which still
// spends cash when it covers a short, so its reserve and fee checks always
// run. Anything else is not a cash admission.
func cashAuthorityAdmission(prop rpc.TradeProposal) (cashAdmission, bool) {
	if x, ok := currencyLevelingReduceException(prop); ok {
		return x, true
	}
	if x, ok := cashSweepOpenException(prop); ok {
		return x, true
	}
	return nil, false
}

// closeReduceBlockers is protection's check: the row and its preview close or
// reduce a position, and a conversion is never protection.
func closeReduceBlockers(prop rpc.TradeProposal, preview *rpc.OrderPreviewResult) []rpc.TradingBlocker {
	var out []rpc.TradingBlocker
	if !proposalCloseReduceEffect(prop.PositionEffect) {
		out = append(out, rpc.TradingBlocker{Code: "proposal_effect_not_close_reduce", Message: fmt.Sprintf("proposal effect %q is not close/reduce", prop.PositionEffect), Action: "Refresh proposals so the daemon can rebuild a close/reduce-only recommendation."})
	}
	switch {
	case strings.EqualFold(preview.Draft.Contract.SecType, "CASH") || strings.EqualFold(prop.SecType, "CASH"):
		out = append(out, rpc.TradingBlocker{Code: "preview_effect_not_close_reduce", Message: "a conversion passes only as a currency_leveling row inside its bounds, under the [cash] authority", Action: "Refresh proposals and preview a currency_leveling row."})
	case proposalCloseReduceEffect(preview.Position.Effect):
	default:
		out = append(out, rpc.TradingBlocker{Code: "preview_effect_not_close_reduce", Message: fmt.Sprintf("preview effect %q is not close/reduce", preview.Position.Effect), Action: "Refresh positions and preview again; proposal submit cannot open, increase, or flip exposure."})
	}
	return out
}

func proposalPreviewSafetyBlockers(prop rpc.TradeProposal, preview *rpc.OrderPreviewResult) []rpc.TradingBlocker {
	var blockers []rpc.TradingBlocker
	add := func(code, message, action string) {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{Code: code, Message: message, Action: action})
	}
	if preview == nil {
		add("proposal_preview_missing", "proposal preview result is unavailable", "Refresh and preview the proposal again before submit.")
		return blockers
	}
	// Protection is close-or-reduce only. A cash row the [cash] authority
	// admits, the sweep's bill buy (decision O1) or a leveling conversion,
	// is judged by its own typed
	// bounds instead (cash_sweep_orders.go, currency_leveling_orders.go),
	// and so is the core sleeve's buy of its own contract within its sized
	// quantity (core_rebalance.go, core-sleeve.md review S4); everything
	// else, a sweep redemption and a core sale included, by close/reduce.
	if admitted, ok := cashAuthorityAdmission(prop); ok {
		for _, b := range admitted.previewBlockers(preview) {
			add(b.Code, b.Message, b.Action)
		}
	} else if x, ok := coreOpenExceptionFor(prop); ok {
		for _, b := range x.previewBlockers(preview) {
			add(b.Code, b.Message, b.Action)
		}
	} else {
		for _, b := range closeReduceBlockers(prop, preview) {
			add(b.Code, b.Message, b.Action)
		}
	}
	// BOND is admitted for a cash_sweep row's own bill only, and a bill buy
	// only while the broker's WhatIf agrees with its assumed unit.
	if !(proposalSupportedSecType(prop.SecType) && proposalSupportedSecType(preview.Draft.Contract.SecType)) && !hedgeCloseAdmitted(prop, preview) && !cashSweepBondAdmitted(prop, preview) && !currencyLevelingAdmitted(prop, preview) {
		add("unsupported_security_type", "protection proposals support single-leg STK/ETF/OPT orders, BOND only for a cash_sweep row's own bill, CASH only for a currency_leveling row's own conversion and FUT only for the mandate reduction's buy-back of the index hedge", "Use a manual workflow for unsupported instruments.")
	}
	if b, mismatch, _ := cashSweepBillUnitCheck(prop, preview); mismatch {
		add(b.Code, b.Message, b.Action)
	}
	for _, b := range cashSweepPreviewNotionalBlockers(prop, preview) {
		add(b.Code, b.Message, b.Action)
	}
	for _, b := range cashSweepEconomicsBlockers(prop, preview) {
		add(b.Code, b.Message, b.Action)
	}
	if !proposalSupportedOrderType(preview.Draft.OrderType) {
		add("unsupported_order_type", fmt.Sprintf("proposal order type %q is not supported", preview.Draft.OrderType), "Refresh proposals and preview a supported close/reduce order.")
	}
	previewTIF := strings.ToUpper(strings.TrimSpace(preview.Draft.TIF))
	switch {
	case previewTIF != rpc.OrderTIFDay && previewTIF != rpc.OrderTIFGTC:
		add("unsupported_tif", fmt.Sprintf("proposal time-in-force %q is not DAY or GTC", preview.Draft.TIF), "Refresh proposals and preview a supported time-in-force.")
	case previewTIF != proposalTIF(prop):
		add("tif_drift", fmt.Sprintf("preview time-in-force %q does not match proposal time-in-force %q", preview.Draft.TIF, proposalTIF(prop)), "Refresh proposals and preview again.")
	}
	if strings.EqualFold(preview.Draft.Contract.SecType, "OPT") && preview.Draft.OutsideRTH {
		add("option_outside_rth", "option protection proposals must not request outside_rth", "Refresh proposals and preview during the supported option session.")
	}
	if preview.Draft.Quantity <= 0 || preview.Draft.Quantity > prop.MaxQuantity {
		add("quantity_outside_position", fmt.Sprintf("proposal preview quantity %d exceeds close/reduce cap %d", preview.Draft.Quantity, prop.MaxQuantity), "Refresh positions and preview a quantity within the current position.")
	}
	if prop.OptionExit != nil && preview.Draft.Quantity != prop.MaxQuantity {
		add("option_exit_full_quantity_required", fmt.Sprintf("option exit preview quantity %d does not equal the full exact-contract quantity %d", preview.Draft.Quantity, prop.MaxQuantity), "Refresh positions and preview the full exact-contract option exit.")
	}
	if prop.OptionExit != nil {
		before := preview.Position.Before
		full := !math.IsNaN(before) && !math.IsInf(before, 0) && before > 0 &&
			math.Abs(before-math.Round(before)) <= 1e-9 && int(math.Round(before)) == preview.Draft.Quantity &&
			preview.Draft.Quantity == prop.MaxQuantity && preview.Position.Effect == rpc.OrderPositionEffectClose
		if !full {
			add("option_exit_fresh_full_close_required", "fresh preview evidence does not prove a full close of the current long exact-contract position", "Refresh positions and preview the full exact-contract close again.")
		}
		if !sameOptionExitContract(prop.Contract, preview.Draft.Contract) {
			add("option_exit_contract_drift", "preview exact contract does not match the option-exit proposal", "Refresh proposals and preview the exact contract again.")
		}
		for _, blocker := range optionExitPreviewDecisionBlockers(prop, preview) {
			add(blocker.Code, blocker.Message, blocker.Action)
		}
	}
	if !strings.EqualFold(preview.Draft.Action, prop.Action) {
		add("action_drift", fmt.Sprintf("preview action %q does not match proposal action %q", preview.Draft.Action, prop.Action), "Refresh proposals and preview again.")
	}
	expectedTriggerMethod := proposalTriggerMethod(prop)
	if preview.Draft.TriggerMethod != expectedTriggerMethod {
		add("trigger_method_drift", fmt.Sprintf("preview trigger_method %d does not match proposal trigger_method %d", preview.Draft.TriggerMethod, expectedTriggerMethod), "Refresh proposals and preview again.")
	}
	propOrderType := strings.ToUpper(strings.TrimSpace(prop.OrderType))
	if propOrderType == "" {
		propOrderType = rpc.OrderTypeLMT
	}
	if strings.ToUpper(strings.TrimSpace(preview.Draft.OrderType)) != propOrderType {
		add("order_type_drift", fmt.Sprintf("preview order type %q does not match proposal order type %q", preview.Draft.OrderType, prop.OrderType), "Refresh proposals and preview again.")
	}
	if isTrailOrderType(preview.Draft.OrderType) {
		switch {
		case prop.Trail == nil:
			add("proposal_trail_missing", "proposal is missing broker-side trail fields", "Refresh proposals and preview again.")
		case preview.Draft.Trail == nil:
			add("trail_missing", "proposal preview is missing broker-side trail fields", "Refresh proposals and preview again.")
		default:
			for _, blocker := range proposalTrailDriftBlockers(prop.Trail, preview.Draft.Trail) {
				add(blocker.Code, blocker.Message, blocker.Action)
			}
		}
	}
	if strings.TrimSpace(preview.Draft.Source) != proposalOrderSource {
		add("source_drift", "proposal preview source does not match the protection proposal engine", "Refresh proposals and preview again.")
	}
	return blockers
}

func optionExitPreviewDecisionBlockers(prop rpc.TradeProposal, preview *rpc.OrderPreviewResult) []rpc.TradingBlocker {
	if prop.OptionExit == nil || preview == nil {
		return nil
	}
	var blockers []rpc.TradingBlocker
	add := func(code, message string) {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{
			Code: code, Message: message,
			Action: "Refresh proposals and preview again from current exact-contract evidence.",
		})
	}
	exit := prop.OptionExit
	quote := preview.Quote
	quantity := preview.Position.Before
	multiplier := preview.Position.Multiplier
	costPremium := 0.0
	if multiplier > 0 && preview.Position.AverageCost > 0 &&
		!math.IsNaN(preview.Position.AverageCost) && !math.IsInf(preview.Position.AverageCost, 0) {
		costPremium = preview.Position.AverageCost / float64(multiplier)
	}
	sessionOpen := quote.SessionContext != nil && quote.SessionContext.IsOpen
	// The newer quote and position are re-evaluated against the moneyness
	// evidence and the high water the proposal was generated with; a changed
	// cost basis or quantity drops that high water, as at generation.
	in := risk.OptionExitInput{
		ConID: preview.Draft.Contract.ConID, Quantity: quantity, Multiplier: multiplier,
		AvgCost: preview.Position.AverageCost, DTE: exit.DTE,
		DirectionalIntent: true, Standalone: true, EconomicRoleAllowed: true,
		QuoteLive: rpc.IsLiveDataType(quote.DataType), QuoteFresh: !quote.Stale && !quote.PriceAt.IsZero(),
		SessionOpen: sessionOpen, Right: preview.Draft.Contract.Right, Strike: preview.Draft.Contract.Strike,
	}
	if quote.Bid != nil {
		in.Bid = *quote.Bid
	}
	if quote.Ask != nil {
		in.Ask = *quote.Ask
	}
	if exit.UnderlyingPrice != nil {
		in.Underlying = *exit.UnderlyingPrice
	}
	if exit.HighWaterPerShare != nil && exit.CostBasisPremium != nil {
		in.CarriedHighWater = risk.OptionExitHighWater{PerShare: *exit.HighWaterPerShare, CostPremium: *exit.CostBasisPremium, Quantity: prop.PositionQuantity}
	}
	decision := risk.EvaluateOptionExit(in, risk.OptionExitPolicy{
		MinDTE: exit.MinDTE, LossExitPct: exit.LossExitPct, ProfitArmGainPct: exit.ProfitArmGainPct,
		ProfitTrailPct: exit.ProfitTrailPct, LockedGainPct: exit.LockedGainPct,
		MinTrailPct: exit.MinTrailPct, MaxTrailPct: exit.MaxTrailPct,
		MaxSpreadPctOfMid: exit.MaxSpreadPctOfMid, MinTrailAbs: exit.MinTrailAbs,
		SpreadMultiple: exit.SpreadMultiple, ExpiryCloseDTE: exit.ExpiryCloseDTE,
	})
	if exit.CostBasisPremium == nil || !floatEqual(*exit.CostBasisPremium, costPremium) {
		add("option_exit_cost_basis_changed", "fresh exact-contract average cost no longer matches the proposal")
		return blockers
	}
	if len(decision.Blockers) > 0 {
		add("option_exit_preview_policy_blocked", "fresh preview quote or position no longer satisfies option-exit policy")
		return blockers
	}
	if decision.Action != exit.Kind {
		add("option_exit_threshold_changed", "fresh preview evidence no longer selects the proposal's option-exit action")
		return blockers
	}
	if decision.Action != risk.OptionExitActionProfitTrail {
		return blockers
	}
	if preview.Draft.Trail == nil || preview.Draft.Trail.TrailingPercent == nil || preview.Draft.Trail.TrailingAmount != nil {
		add("option_exit_preview_trail_missing", "fresh preview is missing the approved native percentage premium trail")
		return blockers
	}
	// The trail is measured from its high water, as at generation.
	trailRef := decision.HighWater
	tick := trailMinimumTick(preview.Draft.Contract, trailRef)
	expectedAmount := ceilPriceToTick(decision.TrailAmount, tick)
	expectedPct := expectedAmount / trailRef * 100
	expectedStop := trailingStopInitialPriceForContract(prop.Action, trailRef, expectedAmount, preview.Draft.Contract)
	if !risk.OptionExitTrailPctWithinBounds(trailRef, expectedAmount, exit.MinTrailPct, exit.MaxTrailPct) {
		add("option_trail_outside_policy_bounds", "fresh rounded broker trail is outside the approved percentage range")
	}
	if !risk.OptionExitLockedGainMet(decision.CostPremium, expectedStop, exit.LockedGainPct) {
		add("option_trail_locked_gain_not_met", "fresh rounded broker trail no longer preserves the approved locked gain")
	}
	if !floatEqual(*preview.Draft.Trail.TrailingPercent, expectedPct) ||
		!floatEqual(preview.Draft.Trail.InitialStopPrice, expectedStop) {
		add("option_exit_quote_drift", "fresh exact-contract quote changes the approved trail percentage or initial stop")
	}
	return blockers
}

func proposalTrailDriftBlockers(proposal, preview *rpc.OrderTrailSpec) []rpc.TradingBlocker {
	var blockers []rpc.TradingBlocker
	add := func(code, message string) {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{
			Code:    code,
			Message: message,
			Action:  "Refresh proposals and preview again before submitting a broker-managed stop.",
		})
	}
	if !strings.EqualFold(strings.TrimSpace(proposal.OffsetType), strings.TrimSpace(preview.OffsetType)) {
		add("trail_offset_type_drift", fmt.Sprintf("preview trail offset type %q does not match proposal offset type %q", preview.OffsetType, proposal.OffsetType))
	}
	if !floatPtrEqual(proposal.TrailingPercent, preview.TrailingPercent) {
		add("trail_percent_drift", "preview trailing_percent does not match proposal trailing_percent")
	}
	if !floatPtrEqual(proposal.TrailingAmount, preview.TrailingAmount) {
		add("trail_amount_drift", "preview trailing_amount does not match proposal trailing_amount")
	}
	if !floatPtrEqual(proposal.LimitOffset, preview.LimitOffset) {
		add("trail_limit_offset_drift", "preview limit_offset does not match proposal limit_offset")
	}
	if !floatEqual(proposal.InitialStopPrice, preview.InitialStopPrice) {
		add("trail_initial_stop_drift", "preview initial_stop_price does not match proposal initial_stop_price")
	}
	return blockers
}

func floatPtrEqual(a, b *float64) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	default:
		return math.Abs(*a-*b) < 1e-9
	}
}

func floatEqual(a, b float64) bool {
	return math.Abs(a-b) < 1e-9
}

func proposalSupportedOrderType(orderType string) bool {
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case rpc.OrderTypeLMT, rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		return true
	default:
		return false
	}
}

func isTrailOrderType(orderType string) bool {
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		return true
	default:
		return false
	}
}

func cloneTrailSpec(in *rpc.OrderTrailSpec) *rpc.OrderTrailSpec {
	if in == nil {
		return nil
	}
	out := *in
	out.TrailingPercent = cloneFloat64Ptr(in.TrailingPercent)
	out.TrailingAmount = cloneFloat64Ptr(in.TrailingAmount)
	out.LimitOffset = cloneFloat64Ptr(in.LimitOffset)
	return &out
}

func cloneTrailSizing(in *rpc.TradeProposalTrailSizing) *rpc.TradeProposalTrailSizing {
	if in == nil {
		return nil
	}
	out := *in
	out.ReferencePrice = cloneFloat64Ptr(in.ReferencePrice)
	out.ChosenAmount = cloneFloat64Ptr(in.ChosenAmount)
	out.InitialStopPrice = cloneFloat64Ptr(in.InitialStopPrice)
	out.ATR14 = cloneFloat64Ptr(in.ATR14)
	out.ATRPct = cloneFloat64Ptr(in.ATRPct)
	out.ATRMultiplier = cloneFloat64Ptr(in.ATRMultiplier)
	out.ATRCandidatePct = cloneFloat64Ptr(in.ATRCandidatePct)
	out.SpreadPct = cloneFloat64Ptr(in.SpreadPct)
	out.SpreadMultiplier = cloneFloat64Ptr(in.SpreadMultiplier)
	out.SpreadFloorPct = cloneFloat64Ptr(in.SpreadFloorPct)
	out.MissingReasons = append([]string(nil), in.MissingReasons...)
	return &out
}

func cloneOptionExit(in *rpc.TradeProposalOptionExit) *rpc.TradeProposalOptionExit {
	if in == nil {
		return nil
	}
	out := *in
	if in.EconomicEvidence != nil {
		out.EconomicEvidence = new(*in.EconomicEvidence)
	}
	out.CostBasisPremium = cloneFloat64Ptr(in.CostBasisPremium)
	out.ReferencePrice = cloneFloat64Ptr(in.ReferencePrice)
	out.ReturnPct = cloneFloat64Ptr(in.ReturnPct)
	out.InitialLockedGainPct = cloneFloat64Ptr(in.InitialLockedGainPct)
	out.UnderlyingPrice = cloneFloat64Ptr(in.UnderlyingPrice)
	out.HighWaterPerShare = cloneFloat64Ptr(in.HighWaterPerShare)
	return &out
}

func cloneExecutionSemantics(in *rpc.TradeProposalExecutionSemantics) *rpc.TradeProposalExecutionSemantics {
	if in == nil {
		return nil
	}
	out := *in
	out.ReferencePrice = cloneFloat64Ptr(in.ReferencePrice)
	return &out
}

func cloneProposalBudget(in *rpc.TradeProposalBudget) *rpc.TradeProposalBudget {
	if in == nil {
		return nil
	}
	out := *in
	out.LineExcessBase = cloneFloat64Ptr(in.LineExcessBase)
	out.TotalExcessBase = cloneFloat64Ptr(in.TotalExcessBase)
	out.PremiumExcessBase = cloneFloat64Ptr(in.PremiumExcessBase)
	out.UnrealizedPnLBase = cloneFloat64Ptr(in.UnrealizedPnLBase)
	return &out
}

func cloneBudgetStatus(in *rpc.TradeProposalBudgetStatus) *rpc.TradeProposalBudgetStatus {
	if in == nil {
		return nil
	}
	out := *in
	out.DeclaredRiskCapitalBase = cloneFloat64Ptr(in.DeclaredRiskCapitalBase)
	out.MeasuredPremiumBase = cloneFloat64Ptr(in.MeasuredPremiumBase)
	out.MeasuredPctOfRiskCapital = cloneFloat64Ptr(in.MeasuredPctOfRiskCapital)
	out.TotalExcessBase = cloneFloat64Ptr(in.TotalExcessBase)
	out.PremiumPctOfNLV = cloneFloat64Ptr(in.PremiumPctOfNLV)
	out.NLVBase = cloneFloat64Ptr(in.NLVBase)
	out.AvailableFundsBase = cloneFloat64Ptr(in.AvailableFundsBase)
	out.PremiumExcessBase = cloneFloat64Ptr(in.PremiumExcessBase)
	out.Candidates, out.Plan = cloneBudgetCandidates(in.Candidates), slices.Clone(in.Plan)
	return &out
}

func cloneStopRisk(in *rpc.TradeProposalStopRisk) *rpc.TradeProposalStopRisk {
	if in == nil {
		return nil
	}
	out := *in
	out.ReferencePrice = cloneFloat64Ptr(in.ReferencePrice)
	out.StopPrice = cloneFloat64Ptr(in.StopPrice)
	out.Distance = cloneFloat64Ptr(in.Distance)
	out.DistancePct = cloneFloat64Ptr(in.DistancePct)
	out.EstimatedLoss = cloneFloat64Ptr(in.EstimatedLoss)
	out.EstimatedLossBase = cloneFloat64Ptr(in.EstimatedLossBase)
	out.EstimatedLossPctNLV = cloneFloat64Ptr(in.EstimatedLossPctNLV)
	out.WarningCodes = append([]string(nil), in.WarningCodes...)
	if in.GapScenario != nil {
		gap := *in.GapScenario
		gap.AssumedExecutionPrice = cloneFloat64Ptr(in.GapScenario.AssumedExecutionPrice)
		gap.EstimatedLoss = cloneFloat64Ptr(in.GapScenario.EstimatedLoss)
		gap.EstimatedLossBase = cloneFloat64Ptr(in.GapScenario.EstimatedLossBase)
		gap.EstimatedLossPctNLV = cloneFloat64Ptr(in.GapScenario.EstimatedLossPctNLV)
		out.GapScenario = &gap
	}
	return &out
}

func cloneStopLadder(in []rpc.TradeProposalStopLadderStep) []rpc.TradeProposalStopLadderStep {
	out := append([]rpc.TradeProposalStopLadderStep(nil), in...)
	for i := range out {
		out[i].Percent = cloneFloat64Ptr(in[i].Percent)
		out[i].StopPrice = cloneFloat64Ptr(in[i].StopPrice)
		out[i].EstimatedLoss = cloneFloat64Ptr(in[i].EstimatedLoss)
		out[i].EstimatedLossBase = cloneFloat64Ptr(in[i].EstimatedLossBase)
		out[i].EstimatedLossPctNLV = cloneFloat64Ptr(in[i].EstimatedLossPctNLV)
		out[i].ReferencePrice = cloneFloat64Ptr(in[i].ReferencePrice)
	}
	return out
}

func mergeTradingBlockers(first, second []rpc.TradingBlocker) []rpc.TradingBlocker {
	out := append([]rpc.TradingBlocker(nil), first...)
	for _, blocker := range second {
		out = appendTradingBlockerOnce(out, blocker)
	}
	return out
}

func proposalCloseReduceEffect(effect string) bool {
	switch effect {
	case rpc.OrderPositionEffectClose, rpc.OrderPositionEffectReduce:
		return true
	default:
		return false
	}
}

func sanitizeProposalPreviewForProposal(in *rpc.OrderPreviewResult, prop rpc.TradeProposal) *rpc.TradeProposalOrderPreview {
	if in == nil {
		return nil
	}
	return &rpc.TradeProposalOrderPreview{PreviewTokenID: in.PreviewTokenID, PreviewTokenScope: in.PreviewTokenScope, PreviewTokenExpiresAt: in.PreviewTokenExpiresAt, TokenMinted: in.TokenMinted, SubmitEligible: in.SubmitEligible, Mode: in.Mode, Account: in.Account, Endpoint: in.Endpoint, ClientID: in.ClientID, Draft: in.Draft, Quote: in.Quote, Position: in.Position, ExecutionSemantics: cloneExecutionSemantics(prop.ExecutionSemantics), StopRisk: cloneStopRisk(prop.StopRisk), CashSweepEconomics: cashSweepEconomicsAdvisory(prop, in), Notional: in.Notional, MaxNotional: in.MaxNotional, WhatIf: in.WhatIf, Warnings: append([]rpc.DataWarning(nil), in.Warnings...), AsOf: in.AsOf}
}

func (e *proposalEngine) installSnapshot(snap rpc.TradeProposalSnapshot, show bool, extraEvents ...proposalEvent) error {
	if e.server != nil && proposalSnapshotPersistable(snap) && proposalAuthoritySnapshotValid(snap) {
		// The producer records every breach, even while no Desk reader is
		// running. Keep the latch and publication ordered with authority reads:
		// a failed receipt cannot publish a newer within view and forget a hold.
		e.server.engines.mandateEpisode.mu.Lock()
		defer e.server.engines.mandateEpisode.mu.Unlock()
		e.mu.Lock()
		previous := rpc.CloneMandateStatus(e.snapshot.MandateReduction)
		e.mu.Unlock()
		for _, status := range []*rpc.TradeProposalMandateStatus{previous, snap.MandateReduction} {
			episode := ""
			if status != nil {
				episode = status.Episode
			}
			if _, err := e.server.lastMandateEpisodeLocked(context.Background(), episode, snap.AsOf); err != nil {
				return fmt.Errorf("persist proposal mandate hold: %w", err)
			}
		}
	}
	e.mu.Lock()
	prevRevision := e.snapshot.Revision
	prevMarkDate := e.snapshot.AsOf.Format(time.DateOnly)
	e.mu.Unlock()
	// "generated" events and daily outcome marks record new generation
	// work. At a 30s cadence most refreshes re-derive a revision-identical
	// proposal set; appending per-proposal duplicates would grow the
	// event stream many times faster and rescan the outcomes journal per
	// proposal per cycle for nothing. Marks still pass on a date
	// change: their identity is daily (proposalOutcomeIdentity includes
	// MarkDate), so a revision frozen across midnight still owes the new
	// day's mark.
	newRevision := snap.Revision != prevRevision
	newMarkDate := snap.AsOf.Format(time.DateOnly) != prevMarkDate
	var generated []proposalEvent
	if newRevision {
		generated = append(generated, extraEvents...)
		for _, prop := range snap.Proposals {
			ev := proposalEventForProposal("generated", prop, snap.AsOf, "", "", "proposal generated")
			ev.AccountID = snap.AccountID
			ev.AccountMode = snap.AccountMode
			ev.Broker = snap.Broker
			generated = append(generated, ev)
		}
	}
	// Persist the authoritative current document and its generation events in
	// one SQLite transaction before changing the served cache. A failed CAS,
	// closed database, or latched integrity error therefore leaves both the
	// previous current row and the in-memory view unchanged.
	if proposalSnapshotPersistable(snap) {
		if e.store == nil {
			return errors.New("proposal store is not attached")
		}
		digest, digestOK := proposalSnapshotContentDigest(snap)
		e.mu.Lock()
		skipSave := len(generated) == 0 && digestOK && e.lastPersisted && e.lastPersistedStore == e.store && e.lastPersistedDigest == digest
		e.mu.Unlock()
		if !skipSave {
			if err := e.store.SaveCurrentWithEvents(context.Background(), snap, generated); err != nil {
				return fmt.Errorf("persist proposal snapshot: %w", err)
			}
			if digestOK {
				e.mu.Lock()
				e.lastPersisted, e.lastPersistedDigest, e.lastPersistedStore = true, digest, e.store
				e.mu.Unlock()
			}
		}
	}
	e.replaceSnapshot(snap)
	for _, prop := range snap.Proposals {
		if (newRevision || newMarkDate) && e.server != nil && e.server.engines.proposalOutcomes != nil {
			if err := e.server.engines.proposalOutcomes.AppendMark(proposalOutcomeMarked(prop, snap.AsOf)); err != nil {
				e.server.warnf("trade proposal outcomes: append daily mark: %v", err)
			}
		}
	}
	if show {
		e.appendShownEvents(snap)
	}
	return nil
}

func (e *proposalEngine) installPreservedSnapshot(snap rpc.TradeProposalSnapshot, show bool) {
	e.replaceSnapshot(snap)
	if show {
		e.appendShownEvents(snap)
	}
}

// snapshotMaxAge is how old a cached snapshot may be and still be acted on
// without a refresh: two refresh cadences.
func (e *proposalEngine) snapshotMaxAge() time.Duration {
	if maxAge := 2 * e.cadence; maxAge > 0 {
		return maxAge
	}
	return 30 * time.Minute
}

func (e *proposalEngine) replaceSnapshot(snap rpc.TradeProposalSnapshot) {
	e.mu.Lock()
	e.snapshot = cloneProposalSnapshot(snap)
	e.mu.Unlock()
}

func (e *proposalEngine) preserveSnapshotOnRefreshFailure(scope brokerStateScope, autoStatus rpc.AutoTradeStatus, policyStatus rpc.ProtectionPolicyStatus, blockers []rpc.TradingBlocker, show bool) (rpc.TradeProposalSnapshot, bool) {
	e.mu.Lock()
	snap := cloneProposalSnapshot(e.snapshot)
	e.mu.Unlock()
	if !proposalSnapshotUsable(snap) || !sameProposalPolicy(snap, policyStatus) {
		return rpc.TradeProposalSnapshot{}, false
	}
	// Preserving last-good proposals through a transient fetch failure is
	// only safe when they were generated for the same session: a paper
	// snapshot preserved through the reconnect blips of a paper→live
	// switch would resurface paper proposals under live.
	if !sameBrokerScope(recordScope(snap.Broker, snap.AccountID, snap.AccountMode), scope) {
		if e.server != nil {
			e.server.warnf("trade proposals: dropping preserved snapshot on refresh failure: snapshot scope %q/%q does not match connected session %q/%q", snap.AccountID, snap.AccountMode, scope.Account, scope.Mode)
		}
		return rpc.TradeProposalSnapshot{}, false
	}
	snap.AutoTrade = autoStatus
	snap.PolicyStatus = policyStatus
	snap.Trading = autoStatus.Trading
	merged := append([]rpc.TradingBlocker(nil), blockers...)
	for _, blocker := range snap.Blockers {
		merged = appendTradingBlockerOnce(merged, blocker)
	}
	snap.Blockers = merged
	e.installPreservedSnapshot(snap, show)
	return snap, true
}

func proposalSnapshotUsable(snap rpc.TradeProposalSnapshot) bool {
	return snap.Kind == rpc.TradeProposalSnapshotKind && snap.Revision != "" && snap.Revision != "empty" && len(snap.Proposals) > 0
}

// proposalSnapshotPersistable reports whether snap is a generated,
// concretely scoped snapshot (including a legitimate zero-proposal
// generation) rather than a transient error/unscoped shell. Only these
// are written to disk; see replaceSnapshot.
func proposalSnapshotPersistable(snap rpc.TradeProposalSnapshot) bool {
	return snap.Revision != "" && snap.Revision != "empty" &&
		brokerScopeConcrete(recordScope(snap.Broker, snap.AccountID, snap.AccountMode))
}

func sameProposalPolicy(snap rpc.TradeProposalSnapshot, status rpc.ProtectionPolicyStatus) bool {
	if snap.EffectivePolicyFingerprint.Key != "" || status.EffectiveFingerprint.Key != "" {
		if snap.EffectivePolicyFingerprint.Key != "" {
			return snap.PolicyID == status.PolicyID && sameEffectivePolicy(snap.EffectivePolicyFingerprint, status.EffectiveFingerprint)
		}
		// A legacy snapshot may be reused only against its exact validated provenance.
		return snap.PolicyID == status.PolicyID && snap.PolicyVersion == status.PolicyVersion && snap.PolicyFingerprint.Key != "" && snap.PolicyFingerprint == status.Fingerprint
	}

	if snap.PolicyID != "" && status.PolicyID != "" && snap.PolicyID != status.PolicyID {
		return false
	}
	if snap.PolicyVersion != 0 && status.PolicyVersion != 0 && snap.PolicyVersion != status.PolicyVersion {
		return false
	}
	if snap.PolicyFingerprint.Key != "" && status.Fingerprint.Key != "" && snap.PolicyFingerprint.Key != status.Fingerprint.Key {
		return false
	}
	return true
}

func (e *proposalEngine) appendShownEvents(snap rpc.TradeProposalSnapshot) {
	for _, prop := range snap.Proposals {
		e.appendEvent(proposalEventForProposal("shown", prop, e.clock(), "", "", "proposal shown"))
	}
}

func (e *proposalEngine) appendBlocked(prop rpc.TradeProposal, key, revision string, blockers []rpc.TradingBlocker, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	} else if len(blockers) > 0 {
		msg = blockers[0].Message
	}
	ev := proposalEventForProposal("blocked", prop, e.clock(), "", "", msg)
	if ev.Key == "" {
		ev.Key = strings.TrimSpace(key)
	}
	if ev.Revision == "" {
		ev.Revision = strings.TrimSpace(revision)
	}
	e.appendEvent(ev)
}

func proposalEventForProposal(eventType string, prop rpc.TradeProposal, at time.Time, tokenID, orderRef, msg string) proposalEvent {
	ev := proposalEvent{At: at, Type: eventType, Key: prop.Key, Revision: prop.Revision, Bucket: prop.Bucket, PolicyID: prop.PolicyID, PolicyVersion: prop.PolicyVersion, PolicyFingerprint: prop.PolicyFingerprint, PreviewTokenID: tokenID, OrderRef: orderRef, Message: msg, SourceFingerprints: prop.SourceFingerprints, Shadow: prop.Shadow}
	if prop.Bucket == rpc.TradeProposalBucketStrategyRebalance && prop.Core != nil {
		// The entry's id and sleeve go with its row's events, so its fills
		// are found by the row's order reference (strategy_placement.go)
		// and scored in its sleeve.
		ev.Strategy, ev.Sleeve, ev.ConID = prop.Core.Strategy, prop.Core.Sleeve, prop.Core.ConID
	}
	return ev
}

func (e *proposalEngine) appendEvent(ev proposalEvent) error {
	if e == nil || e.store == nil {
		return errors.New("proposal store is not attached")
	}
	if ev.AccountID == "" || ev.AccountMode == "" {
		e.mu.Lock()
		if ev.AccountID == "" {
			ev.AccountID = e.snapshot.AccountID
		}
		if ev.AccountMode == "" {
			ev.AccountMode = e.snapshot.AccountMode
			ev.Broker = e.snapshot.Broker
		}
		e.mu.Unlock()
	}
	if err := e.store.AppendEvent(ev); err != nil {
		if e.server != nil {
			e.server.warnf("trade proposals: append event: %v", err)
		}
		return err
	}
	return nil
}

func (e *proposalEngine) isIgnored(scope brokerStateScope, key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.ignored[scopedIgnoreKey(scope, key)]
	return ok
}

func scopedIgnoreKey(scope brokerStateScope, key string) string {
	return strings.ToUpper(strings.TrimSpace(scope.keyAccount())) + "|" + strings.ToLower(strings.TrimSpace(scope.Mode)) + "|" + key
}

// currentScope resolves the connected broker session identity (account +
// paper/live mode) that scoped proposal state binds to.
func (e *proposalEngine) currentScope() brokerStateScope {
	if e == nil {
		return brokerStateScope{}
	}
	if e.scope != nil {
		return e.scope()
	}
	return e.server.currentBrokerStateScope()
}

// proposalScopeBlockers reports why a snapshot bound to snapAccount/snapMode
// must not be served or acted on under the current broker scope; nil means
// it matches.
func proposalScopeBlockers(snapBroker, snapAccount, snapMode string, scope brokerStateScope) []rpc.TradingBlocker {
	if !brokerScopeConcrete(scope) {
		return []rpc.TradingBlocker{proposalScopeUnscopedBlocker(scope)}
	}
	if !sameBrokerScope(recordScope(snapBroker, snapAccount, snapMode), scope) {
		return []rpc.TradingBlocker{{
			Code:    "proposal_scope_mismatch",
			Message: fmt.Sprintf("proposal snapshot was generated for account %q mode %q but the connected session is account %q mode %q", snapAccount, snapMode, scope.Account, scope.Mode),
			Action:  "Refresh proposals to regenerate them for the connected session.",
		}}
	}
	return nil
}

func proposalScopeUnscopedBlocker(scope brokerStateScope) rpc.TradingBlocker {
	return rpc.TradingBlocker{
		Code:    "account_identity_unscoped",
		Message: fmt.Sprintf("connected session has no concrete single-account identity (observed account %q mode %q); protection proposals are scoped per account and paper/live mode", scope.Account, scope.Mode),
		Action:  brokerReconnectAction(scope, "refresh proposals"),
	}
}

func (e *proposalEngine) clock() time.Time {
	if e.now != nil {
		return e.now().UTC()
	}
	return time.Now().UTC()
}

func emptyProposalSnapshot(now time.Time) rpc.TradeProposalSnapshot {
	return rpc.TradeProposalSnapshot{Kind: rpc.TradeProposalSnapshotKind, SchemaVersion: rpc.TradeProposalSnapshotSchemaVersion, AsOf: now, Revision: "empty", Proposals: []rpc.TradeProposal{}}
}

func proposalCounts(proposals []rpc.TradeProposal, baseCurrency string) rpc.TradeProposalCounts {
	var out rpc.TradeProposalCounts
	out.Total = len(proposals)
	var thetaBase, riskBase float64
	thetaBaseOK, riskBaseOK := true, true
	for _, p := range proposals {
		// A held mandate row waits for a verdict; nobody can act on it yet.
		if p.AutomaticEligible() && len(mandateHeldBlockers(p)) == 0 {
			out.Actionable++
		}
		if p.CoveredBy != "" {
			out.Covered++
		}
		out.MarketFlags += len(p.MarketFlags)
		switch p.Bucket {
		case rpc.TradeProposalBucketThetaHygiene:
			out.ThetaHygiene++
			out.ThetaPerDay += p.ThetaPerDay
			out.ThetaPerDayCurrency = mergedCurrency(out.ThetaPerDayCurrency, p.Contract.Currency)
			if p.ThetaPerDayBase != nil {
				thetaBase += *p.ThetaPerDayBase
			} else {
				thetaBaseOK = false
			}
		case rpc.TradeProposalBucketRiskReduction:
			out.RiskReduction++
			out.RiskReductionExcessNotional += p.RiskExcessNotional
			out.RiskReductionExcessCurrency = mergedCurrency(out.RiskReductionExcessCurrency, p.RiskExcessCurrency)
			if p.RiskExcessNotionalBase != nil {
				riskBase += *p.RiskExcessNotionalBase
			} else {
				riskBaseOK = false
			}
		case rpc.TradeProposalBucketTrailingStop:
			out.TrailingStop++
		case rpc.TradeProposalBucketOptionLossExit:
			out.OptionLossExit++
		case rpc.TradeProposalBucketOptionExitReview:
			out.OptionExitReview++
		case rpc.TradeProposalBucketOptionExpiryClose:
			out.OptionExpiryClose++
		case rpc.TradeProposalBucketStrategyExit:
			out.StrategyExit++
		case rpc.TradeProposalBucketBudgetReduction:
			out.BudgetReduction++
			if p.Shadow {
				out.BudgetReductionShadow++
			}
		case rpc.TradeProposalBucketMandateReduction:
			out.MandateReduction++
		case rpc.TradeProposalBucketCoreRebalance:
			out.CoreRebalance++
		case rpc.TradeProposalBucketStrategyRebalance:
			out.StrategyRebalance++
		}
	}
	// A raw sum across different local currencies is meaningless. Rather
	// than serve EUR+USD arithmetic under a fake currency label (the SPA
	// used to coerce the "MIX" sentinel to USD), omit the local aggregate;
	// the base-currency twin below carries the converted sum when every
	// contributing row converted and the account base is known.
	if out.RiskReductionExcessCurrency == "MIX" {
		out.RiskReductionExcessNotional = 0
		out.RiskReductionExcessCurrency = ""
	}
	// ThetaPerDay has no omitempty and legacy renderers print it raw, so a
	// mixed-currency sum keeps its value and only loses the label — zeroing
	// it would read as "no theta action pending", which is a lie.
	if out.ThetaPerDayCurrency == "MIX" {
		out.ThetaPerDayCurrency = ""
	}
	// Base twins: served only when every contributing proposal converted
	// (nil means unavailable, not zero) and the account base is known.
	if baseCurrency = normCcy(baseCurrency); baseCurrency != "" {
		if out.ThetaHygiene > 0 && thetaBaseOK {
			out.ThetaPerDayBase = &thetaBase
		}
		if out.RiskReduction > 0 && riskBaseOK {
			out.RiskReductionExcessNotionalBase = &riskBase
		}
		if out.ThetaPerDayBase != nil || out.RiskReductionExcessNotionalBase != nil {
			out.BaseCurrency = baseCurrency
		}
	}
	return out
}

// proposalRevisionProjection is what a revision hashes. The list revision
// fills Proposal with every row's terms; a row revision fills Row with its
// own, so the two never collide and the list's bytes are unchanged.
type proposalRevisionProjection struct {
	Policy   rpc.Fingerprint                     `json:"policy"`
	Account  string                              `json:"account"`
	Mode     string                              `json:"mode"`
	Sources  rpc.TradeProposalSourceFingerprints `json:"sources"`
	Proposal []string                            `json:"proposal"`
	Row      []string                            `json:"row,omitempty"`
}

func newProposalRevisionProjection(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope brokerStateScope) proposalRevisionProjection {
	stableSources := sources
	if sources.EffectiveRulebook.Key != "" {
		stableSources.Rulebook = &sources.EffectiveRulebook
	}
	stableSources.EffectiveRulebook = rpc.Fingerprint{}
	// Regime and market-event evidence are informative for ranking and blockers,
	// but their source-health fields can advance between list and preview. Keep
	// revision anchored to policy/account/positions so the one-confirm path does
	// not false-stale while refreshed proposals still carry live blockers.
	stableSources.Regime = nil
	stableSources.MarketEvents = nil
	// Account/mode enter the revision directly: the account and positions
	// fingerprints hash risk *buckets*, so two sessions with bucket-equal
	// exposure could otherwise collide on the same revision across a
	// paper/live switch.
	return proposalRevisionProjection{Policy: policy, Account: proposalRevisionAccount(scope), Mode: strings.ToLower(strings.TrimSpace(scope.Mode)), Sources: stableSources}
}

// proposalRevisionAccount is the account as a proposal revision hashes it.
func proposalRevisionAccount(scope brokerStateScope) string {
	return strings.ToUpper(strings.TrimSpace(scope.keyAccount()))
}

func (p proposalRevisionProjection) hash() string {
	raw, _ := json.Marshal(p)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func proposalRevision(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope brokerStateScope, proposals []rpc.TradeProposal) string {
	projection := newProposalRevisionProjection(policy, sources, scope)
	for _, p := range proposals {
		projection.Proposal = append(projection.Proposal, proposalRevisionTerms(p)...)
	}
	return projection.hash()
}

// proposalRowRevision binds one row to its own terms and the shared policy,
// account and position evidence, so another row's change leaves it standing:
// a sweep re-sized on a moved net liquidation value, every refresh, must not
// stale a stop the owner is confirming (one Touch ID round-trip outlasts a
// refresh cadence). The cash-sweep row keeps the list revision instead
// (assigned at refresh): its episode chaining and veto window bind the list.
func proposalRowRevision(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope brokerStateScope, p rpc.TradeProposal) string {
	projection := newProposalRevisionProjection(policy, sources, scope)
	projection.Row = proposalRevisionTerms(p)
	return projection.hash()
}

func (e *proposalEngine) rowRevision(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope brokerStateScope, p rpc.TradeProposal, previous rpc.TradeProposalSnapshot) string {
	revision := proposalRowRevision(policy, sources, scope, p)
	if e == nil || p.Bucket != rpc.TradeProposalBucketMandateReduction || p.Mandate == nil {
		return revision
	}
	// Upgrading the revision format is not a new order. Keep the existing
	// record's identity until the saved proposal proves its holding changed.
	// Without that baseline, keep the old outcome rather than infer a fill.
	legacy := newProposalRevisionProjection(policy, sources, scope)
	legacy.Row = slices.DeleteFunc(proposalRevisionTerms(p), func(term string) bool {
		return strings.HasPrefix(term, "mandate-position:")
	})
	legacyRevision := legacy.hash()
	record, exists := e.automatic.get(p.Key, legacyRevision)
	if !exists || automaticRecordReplaceable(record) {
		return revision
	}
	// An intent or ambiguous failed attempt still needs broker/journal
	// reconciliation; a changed holding alone cannot settle its outcome.
	if record.State == rpc.TradeProposalAutomaticSubmitting || record.State == rpc.TradeProposalAutomaticFailed &&
		(!record.SubmittingAt.IsZero() || !record.SubmittedAt.IsZero() || record.PreviewTokenID != "" || record.OrderRef != "") {
		return legacyRevision
	}
	if sameBrokerScope(recordScope(previous.Broker, previous.AccountID, previous.AccountMode), scope) {
		if prior, ok := servedProposal(previous, p.Key); ok {
			if prior.Revision != legacyRevision || prior.PositionQuantity != p.PositionQuantity {
				return revision
			}
		}
	}
	return legacyRevision
}

// proposalRevisionTerms are the lines a row contributes to a revision: its
// key, size and effect, plus the bindings a bucket needs beyond those.
func proposalRevisionTerms(p rpc.TradeProposal) []string {
	terms := []string{p.Key + ":" + strconv.Itoa(p.Quantity) + ":" + p.PositionEffect}
	if p.Bucket == rpc.TradeProposalBucketCashSweep && p.CashSweep != nil {
		// Bind material bill terms and date authority, not routine receipt
		// times, marks, or the daily days-to-maturity countdown.
		s := p.CashSweep
		binding := struct {
			ConID                                                     int
			SecType, Exchange, ContractCurrency, Currency, Instrument string
			Action, Side, QuantityUnit                                string
			FaceValue                                                 float64
			BillConID                                                 int
			BillType, BillInstrument, BillQuantityUnit                string
			BillSource, CUSIP, ISIN, Maturity, MaturitySource         string
			ResolutionSource                                          string
			PriceConvention                                           string
		}{ConID: p.Contract.ConID, SecType: p.Contract.SecType, Exchange: p.Contract.Exchange,
			ContractCurrency: p.Contract.Currency, Currency: s.Currency, Instrument: s.Instrument, Action: p.Action,
			Side: s.Side, QuantityUnit: s.QuantityUnit, FaceValue: s.FaceValue,
			Maturity: s.MaturityDate, MaturitySource: s.MaturitySource, CUSIP: s.CUSIP, ISIN: s.ISIN, ResolutionSource: s.ResolutionSource}
		if b := s.Bill; b != nil {
			binding.BillConID, binding.BillType, binding.BillInstrument = b.ConID, b.SecType, b.Instrument
			binding.BillQuantityUnit = b.QuantityUnit
			binding.ResolutionSource = b.ResolutionSource
			binding.BillSource, binding.CUSIP, binding.ISIN = b.Source, b.CUSIP, b.ISIN
			binding.Maturity, binding.MaturitySource, binding.PriceConvention = b.Maturity, b.MaturitySource, b.PriceConvention
		}
		raw, _ := json.Marshal(binding)
		terms = append(terms, "cash-sweep-material-v1:"+string(raw))
	}
	if p.Bucket == rpc.TradeProposalBucketMandateReduction && p.Mandate != nil {
		// A capped fill leaves a new installment even when its order size
		// and the portfolio's exposure buckets stay the same. Bind the
		// exact remaining holding, which the generator confirms against a
		// fresh verdict before sizing. Plan or mark drift without a holding
		// change must not retry an already submitted order.
		terms = append(terms, "mandate-position:"+strconv.FormatFloat(p.PositionQuantity, 'g', -1, 64))
		if p.Mandate.Session != "" {
			// A new session also renews a DAY order that expired unfilled.
			terms = append(terms, "mandate-session:"+p.Mandate.Session)
		}
	}
	if p.Bucket == rpc.TradeProposalBucketCoreRebalance && p.Core != nil && p.Core.Session != "" {
		// A core row is one session's order too: a DAY order that expired
		// unfilled is proposed afresh, as a new revision, the next session.
		terms = append(terms, "core-session:"+p.Core.Session)
	}
	if p.Bucket == rpc.TradeProposalBucketStrategyRebalance && p.Core != nil && p.Core.Session != "" {
		// Another entry's row likewise, under its id.
		terms = append(terms, "strategy-session:"+p.Core.Strategy+":"+p.Core.Session)
	}
	if p.OptionExit != nil {
		// Receipt times/values refresh at preview; scope and resulting role
		// are semantic revision inputs. Never churn solely on receipt time.
		binding := p.OptionExit.EconomicRole
		if p.OptionExit.EconomicEvidence != nil {
			binding += ":" + p.OptionExit.EconomicEvidence.Scope
		}
		// A take shares its trail's key but is another order: a close
		// now, not a broker trail. Bind the difference, so a review of
		// one never resolves to the other.
		if p.OptionExit.Kind == risk.OptionExitActionProfitTake {
			binding = p.OptionExit.Kind + ":" + binding
		}
		terms = append(terms, binding)
	}
	return terms
}

// servedProposal finds the row snap serves under key. A request's revision
// is checked against that row, never the list, so a neighbour's drift
// cannot stale it.
func servedProposal(snap rpc.TradeProposalSnapshot, key string) (rpc.TradeProposal, bool) {
	for _, prop := range snap.Proposals {
		if prop.Key == key {
			return prop, true
		}
	}
	return rpc.TradeProposal{}, false
}

func proposalKey(bucket string, contract rpc.ContractParams, action string) string {
	exactIdentity := ""
	if contract.ConID > 0 && (strings.EqualFold(contract.SecType, "OPT") || strings.EqualFold(contract.SecType, "OPTION")) {
		exactIdentity = "CONID:" + strconv.Itoa(contract.ConID)
	}
	raw := strings.Join([]string{bucket, exactIdentity, strings.ToUpper(contract.Symbol), strings.ToUpper(contract.SecType), strings.ToUpper(contract.LocalSymbol), strings.ToUpper(contract.TradingClass), strings.ToUpper(contract.Exchange), contract.Expiry, strings.ToUpper(contract.Right), fmt.Sprintf("%.4f", contract.Strike), strings.ToUpper(action)}, "|")
	sum := sha256.Sum256([]byte(raw))
	return bucket + ":" + hex.EncodeToString(sum[:8])
}

func optionDTE(expiry string, now time.Time) (int, bool) {
	expiry = strings.TrimSpace(expiry)
	var t time.Time
	var err error
	switch len(expiry) {
	case len("20060102"):
		t, err = time.ParseInLocation("20060102", expiry, now.Location())
	case len("2006-01-02"):
		t, err = time.ParseInLocation("2006-01-02", expiry, now.Location())
	default:
		return 0, false
	}
	if err != nil {
		return 0, false
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	expiryDay := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return int(expiryDay.Sub(today) / (24 * time.Hour)), true
}

func mergedCurrency(existing, next string) string {
	next = strings.ToUpper(strings.TrimSpace(next))
	if next == "" {
		return existing
	}
	if existing == "" {
		return next
	}
	if existing == next {
		return existing
	}
	return "MIX"
}

func proposalSupportedSecType(secType string) bool {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "STK", "STOCK", "ETF", "OPT", "OPTION":
		return true
	default:
		return false
	}
}

func cloneProposalSnapshot(in rpc.TradeProposalSnapshot) rpc.TradeProposalSnapshot {
	out := in
	if in.PlanningAuthority != nil {
		a := *in.PlanningAuthority
		if a.Fields != nil {
			fields := *a.Fields
			a.Fields = &fields
		}
		out.PlanningAuthority = &a
	}
	out.Proposals = append([]rpc.TradeProposal(nil), in.Proposals...)
	if in.OptionHedges != nil {
		out.OptionHedges = append([]rpc.OptionHedge(nil), in.OptionHedges...)
		for i := range out.OptionHedges {
			out.OptionHedges[i].MarketValueBase = cloneFloat64Ptr(in.OptionHedges[i].MarketValueBase)
			out.OptionHedges[i].MarketValuePctNLV = cloneFloat64Ptr(in.OptionHedges[i].MarketValuePctNLV)
		}
	}
	for i := range out.Proposals {
		out.Proposals[i].Trail = cloneTrailSpec(in.Proposals[i].Trail)
		out.Proposals[i].TrailSizing = cloneTrailSizing(in.Proposals[i].TrailSizing)
		out.Proposals[i].OptionExit = cloneOptionExit(in.Proposals[i].OptionExit)
		out.Proposals[i].ExecutionSemantics = cloneExecutionSemantics(in.Proposals[i].ExecutionSemantics)
		out.Proposals[i].StopRisk = cloneStopRisk(in.Proposals[i].StopRisk)
		out.Proposals[i].StopLadder = cloneStopLadder(in.Proposals[i].StopLadder)
		out.Proposals[i].Details = append([]string(nil), in.Proposals[i].Details...)
		out.Proposals[i].MarketFlags = append([]rpc.MarketEventFlag(nil), in.Proposals[i].MarketFlags...)
		out.Proposals[i].Blockers = append([]rpc.TradingBlocker(nil), in.Proposals[i].Blockers...)
		out.Proposals[i].Budget = cloneProposalBudget(in.Proposals[i].Budget)
		out.Proposals[i].Mandate = rpc.CloneProposalMandate(in.Proposals[i].Mandate)
		out.Proposals[i].Covers = append([]rpc.TradeProposalCoverage(nil), in.Proposals[i].Covers...)
		out.Proposals[i].CashSweep = rpc.CloneProposalCashSweep(in.Proposals[i].CashSweep)
		out.Proposals[i].CurrencyLeveling = rpc.CloneProposalCurrencyLeveling(in.Proposals[i].CurrencyLeveling)
	}
	out.BudgetReduction = cloneBudgetStatus(in.BudgetReduction)
	out.MandateReduction = rpc.CloneMandateStatus(in.MandateReduction)
	if in.StrategyRebalance != nil {
		out.StrategyRebalance = append([]rpc.TradeProposalCoreStatus(nil), in.StrategyRebalance...)
	}
	out.CashSweep = rpc.CloneCashSweepStatus(in.CashSweep)
	out.CurrencyLeveling = rpc.CloneCurrencyLevelingStatus(in.CurrencyLeveling)
	out.Blockers = append([]rpc.TradingBlocker(nil), in.Blockers...)
	if in.MarketEvents != nil {
		events := *in.MarketEvents
		events.Flags = append([]rpc.MarketEventFlag(nil), in.MarketEvents.Flags...)
		events.SourceHealth = append([]rpc.SourceHealth(nil), in.MarketEvents.SourceHealth...)
		events.BorrowFeeCoverage = append([]rpc.MarketEventBorrowFeeCoverage(nil), in.MarketEvents.BorrowFeeCoverage...)
		for i := range events.BorrowFeeCoverage {
			if feeRate := in.MarketEvents.BorrowFeeCoverage[i].FeeRate; feeRate != nil {
				value := *feeRate
				events.BorrowFeeCoverage[i].FeeRate = &value
			}
			if failure := in.MarketEvents.BorrowFeeCoverage[i].LastFailure; failure != nil {
				copy := *failure
				events.BorrowFeeCoverage[i].LastFailure = &copy
			}
		}
		events.WarningDetails = append([]rpc.DataWarning(nil), in.MarketEvents.WarningDetails...)
		if in.MarketEvents.BySymbol != nil {
			events.BySymbol = make(map[string][]rpc.MarketEventFlag, len(in.MarketEvents.BySymbol))
			for sym, flags := range in.MarketEvents.BySymbol {
				events.BySymbol[sym] = append([]rpc.MarketEventFlag(nil), flags...)
			}
		}
		out.MarketEvents = &events
	}
	return out
}

func (s *Server) handleAutoTradeStatus() *rpc.AutoTradeStatus {
	st := s.autoTradeStatus()
	return &st
}

func (s *Server) handleTradeProposalsSnapshot(req *rpc.Request) *rpc.TradeProposalSnapshot {
	var p rpc.TradeProposalSnapshotParams
	_ = decodeFor(api.TradeProposalsSnapshot, req.Params, &p)
	if s.engines.tradeProposals == nil {
		snap := emptyProposalSnapshot(s.orderNow())
		return &snap
	}
	snap := s.engines.tradeProposals.Snapshot(p.Show)
	rpc.CompactCashSweepDecisionHistory(&snap)
	return &snap
}

func (s *Server) handleTradeProposalsRefresh(ctx context.Context, req *rpc.Request) (*rpc.TradeProposalSnapshot, error) {
	var p rpc.TradeProposalRefreshParams
	if err := decodeFor(api.TradeProposalsRefresh, req.Params, &p); err != nil {
		return nil, err
	}
	if s.engines.tradeProposals == nil {
		snap := emptyProposalSnapshot(s.orderNow())
		return &snap, nil
	}
	snap, err := s.engines.tradeProposals.Refresh(ctx, p.Show)
	rpc.CompactCashSweepDecisionHistory(&snap)
	return &snap, err
}

func (s *Server) handleTradeProposalsPreview(ctx context.Context, req *rpc.Request) (*rpc.TradeProposalPreviewResult, error) {
	var p rpc.TradeProposalPreviewParams
	if err := decodeFor(api.TradeProposalsPreview, req.Params, &p); err != nil {
		return nil, err
	}
	if s.engines.tradeProposals == nil {
		return &rpc.TradeProposalPreviewResult{Accepted: false, AsOf: s.orderNow(), Blockers: []rpc.TradingBlocker{{Code: "proposal_engine_unavailable", Message: "proposal engine is unavailable"}}}, nil
	}
	res, err := s.engines.tradeProposals.Preview(ctx, p)
	return &res, err
}

func (s *Server) handleTradeProposalsSubmit(ctx context.Context, req *rpc.Request) (*rpc.TradeProposalSubmitResult, error) {
	var p rpc.TradeProposalSubmitParams
	if err := decodeFor(api.TradeProposalsSubmit, req.Params, &p); err != nil {
		return nil, err
	}
	if s.engines.tradeProposals == nil {
		return &rpc.TradeProposalSubmitResult{Accepted: false, AsOf: s.orderNow(), Blockers: []rpc.TradingBlocker{{Code: "proposal_engine_unavailable", Message: "proposal engine is unavailable"}}}, nil
	}
	s.brokerWrites.brokerWriteMu.Lock()
	defer s.brokerWrites.brokerWriteMu.Unlock()
	res, err := s.engines.tradeProposals.Submit(ctx, p)
	return &res, err
}

func (s *Server) handleTradeProposalsIgnore(req *rpc.Request) *rpc.TradeProposalIgnoreResult {
	var p rpc.TradeProposalIgnoreParams
	_ = decodeFor(api.TradeProposalsIgnore, req.Params, &p)
	if s.engines.tradeProposals == nil {
		return &rpc.TradeProposalIgnoreResult{Accepted: false, Key: p.Key, Revision: p.Revision, Message: "proposal engine is unavailable", AsOf: s.orderNow()}
	}
	res := s.engines.tradeProposals.Ignore(p)
	return &res
}

func (s *Server) autoTradeStatus() rpc.AutoTradeStatus {
	now := s.orderNow()
	cfg := s.cfg.AutoTrade.WithDefaults()
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	trading := s.tradingStatus(ep)
	policy := rpc.ProtectionPolicyStatus{Status: rpc.ProtectionPolicyStatusDisabled}
	if s.policies.protectionPolicies != nil {
		policy = s.policies.protectionPolicies.Status()
	}
	out := rpc.AutoTradeStatus{
		Kind:             "ibkr.auto_trade_status",
		AsOf:             now,
		Trading:          trading,
		ProposalsEnabled: cfg.ProposalsEnabledResolved(),
		FastPathEnabled:  cfg.FastPathEnabledResolved(),
		HotReload:        cfg.HotReloadEnabled(),
		ReloadInterval:   cfg.ReloadIntervalDuration().String(),
		ProposalCadence:  cfg.ProposalCadenceDuration().String(),
		Policy:           policy,
	}
	if s.engines.tradeProposals != nil {
		if active, ok, disarmed := s.engines.tradeProposals.automaticPolicyAuthority(); ok {
			out.PreAuthorised = append(append([]string(nil), active.Authority.PreAuthorised...), active.Cash.PreAuthorised...)
			out.VetoWindow = active.Authority.vetoWindow().String()
			if disarmed != nil {
				listed, _ := s.policies.protectionPolicies.Active()
				out.PreAuthorisedDisarmed = append(append([]string(nil), listed.Authority.PreAuthorised...), listed.Cash.PreAuthorised...)
			}
		}
		scope := s.engines.tradeProposals.currentScope()
		out.AutomaticPending = s.engines.tradeProposals.automaticPendingCount(scope)
		out.AutomaticDeferred = s.engines.tradeProposals.automaticDeferredCount(scope)
	}
	if !out.ProposalsEnabled {
		out.Blockers = append(out.Blockers, rpc.TradingBlocker{Code: "proposals_disabled", Message: "manual proposals are disabled by config"})
	}
	// A drifted or unreadable protection file pauses pre-authorised
	// submission (policy.AutomationPaused); it adds no blocker here, because
	// these blockers also gate manual preview and submit of reduce-only work.
	out.Blocked = len(out.Blockers) > 0
	return out
}

// overnightUSStock reports whether a US-listed stock's quotes at now are the
// night session's. The row is a stock or ETF already (STK, ETF or STOCK);
// the calendar knows the IBKR spelling only.
func overnightUSStock(row rpc.PositionView, now time.Time) bool {
	contract := rpc.ContractParams{SecType: "STK", Currency: row.Currency, Exchange: row.Exchange, PrimaryExch: row.PrimaryExch}
	if now.IsZero() || !tradesUSStockDay(contract) {
		return false
	}
	phase, _, known := marketcal.New().USEquityPhaseAt(now)
	return known && phase == marketcal.PhaseOvernight
}

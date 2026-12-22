// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/marketcal"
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
	scope func() stateio.BrokerScope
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
	latchedForTest func(stateio.BrokerScope) bool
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
				shell.Broker = scope.BrokerField()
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
	noteEngineRefreshOutcome("trade proposals", &e.mu, e.server, &e.refreshFailStreak, &e.refreshFailSince, &e.refreshFailCodes, &e.refreshFailWarned, err != nil || proposalRefreshTransient(snap), snap.AsOf, e.clock(), snap.Blockers, err)
}

func noteEngineRefreshOutcome(label string, mu *sync.Mutex, server *Server, failStreak *int, failSince *time.Time, failCodes *[]string, failWarned *bool, failed bool, asOf, now time.Time, blockers []rpc.TradingBlocker, err error) {
	mu.Lock()
	if !failed {
		streak, since, warned := *failStreak, *failSince, *failWarned
		*failStreak, *failSince, *failCodes, *failWarned = 0, time.Time{}, nil, false
		mu.Unlock()
		if streak >= proposalRefreshWarnStreak && server != nil {
			logf := server.infof
			if warned {
				logf = server.warnf
			}
			logf("%s: refresh recovered after %d blocked attempts over %s", label, streak, now.Sub(since).Round(time.Second))
		}
		return
	}
	*failStreak++
	if *failStreak == 1 {
		*failSince = now
	}
	*failCodes = refreshBlockerCodes(blockers, err)
	streak, since, codes := *failStreak, *failSince, *failCodes
	mu.Unlock()
	if streak < proposalRefreshWarnStreak || server == nil {
		return
	}
	if len(codes) == 1 && codes[0] == "account_unavailable" && server.logGatewayDependency("account refresh blocked") {
		return
	}
	// mu was released for logGatewayDependency; another caller's refresh
	// may have closed this streak meanwhile and logged its recovery. Warn
	// only for the streak that is still open, so the warning never follows
	// its own recovery and never marks a later streak as warned.
	mu.Lock()
	if !failSince.Equal(since) || *failStreak < streak {
		mu.Unlock()
		return
	}
	*failWarned = true
	mu.Unlock()
	server.warnf("%s: refresh blocked %d consecutive times over %s (codes: %s); serving snapshot as_of %s (%s old)",
		label, streak, now.Sub(since).Round(time.Second), strings.Join(codes, ","),
		asOf.Format(time.RFC3339), now.Sub(asOf).Round(time.Second))
}

// refreshBlockerCodes flattens an installed snapshot's unique blocker codes for
// the refresh-streak trail; the raw fetch error stands in when a failure path
// produced no blockers.
func refreshBlockerCodes(blockers []rpc.TradingBlocker, err error) []string {
	var out []string
	for _, b := range blockers {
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
		snap.Broker = scope.BrokerField()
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
		snap.Broker = scope.BrokerField()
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
		snap.Broker = scope.BrokerField()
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
		Broker:                     scope.BrokerField(),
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
func (e *proposalEngine) installScoped(snap rpc.TradeProposalSnapshot, scope stateio.BrokerScope, show bool, thetaSuppressions []thetaSuppression) (rpc.TradeProposalSnapshot, error) {
	if current := e.currentScope(); !sameBrokerScope(current, scope) {
		shell := emptyProposalSnapshot(snap.AsOf)
		shell.AutoTrade = snap.AutoTrade
		shell.PolicyStatus = snap.PolicyStatus
		shell.Blockers = proposalScopeBlockers(scope.BrokerField(), scope.Account, scope.Mode, current)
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

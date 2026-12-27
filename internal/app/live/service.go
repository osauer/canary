// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package live maintains the app host's refreshable daemon snapshot and
// publishes change events to local subscribers. It owns polling cadence,
// source freshness, cloning, and SSE fanout; the cached snapshot is an adapter
// view, not daemon runtime or policy authority.
package live

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/app/daemonclient"
	"github.com/osauer/canary/v5/internal/app/state"
	"github.com/osauer/canary/v5/internal/rpc"
)

type alertCandidateClient interface {
	AlertCandidates(context.Context) (*rpc.AlertCandidateSnapshot, error)
}

// AlertSnapshotAuthority is the single app-side owner of durable candidate
// observation and delivery. Live reads its redacted current view only for
// restart priming; every producer observation goes through Observe.
type AlertSnapshotAuthority interface {
	Observe(context.Context, rpc.AlertCandidateSnapshot) (state.AlertDeliveryView, error)
	Current(time.Time) state.AlertDeliveryView
}

// Service owns the app host's refreshable daemon snapshot, poll serialization,
// source-freshness metadata, and best-effort event subscribers. Values stored
// in the snapshot are treated as immutable after publication.
type Service struct {
	client      daemonclient.Client
	pollEvery   time.Duration
	stressEvery time.Duration
	now         func() time.Time

	pollMu         sync.Mutex
	alertMu        sync.Mutex
	mu             sync.Mutex
	snapshot       Snapshot
	hashes         map[string][sha256.Size]byte
	quoteRevisions map[string]uint64
	subs           map[chan Event]struct{}
	// viewedAt is when a page last asked for the snapshot; wake starts the
	// next refresh at once when someone starts watching.
	viewedAt       time.Time
	wake           chan struct{}
	nextStress     time.Time
	nextNudges     time.Time
	alertAuthority AlertSnapshotAuthority
}

// Snapshot is the app's cached adapter view of daemon results. It preserves
// daemon-authored financial and policy semantics; callers must not reinterpret
// quote moves as position P/L or treat the cache as runtime authority.
type Snapshot struct {
	Version         int64                       `json:"version"`
	UpdatedAt       time.Time                   `json:"updated_at,omitzero"`
	Status          *rpc.HealthResult           `json:"status,omitempty"`
	Calendar        *rpc.MarketCalendarResult   `json:"market_calendar,omitempty"`
	Account         *rpc.AccountResult          `json:"account,omitempty"`
	Positions       *rpc.PositionsResult        `json:"positions,omitempty"`
	Quotes          *MarketQuotes               `json:"market_quotes,omitempty"`
	MarketEvents    *rpc.MarketEventsResult     `json:"market_events,omitempty"`
	Regime          *rpc.RegimeMonitorResult    `json:"regime,omitempty"`
	Stress          *rpc.StressResult           `json:"stress,omitempty"`
	AlertCandidates *rpc.AlertCandidateSnapshot `json:"-"`
	Rules           *rpc.RulesResult            `json:"rules,omitempty"`
	Brief           *rpc.BriefResult            `json:"brief,omitempty"`
	Nudges          *rpc.NudgesSnapshotResult   `json:"nudges,omitempty"`
	Trading         *rpc.TradingStatus          `json:"trading,omitempty"`
	AutoTrade       *rpc.AutoTradeStatus        `json:"auto_trade,omitempty"`
	Opportunities   *rpc.OpportunitySnapshot    `json:"opportunities,omitempty"`
	Proposals       *rpc.TradeProposalSnapshot  `json:"proposals,omitempty"`
	Settings        *rpc.PlatformSettings       `json:"settings,omitempty"`
	Errors          []SourceError               `json:"errors,omitempty"`
	Sources         map[string]SourceMeta       `json:"sources,omitempty"`
}

// publicNudgesSnapshot is the browser/SSE projection. Reconciliation uses the
// validated ProjectReconciliation output, never the raw daemon status.
type publicNudgesSnapshot struct {
	AsOf                  time.Time                       `json:"as_of"`
	Candidates            []rpc.NudgeCandidate            `json:"candidates"`
	SourceHealth          publicNudgeSourceHealth         `json:"source_health"`
	Reconciliation        *Reconciliation                 `json:"reconciliation,omitempty"`
	ConfirmedFlowCoverage *rpc.NudgeConfirmedFlowCoverage `json:"confirmed_flow_coverage,omitempty"`
	Context               *rpc.NudgeSnapshotContext       `json:"context,omitempty"`
}

// Reconciliation is the allowlisted browser projection of the Flex report
// schedule and comparison result. It is shared by bootstrap, SSE, and the
// explicit check/status routes so the app has one process-evidence contract.
type Reconciliation struct {
	Report     ReconciliationReport     `json:"report"`
	Evaluation ReconciliationEvaluation `json:"evaluation"`
}

// ReconciliationReport describes the automated report schedule and coverage.
type ReconciliationReport struct {
	State              string `json:"state"`
	Reason             string `json:"reason,omitempty"`
	ExpectedCoverageTo string `json:"expected_coverage_to,omitempty"`
	CoverageTo         string `json:"coverage_to,omitempty"`
	LastAttemptAt      string `json:"last_attempt_at,omitempty"`
	LastCompletedAt    string `json:"last_completed_at,omitempty"`
	NextAttemptAt      string `json:"next_attempt_at,omitempty"`
	RetryAutomatic     bool   `json:"retry_automatic"`
	CanCheckNow        bool   `json:"can_check_now"`
}

// ReconciliationEvaluation describes the comparison result for covered data.
type ReconciliationEvaluation struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// ProjectReconciliation validates the daemon contract before exposing its
// fields to the paired-app projection.
func ProjectReconciliation(status *rpc.ReconAutomationStatus) (*Reconciliation, error) {
	if status == nil {
		return nil, nil
	}
	if err := rpc.ValidateReconAutomationStatus(*status); err != nil {
		return nil, err
	}
	var out Reconciliation
	out.Report.State, out.Report.Reason = status.Report.State, status.Report.Reason
	out.Report.ExpectedCoverageTo = appDate(status.Report.ExpectedCoverageTo)
	out.Report.CoverageTo = appDate(status.Report.CoverageTo)
	out.Report.LastAttemptAt = appTime(status.Report.LastAttempt)
	out.Report.LastCompletedAt = appTime(status.Report.LastSuccess)
	out.Report.NextAttemptAt = appTime(status.Report.NextAttempt)
	out.Report.RetryAutomatic, out.Report.CanCheckNow = status.Report.RetryAutomatic, status.Report.CanCheckNow
	out.Evaluation.State, out.Evaluation.Reason = status.Evaluation.State, status.Evaluation.Reason
	return &out, nil
}

func appDate(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format("2006-01-02")
}

func appTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

type publicNudgeSourceHealth struct {
	Aggregate      string               `json:"aggregate"`
	Policy         rpc.NudgeInputHealth `json:"policy"`
	Reconciliation rpc.NudgeInputHealth `json:"reconciliation"`
	Capital        rpc.NudgeInputHealth `json:"capital"`
	Pins           rpc.NudgeInputHealth `json:"pins"`
	Cadence        rpc.NudgeInputHealth `json:"cadence"`
	ConfirmedFlow  rpc.NudgeInputHealth `json:"confirmed_flow"`
}

func projectPublicNudges(value *rpc.NudgesSnapshotResult) *publicNudgesSnapshot {
	if value == nil {
		return nil
	}
	health := rpc.NormalizeNudgeSourceHealth(value.SourceHealth, len(value.Candidates))
	reconciliation, _ := ProjectReconciliation(value.Reconciliation)
	return &publicNudgesSnapshot{
		AsOf: value.AsOf, Candidates: value.Candidates,
		SourceHealth: publicNudgeSourceHealth{
			Aggregate: health.Aggregate, Policy: health.Policy, Reconciliation: health.Reconciliation,
			Capital: health.Capital, Pins: health.Pins, Cadence: health.Cadence, ConfirmedFlow: health.ConfirmedFlow,
		},
		Reconciliation: reconciliation, ConfirmedFlowCoverage: value.ConfirmedFlowCoverage, Context: value.Context,
	}
}

// MarshalJSON is the one public snapshot boundary shared by bootstrap,
// snapshot reads, and full-snapshot SSE messages.
func (snapshot Snapshot) MarshalJSON() ([]byte, error) {
	type snapshotAlias Snapshot
	return json.Marshal(struct {
		snapshotAlias
		Nudges *publicNudgesSnapshot `json:"nudges,omitempty"`
	}{snapshotAlias: snapshotAlias(snapshot), Nudges: projectPublicNudges(snapshot.Nudges)})
}

// MarketQuotes holds observed underlying-market prices and per-symbol fetch
// errors. These market moves are not Daily, Open, Unrealized, or Realized P/L.
type MarketQuotes struct {
	AsOf   time.Time            `json:"as_of,omitzero"`
	Quotes map[string]rpc.Quote `json:"quotes,omitempty"`
	Errors map[string]string    `json:"errors,omitempty"`
}

// SourceError is the public, allowlisted failure record for one app refresh;
// Message omits raw broker, transport, and daemon error text.
type SourceError struct {
	Source  string    `json:"source"`
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

// SourceMeta distinguishes the last app observation from the last successful
// refresh. State and Reason say whether retained data is current, stale, never
// observed, or unavailable.
type SourceMeta struct {
	UpdatedAt     time.Time `json:"updated_at,omitzero"`
	LastSuccessAt time.Time `json:"last_success_at,omitzero"`
	State         string    `json:"state,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	// Error is retained for older app clients, but may contain only the
	// stable publicSourceUnavailableMessage, never raw boundary error text.
	Error string `json:"error,omitempty"`
}

// Source states and reasons classify app transport freshness independently of
// producer-authored data quality carried inside daemon results.
const (
	SourceStateNotObserved             = "not_observed"
	SourceStateCurrent                 = "current"
	SourceStateStale                   = "stale"
	SourceStateUnavailable             = "unavailable"
	SourceReasonNone                   = ""
	SourceReasonNotObserved            = "not_observed"
	SourceReasonPollStale              = "poll_stale"
	SourceReasonTransportUnavailable   = "transport_unavailable"
	SourceReasonProducerUnavailable    = "producer_unavailable"
	SourceReasonPersistenceUnavailable = "persistence_unavailable"
	publicSourceUnavailableMessage     = "Source temporarily unavailable."
	nudgesPollEvery                    = time.Minute
	// viewerLinger is how long a page that read the snapshot without the event
	// stream still counts as watching: it covers a reconnect, and the pages
	// that refresh by asking again.
	viewerLinger = 30 * time.Second
)

var (
	errAccountResultUnavailable   = errors.New("account result unavailable")
	errPositionsResultUnavailable = errors.New("positions result unavailable")
	errStressResultUnavailable    = errors.New("stress result unavailable")
	errRegimeResultUnavailable    = errors.New("regime result unavailable")
	errRulesResultUnavailable     = errors.New("rules result unavailable")
	errBriefResultUnavailable     = errors.New("brief result unavailable")
	errAlertCandidatesUnavailable = errors.New("alert candidate snapshot unavailable")
	errAlertDeliveryDispatch      = errors.New("alert delivery dispatch unavailable")
)

// Event carries one typed live-cache change to SSE adapters. Subscribers must
// recover from dropped events by reading a full snapshot.
type Event struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

// New constructs an unstarted live service. Non-positive intervals select the
// default poll cadences.
func New(client daemonclient.Client, pollEvery, stressEvery time.Duration) *Service {
	if pollEvery <= 0 {
		pollEvery = 5 * time.Second
	}
	if stressEvery <= 0 {
		stressEvery = time.Minute
	}
	return &Service{
		client:      client,
		pollEvery:   pollEvery,
		stressEvery: stressEvery,
		now:         time.Now,
		hashes:      map[string][sha256.Size]byte{},
		wake:        make(chan struct{}, 1),
		subs:        map[chan Event]struct{}{},
		snapshot: Snapshot{Sources: map[string]SourceMeta{
			"account":          {State: SourceStateNotObserved, Reason: SourceReasonNotObserved},
			"positions":        {State: SourceStateNotObserved, Reason: SourceReasonNotObserved},
			"nudges":           {State: SourceStateNotObserved, Reason: SourceReasonNotObserved},
			"stress":           {State: SourceStateNotObserved, Reason: SourceReasonNotObserved},
			"regime":           {State: SourceStateNotObserved, Reason: SourceReasonNotObserved},
			"alert_candidates": {State: SourceStateNotObserved, Reason: SourceReasonNotObserved},
			"rules":            {State: SourceStateNotObserved, Reason: SourceReasonNotObserved},
			"brief":            {State: SourceStateNotObserved, Reason: SourceReasonNotObserved},
		}},
	}
}

// SetAlertSnapshotAuthority wires the sole durable alert observer. A prior
// durable view is synchronously invalidated through that observer before the
// app can serve it after restart; startup fails if the transition cannot be
// persisted.
func (s *Service) SetAlertSnapshotAuthority(authority AlertSnapshotAuthority) error {
	s.alertMu.Lock()
	defer s.alertMu.Unlock()
	now := s.now().UTC()
	s.mu.Lock()
	s.alertAuthority = authority
	s.mu.Unlock()
	if authority == nil {
		return nil
	}
	view := authority.Current(now)
	if !view.Initialized {
		return nil
	}
	unavailable := unavailableAlertCandidateSnapshot(now, nil, nil, view)
	if unavailable == nil {
		return errAlertCandidatesUnavailable
	}
	if _, err := authority.Observe(context.Background(), *unavailable); err != nil {
		return err
	}
	s.mu.Lock()
	s.snapshot.AlertCandidates = cloneAlertCandidateSnapshot(unavailable)
	s.snapshot.Sources["alert_candidates"] = sourceUnavailableWithReason(s.snapshot.Sources["alert_candidates"], now, SourceReasonProducerUnavailable)
	s.snapshot.UpdatedAt = now
	s.snapshot.Version++
	s.mu.Unlock()
	return nil
}

func sourceCurrent(now time.Time) SourceMeta {
	return SourceMeta{UpdatedAt: now, LastSuccessAt: now, State: SourceStateCurrent}
}

func sourceUnavailable(prior SourceMeta, now time.Time) SourceMeta {
	return sourceUnavailableWithReason(prior, now, SourceReasonTransportUnavailable)
}

func sourceUnavailableWithReason(prior SourceMeta, now time.Time, reason string) SourceMeta {
	return SourceMeta{
		UpdatedAt:     now,
		LastSuccessAt: prior.LastSuccessAt,
		State:         SourceStateUnavailable,
		Reason:        reason,
		Error:         publicSourceUnavailableMessage,
	}
}

// Start performs initial refreshes, starts quote and alert-freshness workers,
// and blocks on periodic polling until ctx is canceled: at the poll cadence
// while someone watches, otherwise only when the one-minute reads that alerts
// need are due. Cancellation closes all subscriber channels.
func (s *Service) Start(ctx context.Context) {
	go s.runAlertFreshnessGuard(ctx)
	_ = s.pollStatus(ctx)
	s.startMarketQuoteStreams(ctx)
	s.refresh(ctx)
	t := time.NewTicker(s.pollEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.closeSubscribers()
			return
		case <-t.C:
			if !s.refreshDue() {
				continue
			}
		case <-s.wake:
		}
		s.refresh(ctx)
	}
}

// refreshDue reports whether this poll tick must read the daemon. Asking at
// every tick, instead of sleeping until the next read, notices within one tick
// that the machine slept or its clock was set.
func (s *Service) refreshDue() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	return s.watchedLocked(now) || readDue(now, s.nextStress, s.stressEvery) || readDue(now, s.nextNudges, nudgesPollEvery)
}

// nextRead is when a source that goes stale after every is read again: a sixth
// early, so the new value is there before the old one expires even when the
// reads ahead of it in the refresh are slow.
func nextRead(now time.Time, every time.Duration) time.Time {
	return now.Add(every - every/6)
}

// readDue compares wall clocks, as the expiry of a served value does: the
// monotonic clock stands still while a Mac sleeps. A next read further away
// than every means the clock was set back.
func readDue(now, next time.Time, every time.Duration) bool {
	if next.IsZero() {
		return true
	}
	until := next.Round(0).Sub(now.Round(0))
	return until <= 0 || until > every
}

// watchedLocked requires s.mu.
func (s *Service) watchedLocked(now time.Time) bool {
	since := now.Sub(s.viewedAt)
	return len(s.subs) > 0 || !s.viewedAt.IsZero() && since >= 0 && since < viewerLinger
}

// Viewed records that a page asked for the snapshot. The first one after a
// quiet spell starts a refresh at once.
func (s *Service) Viewed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wakeUnlessWatchedLocked()
	s.viewedAt = s.now()
}

// wakeUnlessWatchedLocked requires s.mu and runs before the new viewer counts.
func (s *Service) wakeUnlessWatchedLocked() {
	if s.watchedLocked(s.now()) {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) pollStatus(ctx context.Context) Snapshot {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	now := s.now().UTC()
	s.mu.Lock()
	snap := cloneSnapshot(s.snapshot)
	if snap.Sources == nil {
		snap.Sources = map[string]SourceMeta{}
	}
	s.mu.Unlock()

	var events []Event
	errors := []SourceError{}
	if status, err := s.client.Status(ctx); err != nil {
		errors = append(errors, sourceErr("status", err, now))
		snap.Sources["status"] = sourceUnavailable(snap.Sources["status"], now)
	} else {
		snap.Status = status
		snap.Sources["status"] = sourceCurrent(now)
		if s.changed("status", status) {
			events = append(events, Event{Type: "status", Data: status})
		}
	}

	return s.publishSnapshot(now, snap, errors, events, true)
}

func (s *Service) startMarketQuoteStreams(ctx context.Context) {
	for _, item := range marketQuoteContracts {
		go s.runMarketQuoteStream(ctx, item)
	}
}

func (s *Service) runMarketQuoteStream(ctx context.Context, item marketQuoteContract) {
	for {
		if ctx.Err() != nil {
			return
		}
		err := s.client.StreamQuote(ctx, item.contract, func(frame rpc.Frame) error {
			s.applyMarketQuoteFrame(item.label, frame)
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.applyMarketQuoteError(item.label, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.pollEvery):
		}
	}
}

// PollOnce serializes one full refresh, preserves last-known values beside
// explicit source failure metadata, publishes change/full-snapshot events, and
// returns a cloned post-poll view.
func (s *Service) PollOnce(ctx context.Context) Snapshot {
	return s.poll(ctx, true)
}

func (s *Service) refresh(ctx context.Context) { s.poll(ctx, false) }

// poll is one refresh; the copy of the result is made only when it is wanted.
func (s *Service) poll(ctx context.Context, wanted bool) Snapshot {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	now := s.now().UTC()
	s.mu.Lock()
	p := &pollRun{s: s, now: now, snap: cloneSnapshot(s.snapshot), errs: []SourceError{}}
	if p.snap.Sources == nil {
		p.snap.Sources = map[string]SourceMeta{}
	}
	pollStress := readDue(now, s.nextStress, s.stressEvery)
	pollNudges := readDue(now, s.nextNudges, nudgesPollEvery)
	s.mu.Unlock()

	p.readBrokerState(ctx)
	if len(p.events) > 0 {
		p.snap = s.publishSnapshot(now, p.snap, p.errs, p.events, true)
		p.events = nil
	}
	p.readMarketState(ctx)
	p.readTradingState(ctx)
	if pollNudges {
		p.readNudges(ctx)
		s.mu.Lock()
		s.nextNudges = nextRead(now, nudgesPollEvery)
		s.mu.Unlock()
	}
	if pollStress {
		p.readDailyDiscipline(ctx)
		s.mu.Lock()
		s.nextStress = nextRead(now, s.stressEvery)
		s.mu.Unlock()
	}

	return s.publishSnapshot(now, p.snap, p.errs, p.events, wanted)
}

// pollRun is one refresh in progress: the snapshot being updated, and the
// failures and change events it will be published with.
type pollRun struct {
	s      *Service
	now    time.Time
	snap   Snapshot
	errs   []SourceError
	events []Event
}

// failed reports a source that could not be read. The snapshot keeps its last
// value and the time of its last success.
func (p *pollRun) failed(source string, err error) {
	p.failedWithReason(source, err, SourceReasonTransportUnavailable)
}

func (p *pollRun) failedWithReason(source string, err error, reason string) {
	p.errs = append(p.errs, sourceErr(source, err, p.now))
	p.snap.Sources[source] = sourceUnavailableWithReason(p.snap.Sources[source], p.now, reason)
}

// current marks a source as read in this refresh and queues an event when its
// value changed.
func (p *pollRun) current(source, eventType string, value any) {
	p.snap.Sources[source] = sourceCurrent(p.now)
	p.changed(source, eventType, value)
}

func (p *pollRun) changed(source, eventType string, value any) {
	if p.s.changed(source, value) {
		p.events = append(p.events, Event{Type: eventType, Data: value})
	}
}

// readBrokerState reads the daemon's status, the market calendar, the account
// and the positions. These are published before the slower reads that follow.
func (p *pollRun) readBrokerState(ctx context.Context) {
	client := p.s.client
	if status, err := client.Status(ctx); err != nil {
		p.failed("status", err)
	} else {
		p.snap.Status = status
		p.current("status", "status", status)
	}
	if calendar, err := client.MarketCalendar(ctx); err != nil {
		p.failed("calendar", err)
	} else {
		p.snap.Calendar = calendar
		p.current("calendar", "market_calendar", calendar)
	}
	if account, err := client.Account(ctx); err != nil {
		p.failed("account", err)
	} else if account == nil {
		p.failedWithReason("account", errAccountResultUnavailable, SourceReasonProducerUnavailable)
	} else {
		p.snap.Account = account
		p.current("account", "account", account)
	}
	if positions, err := client.Positions(ctx); err != nil {
		p.failed("positions", err)
	} else if positions == nil {
		p.failedWithReason("positions", errPositionsResultUnavailable, SourceReasonProducerUnavailable)
	} else {
		p.snap.Positions = positions
		p.current("positions", "positions", positions)
	}
}

// readMarketState reads the events and quotes for the symbols held. Quotes
// that arrived are kept even when some of the reads failed.
func (p *pollRun) readMarketState(ctx context.Context) {
	if symbols, _ := rpc.MarketEventScope(p.snap.Positions); len(symbols) > 0 {
		if marketEvents, err := p.s.client.MarketEvents(ctx, rpc.MarketEventsParams{Symbols: symbols}); err != nil {
			p.failed("market_events", err)
		} else {
			p.snap.MarketEvents = marketEvents
			p.current("market_events", "market_events", marketEvents)
		}
	}
	if quotes, err := p.s.marketQuotes(ctx, p.now, p.snap.Positions); err != nil {
		p.failed("market_quotes", err)
		if quotes != nil {
			p.snap.Quotes = quotes
			p.changed("market_quotes", "market_quotes", quotes)
		}
	} else {
		p.snap.Quotes = quotes
		p.current("market_quotes", "market_quotes", quotes)
	}
}

// readTradingState reads the trading gate, the automatic controller, the
// proposals, the opportunities and the platform settings.
func (p *pollRun) readTradingState(ctx context.Context) {
	client := p.s.client
	if trading, err := client.TradingStatus(ctx); err != nil {
		p.failed("trading", err)
	} else {
		p.snap.Trading = trading
		p.current("trading", "trading", trading)
	}
	if autoTrade, err := client.AutoTradeStatus(ctx); err != nil {
		p.failed("auto_trade", err)
	} else {
		p.snap.AutoTrade = autoTrade
		p.current("auto_trade", "auto_trade", autoTrade)
	}
	if proposals, err := client.TradeProposalsSnapshot(ctx, rpc.TradeProposalSnapshotParams{}); err != nil {
		p.failed("proposals", err)
	} else {
		p.snap.Proposals = proposals
		p.current("proposals", "proposals", proposals)
	}
	if opportunities, err := client.OpportunitiesSnapshot(ctx, rpc.OpportunitySnapshotParams{}); err != nil {
		p.failed("opportunities", err)
	} else {
		p.snap.Opportunities = opportunities
		p.current("opportunities", "opportunities", opportunities)
	}
	if settings, err := client.Settings(ctx); err != nil {
		p.failed("settings", err)
	} else {
		p.snap.Settings = settings
		p.current("settings", "settings", settings)
	}
}

// readNudges reads the nudges. A failure shows in the source state only, and
// the event carries the public projection.
func (p *pollRun) readNudges(ctx context.Context) {
	nudges, err := p.s.client.NudgesSnapshot(ctx)
	if err != nil || nudges == nil {
		p.snap.Sources["nudges"] = sourceUnavailable(p.snap.Sources["nudges"], p.now)
		return
	}
	nudges.SourceHealth = rpc.NormalizeNudgeSourceHealth(nudges.SourceHealth, len(nudges.Candidates))
	p.snap.Nudges = nudges
	p.snap.Sources["nudges"] = sourceCurrent(p.now)
	if p.s.changed("nudges", nudges) {
		p.events = append(p.events, Event{Type: "nudges", Data: projectPublicNudges(nudges)})
	}
}

// readDailyDiscipline reads what the one-minute cadence covers. The order of
// the reads matters: the daemon composes the alert candidates from the stress,
// rules and open orders it has just evaluated.
func (p *pollRun) readDailyDiscipline(ctx context.Context) {
	p.readStressAndRegime(ctx)
	// Rules ride the stress cadence: same inputs (positions/account),
	// same daily-discipline freshness needs, no extra poll knob. Observe
	// them before reading the source-neutral snapshot so the snapshot
	// includes this cycle's complete unfiltered Rulebook evaluation.
	if rules, err := p.s.client.Rules(ctx); err != nil {
		p.failed("rules", err)
	} else if rules == nil {
		p.failed("rules", errRulesResultUnavailable)
	} else {
		p.snap.Rules = rules
		p.current("rules", "rules", rules)
	}
	// The daemon observes Order Integrity from this same read. The app does
	// not run a parallel order-mismatch watch; the composed candidate
	// snapshot below is the only alert input.
	_, _ = p.s.client.OrdersOpen(ctx, rpc.OrdersOpenParams{})
	// Stress, Rulebook, and Order Integrity have now all observed this
	// cycle. Read their composed source-neutral snapshot without a second
	// broker evaluation or a full-cycle lag.
	if alertClient, ok := p.s.client.(alertCandidateClient); ok {
		alertSnapshot, source, err := p.s.pollAlertCandidates(ctx, alertClient, p.now)
		p.snap.AlertCandidates = alertSnapshot
		p.snap.Sources["alert_candidates"] = source
		if err != nil {
			errorSource := "alert_candidates"
			if isAlertDeliveryDispatchError(err) {
				errorSource = "alert_delivery"
			}
			p.errs = append(p.errs, sourceErr(errorSource, err, p.now))
		}
	}
	// The brief composes stress and other daily-discipline inputs, so it
	// shares this one-minute cadence instead of the five-second app poll.
	if brief, err := p.s.client.Brief(ctx); err != nil {
		p.failed("brief", err)
	} else if brief == nil {
		p.failed("brief", errBriefResultUnavailable)
	} else {
		p.snap.Brief = brief
		p.current("brief", "brief", brief)
	}
}

// readStressAndRegime reads the stress result with the regime it was computed
// under. The two are updated together or not at all; the errors name the one
// that failed where that is known.
func (p *pollRun) readStressAndRegime(ctx context.Context) {
	stress, regime, err := p.s.client.StressWithRegime(ctx)
	if err == nil && stress != nil && regime != nil {
		p.snap.Regime = regime
		p.snap.Sources["regime"] = regimeSourceMeta(p.snap.Sources["regime"], p.now, regime)
		p.changed("regime", "regime", regime)
		p.snap.Stress = stress
		p.current("stress", "stress", stress)
		return
	}
	p.snap.Sources["stress"] = sourceUnavailable(p.snap.Sources["stress"], p.now)
	p.snap.Sources["regime"] = sourceUnavailable(p.snap.Sources["regime"], p.now)
	if err != nil {
		p.errs = append(p.errs, sourceErr("stress", err, p.now))
		if strings.HasPrefix(err.Error(), "regime:") {
			p.errs = append(p.errs, sourceErr("regime", err, p.now))
		}
		return
	}
	if stress == nil {
		p.errs = append(p.errs, sourceErr("stress", errStressResultUnavailable, p.now))
	}
	if regime == nil {
		p.errs = append(p.errs, sourceErr("regime", errRegimeResultUnavailable, p.now))
	}
}

func (s *Service) pollAlertCandidates(ctx context.Context, client alertCandidateClient, now time.Time) (*rpc.AlertCandidateSnapshot, SourceMeta, error) {
	s.alertMu.Lock()
	defer s.alertMu.Unlock()
	// Reserve observation order before the RPC. Otherwise the freshness guard
	// can persist a later synthetic AsOf while this producer read is in flight.
	snapshot, err := client.AlertCandidates(ctx)
	s.mu.Lock()
	prior := cloneAlertCandidateSnapshot(s.snapshot.AlertCandidates)
	priorSource := s.snapshot.Sources["alert_candidates"]
	authority := s.alertAuthority
	s.mu.Unlock()

	current, source, observeErr := observeAlertCandidates(ctx, snapshot, err, authority, now, s.stressEvery, prior, priorSource)
	s.mu.Lock()
	s.snapshot.AlertCandidates = cloneAlertCandidateSnapshot(current)
	s.snapshot.Sources["alert_candidates"] = source
	s.mu.Unlock()
	return current, source, observeErr
}

func observeAlertCandidates(
	ctx context.Context,
	snapshot *rpc.AlertCandidateSnapshot,
	err error,
	authority AlertSnapshotAuthority,
	now time.Time,
	maxAge time.Duration,
	prior *rpc.AlertCandidateSnapshot,
	priorSource SourceMeta,
) (*rpc.AlertCandidateSnapshot, SourceMeta, error) {
	if err != nil || snapshot == nil {
		if err == nil {
			err = errAlertCandidatesUnavailable
		}
		unavailable := unavailableAlertCandidateSnapshot(now, nil, prior, currentAlertDeliveryView(authority, now))
		if persistErr := observeUnavailableAlertSnapshot(ctx, authority, unavailable); persistErr != nil {
			return unavailable, sourceUnavailableWithReason(priorSource, now, SourceReasonPersistenceUnavailable), errors.Join(err, persistErr)
		}
		return unavailable, sourceUnavailable(priorSource, now), err
	}
	if err := rpc.ValidateAlertCandidateSnapshot(*snapshot); err != nil {
		unavailable := unavailableAlertCandidateSnapshot(now, nil, prior, currentAlertDeliveryView(authority, now))
		if persistErr := observeUnavailableAlertSnapshot(ctx, authority, unavailable); persistErr != nil {
			return unavailable, sourceUnavailableWithReason(priorSource, now, SourceReasonPersistenceUnavailable), errors.Join(err, persistErr)
		}
		return unavailable, sourceUnavailableWithReason(priorSource, now, SourceReasonProducerUnavailable), err
	}

	current := cloneAlertCandidateSnapshot(snapshot)
	if prior != nil && prior.AuthorityScope != current.AuthorityScope {
		// SourceMeta is public transport/freshness posture. Never carry a last
		// success timestamp from a different private broker authority.
		priorSource = SourceMeta{}
	}
	if alertCandidateSnapshotExpired(current, now, maxAge) {
		current = staleAlertCandidateSnapshot(now, current)
	}
	if authority != nil {
		if applied, err := authority.Observe(ctx, *current); err != nil {
			if alertSnapshotObservationApplied(applied, current) {
				return current, alertCandidateSourceMeta(priorSource, now, current), errors.Join(errAlertDeliveryDispatch, err)
			}
			fallbackSeed := current
			reason := SourceReasonPersistenceUnavailable
			if errors.Is(err, state.ErrAlertDeliveryOldSnapshot) {
				fallbackSeed = nil
				reason = SourceReasonProducerUnavailable
			}
			unavailable := unavailableAlertCandidateSnapshot(now, fallbackSeed, prior, authority.Current(now))
			if persistErr := observeUnavailableAlertSnapshot(ctx, authority, unavailable); persistErr != nil {
				err = errors.Join(err, persistErr)
				reason = SourceReasonPersistenceUnavailable
			}
			return unavailable, sourceUnavailableWithReason(priorSource, now, reason), err
		}
	}
	return current, alertCandidateSourceMeta(priorSource, now, current), nil
}

func observeUnavailableAlertSnapshot(ctx context.Context, authority AlertSnapshotAuthority, snapshot *rpc.AlertCandidateSnapshot) error {
	if authority == nil || snapshot == nil {
		return nil
	}
	_, err := authority.Observe(ctx, *snapshot)
	return err
}

func isAlertDeliveryDispatchError(err error) bool {
	return errors.Is(err, errAlertDeliveryDispatch)
}

func alertSnapshotObservationApplied(view state.AlertDeliveryView, snapshot *rpc.AlertCandidateSnapshot) bool {
	return snapshot != nil && view.Initialized && view.AuthorityScope == snapshot.AuthorityScope && view.AsOf.Equal(snapshot.AsOf)
}

func currentAlertDeliveryView(authority AlertSnapshotAuthority, now time.Time) state.AlertDeliveryView {
	if authority == nil {
		return state.AlertDeliveryView{}
	}
	return authority.Current(now)
}

func unavailableAlertCandidateSnapshot(now time.Time, valid, prior *rpc.AlertCandidateSnapshot, view state.AlertDeliveryView) *rpc.AlertCandidateSnapshot {
	asOf := now
	var expected []rpc.AlertSource
	authorityScope := ""
	if valid != nil && len(valid.Coverage.ExpectedSources) > 0 {
		expected = append([]rpc.AlertSource{}, valid.Coverage.ExpectedSources...)
		authorityScope = valid.AuthorityScope
		if !valid.AsOf.Before(asOf) {
			asOf = valid.AsOf.Add(time.Nanosecond)
		}
	}
	if authorityScope == "" {
		authorityScope = view.AuthorityScope
	}
	if len(expected) == 0 && view.Initialized && len(view.Coverage.ExpectedSources) > 0 {
		expected = append([]rpc.AlertSource{}, view.Coverage.ExpectedSources...)
	}
	if view.Initialized && !view.AsOf.Before(asOf) {
		asOf = view.AsOf.Add(time.Nanosecond)
	}
	if len(expected) == 0 && prior != nil && len(prior.Coverage.ExpectedSources) > 0 {
		expected = append([]rpc.AlertSource{}, prior.Coverage.ExpectedSources...)
		if !prior.AsOf.Before(asOf) {
			asOf = prior.AsOf.Add(time.Nanosecond)
		}
	}
	if authorityScope == "" && prior != nil {
		authorityScope = prior.AuthorityScope
	}
	if len(expected) == 0 || authorityScope == "" {
		return nil
	}
	slices.Sort(expected)
	sources := make([]rpc.AlertSourceCoverage, 0, len(expected))
	for _, source := range expected {
		sources = append(sources, rpc.AlertSourceCoverage{
			Source: source, Status: "unavailable", Reason: "producer_unavailable",
			EvidenceHealth: rpc.AlertEvidenceUnavailable,
		})
	}
	return &rpc.AlertCandidateSnapshot{
		SchemaVersion:  rpc.AlertCandidateSnapshotVersion,
		AuthorityScope: authorityScope,
		AsOf:           asOf,
		CurrentState:   rpc.AlertSnapshotUnknown,
		Coverage: rpc.AlertCoverage{
			State:           rpc.AlertCoverageUnavailable,
			Freshness:       rpc.AlertCoverageUnknown,
			AsOf:            asOf,
			ExpectedSources: expected,
			CoveredSources:  []rpc.AlertSource{},
		},
		Sources:    sources,
		Candidates: []rpc.AlertCandidate{},
	}
}

func alertCandidateSourceMeta(prior SourceMeta, now time.Time, snapshot *rpc.AlertCandidateSnapshot) SourceMeta {
	if snapshot == nil || snapshot.Coverage.State == rpc.AlertCoverageUnavailable || snapshot.Coverage.Freshness == rpc.AlertCoverageUnknown {
		return sourceUnavailableWithReason(prior, now, SourceReasonProducerUnavailable)
	}
	if snapshot.Coverage.Freshness == rpc.AlertCoverageStale {
		return SourceMeta{UpdatedAt: now, LastSuccessAt: snapshot.Coverage.AsOf.UTC(), State: SourceStateStale, Reason: SourceReasonPollStale}
	}
	return SourceMeta{UpdatedAt: now, LastSuccessAt: snapshot.Coverage.AsOf.UTC(), State: SourceStateCurrent}
}

func alertCandidateSnapshotExpired(snapshot *rpc.AlertCandidateSnapshot, now time.Time, maxAge time.Duration) bool {
	if snapshot == nil || snapshot.Coverage.Freshness != rpc.AlertCoverageCurrent || snapshot.Coverage.AsOf.IsZero() || maxAge <= 0 {
		return false
	}
	return now.After(snapshot.Coverage.AsOf.Add(maxAge))
}

func regimeSourceMeta(prior SourceMeta, now time.Time, regime *rpc.RegimeMonitorResult) SourceMeta {
	if regime == nil || regime.AuthorityHealth == nil {
		return sourceCurrent(now)
	}
	health := regime.AuthorityHealth
	switch health.Status {
	case rpc.RegimeAuthorityFresh:
		return SourceMeta{UpdatedAt: now, LastSuccessAt: now, State: SourceStateCurrent}
	case rpc.RegimeAuthorityStale:
		return SourceMeta{UpdatedAt: now, LastSuccessAt: now, State: SourceStateStale, Reason: SourceReasonPollStale}
	default:
		return sourceUnavailable(prior, now)
	}
}

// PollNudgesOnce exercises the dedicated one-minute governance source without
// polling account or market surfaces. Daemon evaluator health remains inside
// Nudges; this method owns only app transport freshness.
func (s *Service) PollNudgesOnce(ctx context.Context) Snapshot {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	now := s.now().UTC()
	s.mu.Lock()
	snap := cloneSnapshot(s.snapshot)
	if snap.Sources == nil {
		snap.Sources = map[string]SourceMeta{}
	}
	s.mu.Unlock()
	var events []Event
	if nudges, err := s.client.NudgesSnapshot(ctx); err != nil {
		snap.Sources["nudges"] = sourceUnavailable(snap.Sources["nudges"], now)
	} else if nudges == nil {
		snap.Sources["nudges"] = sourceUnavailable(snap.Sources["nudges"], now)
	} else {
		nudges.SourceHealth = rpc.NormalizeNudgeSourceHealth(nudges.SourceHealth, len(nudges.Candidates))
		snap.Nudges = nudges
		snap.Sources["nudges"] = sourceCurrent(now)
		if s.changed("nudges", nudges) {
			events = append(events, Event{Type: "nudges", Data: projectPublicNudges(nudges)})
		}
	}
	s.mu.Lock()
	s.nextNudges = nextRead(now, nudgesPollEvery)
	s.mu.Unlock()
	return s.publishSnapshot(now, snap, snap.Errors, events, true)
}

// publishSnapshot commits a poll while preserving independently updated quotes
// and alerts. Commit and event fanout share the lock with stream updates, so a
// queued poll event cannot roll a subscriber back after a newer stream event.
// The returned working copy, made only when wanted, shares no mutable maps with
// the published value; neither does the copy subscribers get, if there are any.
func (s *Service) publishSnapshot(now time.Time, snap Snapshot, errors []SourceError, events []Event, wanted bool) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap.Quotes = cloneMarketQuotes(s.snapshot.Quotes)
	snap.AlertCandidates = cloneAlertCandidateSnapshot(s.snapshot.AlertCandidates)
	if source, ok := s.snapshot.Sources["alert_candidates"]; ok {
		if snap.Sources == nil {
			snap.Sources = map[string]SourceMeta{}
		}
		snap.Sources["alert_candidates"] = source
	}
	snap.UpdatedAt = now
	snap.Errors = errors
	snap.Version = s.snapshot.Version + 1
	s.snapshot = snap
	if len(s.subs) > 0 {
		for _, ev := range append(events, Event{Type: "snapshot", Data: cloneSnapshot(s.snapshot)}) {
			if ev.Type == "market_quotes" {
				ev.Data = cloneMarketQuotes(s.snapshot.Quotes)
			}
			s.publishLocked(ev)
		}
	}
	if !wanted {
		return Snapshot{}
	}
	return cloneSnapshot(s.snapshot)
}

type marketQuoteContract struct {
	label    string
	contract rpc.ContractParams
}

var marketQuoteContracts = []marketQuoteContract{
	{
		label:    "SPY",
		contract: rpc.ContractParams{Symbol: "SPY", SecType: "STK", Exchange: "SMART", PrimaryExch: "ARCA", Currency: "USD"},
	},
	{
		label:    "QQQ",
		contract: rpc.ContractParams{Symbol: "QQQ", SecType: "STK", Exchange: "SMART", PrimaryExch: "NASDAQ", Currency: "USD"},
	},
	{
		label:    "IWM",
		contract: rpc.ContractParams{Symbol: "IWM", SecType: "STK", Exchange: "SMART", PrimaryExch: "ARCA", Currency: "USD"},
	},
	{
		label:    "VIX",
		contract: rpc.ContractParams{Symbol: "VIX", SecType: "IND", Exchange: "CBOE", PrimaryExch: "CBOE", Currency: "USD"},
	},
	{
		label:    "HYG",
		contract: rpc.ContractParams{Symbol: "HYG", SecType: "STK", Exchange: "SMART", PrimaryExch: "ARCA", Currency: "USD"},
	},
	{
		label:    "TLT",
		contract: rpc.ContractParams{Symbol: "TLT", SecType: "STK", Exchange: "SMART", PrimaryExch: "NASDAQ", Currency: "USD"},
	},
}

const maxUnderlyingQuoteContracts = 24

func (s *Service) marketQuotes(ctx context.Context, now time.Time, positions *rpc.PositionsResult) (*MarketQuotes, error) {
	s.mu.Lock()
	existing := cloneMarketQuotes(s.snapshot.Quotes)
	revisions := maps.Clone(s.quoteRevisions)
	s.mu.Unlock()
	type result struct {
		label string
		quote *rpc.Quote
		err   error
	}
	freshFor := max(2*s.pollEvery, 15*time.Second)
	contracts := marketQuoteContractsFor(positions, existing, now, freshFor)
	results := make(chan result, len(contracts))
	var wg sync.WaitGroup
	for _, item := range contracts {
		wg.Go(func() {
			quote, err := s.client.Quote(ctx, item.contract)
			results <- result{label: item.label, quote: quote, err: err}
		})
	}
	wg.Wait()
	close(results)

	s.mu.Lock()
	defer s.mu.Unlock()
	out := &MarketQuotes{
		AsOf:   now,
		Quotes: map[string]rpc.Quote{},
		Errors: map[string]string{},
	}
	for res := range results {
		// A stream observation made after this request began owns the symbol,
		// including errors and recovery at the same timestamp as a prior tick.
		if s.quoteRevisions[res.label] != revisions[res.label] {
			continue
		}
		if res.err != nil {
			out.Errors[res.label] = res.err.Error()
			continue
		}
		if res.quote != nil {
			if s.snapshot.Quotes != nil && res.quote.AsOf.Before(s.snapshot.Quotes.Quotes[res.label].AsOf) {
				continue
			}
			out.Quotes[res.label] = *res.quote
		}
	}
	if len(out.Errors) == 0 {
		out.Errors = nil
	}
	if len(out.Quotes) == 0 {
		out.Quotes = nil
	}
	s.snapshot.Quotes = mergeMarketQuotes(s.snapshot.Quotes, out)
	var err error
	if len(out.Errors) > 0 {
		err = errors.New(marketQuoteError(out.Errors))
	}
	return cloneMarketQuotes(s.snapshot.Quotes), err
}

func marketQuoteContractsFor(positions *rpc.PositionsResult, existing *MarketQuotes, now time.Time, freshFor time.Duration) []marketQuoteContract {
	out := make([]marketQuoteContract, 0, len(marketQuoteContracts)+maxUnderlyingQuoteContracts)
	seen := map[string]bool{}
	for _, item := range marketQuoteContracts {
		label := normalizeQuoteLabel(item.label)
		if label == "" || seen[label] {
			continue
		}
		seen[label] = true
		if marketQuoteFresh(existing, label, now, freshFor) {
			continue
		}
		out = append(out, item)
	}
	if positions == nil {
		return out
	}
	added := 0
	for _, group := range positions.ByUnderlying {
		if added >= maxUnderlyingQuoteContracts {
			break
		}
		if !rpc.ExpectsMarketDataGroup(group) {
			continue
		}
		item, ok := underlyingQuoteContract(group)
		if !ok {
			continue
		}
		label := normalizeQuoteLabel(item.label)
		if label == "" || seen[label] {
			continue
		}
		item.label = label
		item.contract.Symbol = label
		out = append(out, item)
		seen[label] = true
		added++
	}
	return out
}

func marketQuoteFresh(existing *MarketQuotes, label string, now time.Time, maxAge time.Duration) bool {
	if existing == nil || maxAge <= 0 {
		return false
	}
	quote, ok := existing.Quotes[normalizeQuoteLabel(label)]
	if !ok {
		return false
	}
	at := quoteFreshnessTime(quote)
	if at.IsZero() {
		at = existing.AsOf
	}
	if at.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if at.After(now) {
		return true
	}
	return now.Sub(at) <= maxAge
}

func quoteFreshnessTime(quote rpc.Quote) time.Time {
	switch {
	case !quote.QuotePriceAt.IsZero():
		return quote.QuotePriceAt
	case !quote.PriceAt.IsZero():
		return quote.PriceAt
	case !quote.AsOf.IsZero():
		return quote.AsOf
	default:
		return time.Time{}
	}
}

func underlyingQuoteContract(group rpc.PositionGroup) (marketQuoteContract, bool) {
	contract, ok := rpc.UnderlyingMarketContract(group)
	return marketQuoteContract{label: contract.Symbol, contract: contract}, ok
}

func normalizeQuoteLabel(value string) string {
	return strings.ToUpper(strings.TrimSpace(value))
}

func (s *Service) applyMarketQuoteFrame(label string, frame rpc.Frame) {
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.advanceQuoteRevision(label)
	if s.snapshot.Quotes == nil {
		s.snapshot.Quotes = &MarketQuotes{}
	}
	if s.snapshot.Quotes.Quotes == nil {
		s.snapshot.Quotes.Quotes = map[string]rpc.Quote{}
	}
	if frame.Error != nil {
		if s.snapshot.Quotes.Errors == nil {
			s.snapshot.Quotes.Errors = map[string]string{}
		}
		s.snapshot.Quotes.Errors[label] = frame.Error.Code + ": " + frame.Error.Message
		s.snapshot.Quotes.AsOf = now
		s.publishQuotesLocked()
		return
	}

	if s.snapshot.Quotes.Errors != nil {
		delete(s.snapshot.Quotes.Errors, label)
		if len(s.snapshot.Quotes.Errors) == 0 {
			s.snapshot.Quotes.Errors = nil
		}
	}
	quote := s.snapshot.Quotes.Quotes[label]
	if quote.Symbol == "" {
		quote.Symbol = label
	}
	if frame.T.IsZero() {
		frame.T = now
	}
	quote.AsOf = frame.T
	quote.PriceAt = frame.T
	quote.QuotePriceAt = frame.T
	if frame.Bid != nil {
		quote.Bid = frame.Bid
	}
	if frame.Ask != nil {
		quote.Ask = frame.Ask
	}
	if frame.Last != nil {
		quote.Last = frame.Last
	}
	if frame.BidSize != nil {
		quote.BidSize = frame.BidSize
	}
	if frame.AskSize != nil {
		quote.AskSize = frame.AskSize
	}
	if frame.DataType != "" {
		quote.DataType = frame.DataType
	}
	if price := marketQuoteFramePrice(frame); price != nil {
		quote.Price = price
		quote.QuotePrice = price
		quote.PriceSource = marketQuoteFramePriceSource(frame)
		quote.QuotePriceSource = quote.PriceSource
		if quote.PrevClose != nil && *quote.PrevClose != 0 {
			change := *price - *quote.PrevClose
			changePct := change / *quote.PrevClose * 100
			quote.Change = new(change)
			quote.ChangePct = new(changePct)
			quote.QuoteChange = new(change)
			quote.QuoteChangePct = new(changePct)
		}
	}
	s.snapshot.Quotes.Quotes[label] = quote
	s.snapshot.Quotes.AsOf = now
	s.publishQuotesLocked()
}

// publishQuotesLocked requires s.mu. Quotes tick all day; without a subscriber
// no copy is made.
func (s *Service) publishQuotesLocked() {
	if len(s.subs) > 0 {
		s.publishLocked(Event{Type: "market_quotes", Data: cloneMarketQuotes(s.snapshot.Quotes)})
	}
}

func (s *Service) applyMarketQuoteError(label string, err error) {
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.advanceQuoteRevision(label)
	if s.snapshot.Quotes == nil {
		s.snapshot.Quotes = &MarketQuotes{}
	}
	if s.snapshot.Quotes.Errors == nil {
		s.snapshot.Quotes.Errors = map[string]string{}
	}
	s.snapshot.Quotes.Errors[label] = err.Error()
	s.snapshot.Quotes.AsOf = now
	s.publishQuotesLocked()
}

// advanceQuoteRevision requires s.mu and orders observations independently of
// broker timestamps, which need not be unique and do not exist on errors.
func (s *Service) advanceQuoteRevision(label string) {
	if s.quoteRevisions == nil {
		s.quoteRevisions = map[string]uint64{}
	}
	s.quoteRevisions[label]++
}

func marketQuoteFramePrice(frame rpc.Frame) *float64 {
	if frame.Last != nil {
		return new(*frame.Last)
	}
	if frame.Bid != nil && frame.Ask != nil {
		return new((*frame.Bid + *frame.Ask) / 2)
	}
	if frame.Bid != nil {
		return new(*frame.Bid)
	}
	if frame.Ask != nil {
		return new(*frame.Ask)
	}
	return nil
}

func marketQuoteFramePriceSource(frame rpc.Frame) string {
	if frame.Last != nil {
		return "last"
	}
	if frame.Bid != nil && frame.Ask != nil {
		return "midpoint"
	}
	if frame.Bid != nil {
		return "bid"
	}
	if frame.Ask != nil {
		return "ask"
	}
	return ""
}

func marketQuoteError(errs map[string]string) string {
	if len(errs) == 0 {
		return ""
	}
	normalized := map[string]string{}
	for symbol, msg := range errs {
		if label := normalizeQuoteLabel(symbol); label != "" && msg != "" {
			normalized[label] = msg
		}
	}
	parts := make([]string, 0, len(errs))
	seen := map[string]bool{}
	for _, symbol := range []string{"SPY", "QQQ", "IWM", "VIX", "HYG", "TLT"} {
		if msg := normalized[symbol]; msg != "" {
			parts = append(parts, symbol+": "+msg)
			seen[symbol] = true
		}
	}
	rest := make([]string, 0, len(errs))
	for symbol := range normalized {
		if symbol != "" && !seen[symbol] {
			rest = append(rest, symbol)
			seen[symbol] = true
		}
	}
	slices.Sort(rest)
	for _, symbol := range rest {
		if msg := normalized[symbol]; msg != "" {
			parts = append(parts, symbol+": "+msg)
		}
	}
	return strings.Join(parts, " | ")
}

func (s *Service) runAlertFreshnessGuard(ctx context.Context) {
	timer := time.NewTimer(s.alertFreshnessDelay(s.now().UTC()))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			now := s.now().UTC()
			s.expireAlertSnapshot(now)
			timer.Reset(s.alertFreshnessDelay(now))
		}
	}
}

func (s *Service) alertFreshnessDelay(now time.Time) time.Duration {
	s.mu.Lock()
	source := s.snapshot.Sources["alert_candidates"]
	s.mu.Unlock()
	if source.State != SourceStateCurrent || source.LastSuccessAt.IsZero() {
		return s.stressEvery
	}
	delay := source.LastSuccessAt.Add(s.stressEvery).Add(time.Nanosecond).Sub(now)
	if delay < time.Millisecond {
		return time.Millisecond
	}
	return delay
}

func (s *Service) expireAlertSnapshot(now time.Time) {
	s.alertMu.Lock()
	defer s.alertMu.Unlock()
	s.mu.Lock()
	prior := cloneAlertCandidateSnapshot(s.snapshot.AlertCandidates)
	priorSource := s.snapshot.Sources["alert_candidates"]
	authority := s.alertAuthority
	s.mu.Unlock()
	if prior == nil || priorSource.State != SourceStateCurrent || priorSource.LastSuccessAt.IsZero() || now.Sub(priorSource.LastSuccessAt) <= s.stressEvery {
		return
	}

	aged := staleAlertCandidateSnapshot(now, prior)
	source := SourceMeta{
		UpdatedAt: now, LastSuccessAt: priorSource.LastSuccessAt,
		State: SourceStateStale, Reason: SourceReasonPollStale,
	}
	if authority != nil {
		if applied, err := authority.Observe(context.Background(), *aged); err != nil && !alertSnapshotObservationApplied(applied, aged) {
			aged = unavailableAlertCandidateSnapshot(now, nil, prior, authority.Current(now))
			source = sourceUnavailableWithReason(priorSource, now, SourceReasonPersistenceUnavailable)
			if aged != nil {
				_, _ = authority.Observe(context.Background(), *aged)
			}
		}
	}
	s.mu.Lock()
	s.snapshot.AlertCandidates = cloneAlertCandidateSnapshot(aged)
	s.snapshot.Sources["alert_candidates"] = source
	s.snapshot.UpdatedAt = now
	s.snapshot.Version++
	s.mu.Unlock()
}

// Snapshot returns a cloned cache view without performing daemon RPC. It ages
// source metadata at read time and may fail-close an expired alert-candidate
// snapshot through the configured app store.
func (s *Service) Snapshot() Snapshot {
	now := s.now().UTC()
	s.expireAlertSnapshot(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := cloneSnapshot(s.snapshot)
	ageSource := func(name string, maxAge time.Duration) {
		source, ok := out.Sources[name]
		if !ok || source.State != SourceStateCurrent || source.LastSuccessAt.IsZero() || now.Sub(source.LastSuccessAt) <= maxAge {
			return
		}
		source.State = SourceStateStale
		source.Reason = SourceReasonPollStale
		out.Sources[name] = source
	}
	ageSource("nudges", nudgesPollEvery)
	for _, name := range []string{"stress", "regime", "rules", "brief"} {
		ageSource(name, s.stressEvery)
	}
	return out
}

func staleAlertCandidateSnapshot(now time.Time, snapshot *rpc.AlertCandidateSnapshot) *rpc.AlertCandidateSnapshot {
	if snapshot == nil {
		return nil
	}
	out := cloneAlertCandidateSnapshot(snapshot)
	out.AsOf = now
	out.Coverage.Freshness = rpc.AlertCoverageStale
	for i := range out.Sources {
		if !out.Sources[i].Covered {
			continue
		}
		out.Sources[i].Status = "stale"
		out.Sources[i].Reason = "freshness_expired"
		out.Sources[i].EvidenceHealth = rpc.AlertEvidenceStale
	}
	staleSources := make(map[rpc.AlertSource]bool, len(out.Sources))
	for _, source := range out.Sources {
		if source.Covered && source.EvidenceHealth == rpc.AlertEvidenceStale {
			staleSources[source.Source] = true
		}
	}
	for i := range out.Candidates {
		candidate := &out.Candidates[i]
		if staleSources[candidate.Source] && candidate.EvidenceHealth == rpc.AlertEvidenceCurrent &&
			(candidate.State == rpc.AlertEpisodeOpen || candidate.State == rpc.AlertEpisodeEscalated) {
			candidate.EvidenceHealth = rpc.AlertEvidenceStale
		}
	}
	hasActive := false
	for _, candidate := range out.Candidates {
		if candidate.State == rpc.AlertEpisodeOpen || candidate.State == rpc.AlertEpisodeEscalated {
			hasActive = true
			break
		}
	}
	if hasActive {
		out.CurrentState = rpc.AlertSnapshotActive
	} else {
		out.CurrentState = rpc.AlertSnapshotUnknown
	}
	return out
}

// Subscribe registers a bounded best-effort event channel and returns an
// idempotent release function that unregisters and closes it. Slow subscribers
// may miss events and must resynchronize from [Service.Snapshot].
func (s *Service) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 32)
	s.mu.Lock()
	s.wakeUnlessWatchedLocked()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	release := func() {
		s.mu.Lock()
		if _, ok := s.subs[ch]; ok {
			delete(s.subs, ch)
			close(ch)
		}
		s.mu.Unlock()
	}
	return ch, release
}

// publishLocked requires s.mu so cache commits and subscriber events have the
// same ordering. Fanout is non-blocking even for a slow subscriber.
func (s *Service) publishLocked(ev Event) {
	for ch := range s.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (s *Service) closeSubscribers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subs {
		close(ch)
		delete(s.subs, ch)
	}
}

func (s *Service) changed(key string, value any) bool {
	b, err := json.Marshal(value)
	if err != nil {
		return true
	}
	hash := sha256.Sum256(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hashes[key] == hash {
		return false
	}
	s.hashes[key] = hash
	return true
}

func sourceErr(source string, _ error, at time.Time) SourceError {
	// Errors originate at broker, transport, and daemon boundaries and are
	// therefore untrusted browser input. Preserve the source and observation
	// time for operator diagnostics, but expose only a stable allowlisted
	// message on the app snapshot. Raw causes belong in local logs.
	return SourceError{Source: source, Message: publicSourceUnavailableMessage, At: at}
}

func cloneSnapshot(in Snapshot) Snapshot {
	out := in
	out.Errors = append([]SourceError(nil), in.Errors...)
	out.Sources = maps.Clone(in.Sources)
	out.Account = cloneAccountResult(in.Account)
	if in.Positions != nil {
		positions := *in.Positions
		positions.Authority = cloneAccountDataAuthority(in.Positions.Authority)
		out.Positions = &positions
	}
	out.Quotes = cloneMarketQuotes(in.Quotes)
	if in.MarketEvents != nil {
		events := *in.MarketEvents
		events.Flags = append([]rpc.MarketEventFlag(nil), in.MarketEvents.Flags...)
		events.SourceHealth = append([]rpc.SourceHealth(nil), in.MarketEvents.SourceHealth...)
		events.WarningDetails = append([]rpc.DataWarning(nil), in.MarketEvents.WarningDetails...)
		if in.MarketEvents.BySymbol != nil {
			events.BySymbol = make(map[string][]rpc.MarketEventFlag, len(in.MarketEvents.BySymbol))
			for sym, flags := range in.MarketEvents.BySymbol {
				events.BySymbol[sym] = append([]rpc.MarketEventFlag(nil), flags...)
			}
		}
		out.MarketEvents = &events
	}
	out.Regime = cloneRegimeMonitor(in.Regime)
	out.AlertCandidates = cloneAlertCandidateSnapshot(in.AlertCandidates)
	out.Brief = cloneBriefResult(in.Brief)
	out.Settings = clonePlatformSettings(in.Settings)
	if in.Nudges != nil {
		nudges := *in.Nudges
		nudges.Candidates = append([]rpc.NudgeCandidate(nil), in.Nudges.Candidates...)
		if in.Nudges.Reconciliation != nil {
			reconciliation := *in.Nudges.Reconciliation
			nudges.Reconciliation = &reconciliation
		}
		if in.Nudges.ConfirmedFlowCoverage != nil {
			coverage := *in.Nudges.ConfirmedFlowCoverage
			nudges.ConfirmedFlowCoverage = &coverage
		}
		nudges.Context = cloneNudgeSnapshotContext(in.Nudges.Context)
		out.Nudges = &nudges
	}
	if in.AutoTrade != nil {
		autoTrade := *in.AutoTrade
		autoTrade.Blockers = append([]rpc.TradingBlocker(nil), in.AutoTrade.Blockers...)
		autoTrade.Policy.Blockers = append([]rpc.TradingBlocker(nil), in.AutoTrade.Policy.Blockers...)
		out.AutoTrade = &autoTrade
	}
	if in.Proposals != nil {
		proposals := *in.Proposals
		proposals.Proposals = append([]rpc.TradeProposal(nil), in.Proposals.Proposals...)
		for i := range proposals.Proposals {
			proposals.Proposals[i].Details = append([]string(nil), in.Proposals.Proposals[i].Details...)
			proposals.Proposals[i].MarketFlags = append([]rpc.MarketEventFlag(nil), in.Proposals.Proposals[i].MarketFlags...)
			proposals.Proposals[i].Blockers = append([]rpc.TradingBlocker(nil), in.Proposals.Proposals[i].Blockers...)
		}
		proposals.Blockers = append([]rpc.TradingBlocker(nil), in.Proposals.Blockers...)
		out.Proposals = &proposals
	}
	return out
}

func cloneAccountResult(in *rpc.AccountResult) *rpc.AccountResult {
	if in == nil {
		return nil
	}
	out := *in
	out.Authority = cloneAccountDataAuthority(in.Authority)
	out.DailyPnL = cloneValue(in.DailyPnL)
	out.PnLUnrealizedTotal = cloneValue(in.PnLUnrealizedTotal)
	out.PnLRealizedTotal = cloneValue(in.PnLRealizedTotal)
	out.CurrencyExposure = append([]rpc.CurrencyExposure(nil), in.CurrencyExposure...)
	if in.DailyPnLObservation != nil {
		observation := *in.DailyPnLObservation
		out.DailyPnLObservation = &observation
	}
	return &out
}

func cloneAccountDataAuthority(in *rpc.AccountDataAuthority) *rpc.AccountDataAuthority {
	if in == nil {
		return nil
	}
	out := *in
	if in.Fields != nil {
		fields := *in.Fields
		out.Fields = &fields
	}
	return &out
}

func cloneAlertCandidateSnapshot(in *rpc.AlertCandidateSnapshot) *rpc.AlertCandidateSnapshot {
	if in == nil {
		return nil
	}
	out := *in
	if in.Coverage.ExpectedSources != nil {
		out.Coverage.ExpectedSources = append([]rpc.AlertSource{}, in.Coverage.ExpectedSources...)
	}
	if in.Coverage.CoveredSources != nil {
		out.Coverage.CoveredSources = append([]rpc.AlertSource{}, in.Coverage.CoveredSources...)
	}
	if in.Sources != nil {
		out.Sources = append([]rpc.AlertSourceCoverage{}, in.Sources...)
	}
	if in.Candidates != nil {
		out.Candidates = append([]rpc.AlertCandidate{}, in.Candidates...)
	}
	return &out
}

func cloneNudgeSnapshotContext(in *rpc.NudgeSnapshotContext) *rpc.NudgeSnapshotContext {
	if in == nil {
		return nil
	}
	out := *in
	if in.Shadow != nil {
		shadow := *in.Shadow
		out.Shadow = &shadow
	}
	if in.Drawdown != nil {
		drawdown := *in.Drawdown
		drawdown.ConsumedPct = cloneValue(in.Drawdown.ConsumedPct)
		out.Drawdown = &drawdown
	}
	return &out
}

func cloneBriefResult(in *rpc.BriefResult) *rpc.BriefResult {
	if in == nil {
		return nil
	}
	out := *in

	// Review movement (post-trade).
	out.Review.SessionPnL.EquityBase = cloneValue(in.Review.SessionPnL.EquityBase)
	out.Review.SessionPnL.DailyPnLBase = cloneValue(in.Review.SessionPnL.DailyPnLBase)
	out.Review.Attribution.Rows = append([]rpc.BriefMover(nil), in.Review.Attribution.Rows...)
	out.Review.Attribution.OtherPnLBase = cloneValue(in.Review.Attribution.OtherPnLBase)
	out.Review.Overrides.Rows = append([]rpc.BriefOverride(nil), in.Review.Overrides.Rows...)
	out.Review.CapitalEvents.LatchAgeDays = cloneValue(in.Review.CapitalEvents.LatchAgeDays)
	out.Review.CapitalEvents.ConsumedPctAtLatch = cloneValue(in.Review.CapitalEvents.ConsumedPctAtLatch)
	out.Review.CapitalEvents.AdjustedPeakBase = cloneValue(in.Review.CapitalEvents.AdjustedPeakBase)
	out.Review.Reconcile.DaysRemaining = cloneValue(in.Review.Reconcile.DaysRemaining)
	out.Review.WorkingOrders.Count = cloneValue(in.Review.WorkingOrders.Count)

	// Ready movement (pre-trade).
	out.Ready.Breadth.PctAbove50DMA = cloneValue(in.Ready.Breadth.PctAbove50DMA)
	out.Ready.Breadth.PctAbove200DMA = cloneValue(in.Ready.Breadth.PctAbove200DMA)
	out.Ready.Breadth.NetNewHighsPct = cloneValue(in.Ready.Breadth.NetNewHighsPct)
	out.Ready.Gamma.Spot = cloneValue(in.Ready.Gamma.Spot)
	out.Ready.Gamma.ZeroGamma = cloneValue(in.Ready.Gamma.ZeroGamma)
	out.Ready.Gamma.GapPct = cloneValue(in.Ready.Gamma.GapPct)
	out.Ready.Gamma.Insight = rpc.CloneGammaInsight(in.Ready.Gamma.Insight)
	out.Ready.Gamma.Quality = rpc.CloneGammaSignalQuality(in.Ready.Gamma.Quality)
	out.Ready.Gamma.ProfileMetrics = rpc.CloneGammaProfileMetrics(in.Ready.Gamma.ProfileMetrics)
	out.Ready.Gamma.WarningDetails = append([]rpc.GammaWarningDetail(nil), in.Ready.Gamma.WarningDetails...)
	out.Ready.MarketEvents = append([]rpc.BriefMarketEventRow(nil), in.Ready.MarketEvents...)
	for i := range out.Ready.MarketEvents {
		out.Ready.MarketEvents[i].Symbols = append([]string(nil), in.Ready.MarketEvents[i].Symbols...)
	}
	out.Ready.Capital.ConsumedPct = cloneValue(in.Ready.Capital.ConsumedPct)
	out.Ready.Capital.DrawdownBase = cloneValue(in.Ready.Capital.DrawdownBase)
	out.Ready.Capital.AdjustedPeakBase = cloneValue(in.Ready.Capital.AdjustedPeakBase)
	out.Ready.Latch.AgeDays = cloneValue(in.Ready.Latch.AgeDays)
	out.Ready.Latch.ConsumedPctAtLatch = cloneValue(in.Ready.Latch.ConsumedPctAtLatch)
	out.Ready.PremiumAtRisk.AmountBase = cloneValue(in.Ready.PremiumAtRisk.AmountBase)
	out.Ready.HedgeCost.AmountBase = cloneValue(in.Ready.HedgeCost.AmountBase)
	out.Ready.PolicyDrift.Rows = append([]rpc.PolicyPinStatus(nil), in.Ready.PolicyDrift.Rows...)
	if in.Ready.MonthlyPulse != nil {
		monthly := *in.Ready.MonthlyPulse
		out.Ready.MonthlyPulse = &monthly
	}
	out.Ready.Cash = rpc.CloneBriefCashRow(in.Ready.Cash)
	// slices.Clone keeps an empty order empty rather than null on the wire.
	out.Ready.Ranked = slices.Clone(in.Ready.Ranked)
	out.AttentionOrder = slices.Clone(in.AttentionOrder)
	if in.Narrative != nil {
		n := *in.Narrative
		n.Lead = append([]rpc.BriefRun(nil), n.Lead...)
		n.Coda = append([]rpc.BriefRun(nil), n.Coda...)
		n.Review = cloneBriefParagraphs(n.Review)
		n.Ready = cloneBriefParagraphs(n.Ready)
		if n.Overview != nil {
			o := *n.Overview
			o.Assessment = append([]rpc.BriefRun(nil), o.Assessment...)
			o.Attention = cloneBriefParagraphs(o.Attention)
			o.Context = cloneBriefParagraphs(o.Context)
			o.Coverage = cloneBriefParagraphs(o.Coverage)
			n.Overview = &o
		}
		out.Narrative = &n
	}

	return &out
}

func cloneBriefParagraphs(in []rpc.BriefParagraph) []rpc.BriefParagraph {
	out := append([]rpc.BriefParagraph(nil), in...)
	for i := range out {
		out[i].Runs = append([]rpc.BriefRun(nil), out[i].Runs...)
	}
	return out
}

func cloneValue[T any](in *T) *T {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func clonePlatformSettings(in *rpc.PlatformSettings) *rpc.PlatformSettings {
	if in == nil {
		return nil
	}
	out := *in
	out.MarketData.Quality.QuoteCounts = maps.Clone(in.MarketData.Quality.QuoteCounts)
	out.MarketData.Quality.DataQuality = append([]rpc.DataQualityHealth(nil), in.MarketData.Quality.DataQuality...)
	return &out
}

func cloneMarketQuotes(in *MarketQuotes) *MarketQuotes {
	if in == nil {
		return nil
	}
	out := *in
	out.Quotes = maps.Clone(in.Quotes)
	out.Errors = maps.Clone(in.Errors)
	return &out
}

func mergeMarketQuotes(existing, update *MarketQuotes) *MarketQuotes {
	if existing == nil {
		return cloneMarketQuotes(update)
	}
	if update == nil {
		return cloneMarketQuotes(existing)
	}
	out := cloneMarketQuotes(existing)
	if out == nil {
		out = &MarketQuotes{}
	}
	if update.AsOf.After(out.AsOf) {
		out.AsOf = update.AsOf
	}
	if len(update.Quotes) > 0 {
		if out.Quotes == nil {
			out.Quotes = map[string]rpc.Quote{}
		}
		if out.Errors != nil {
			for symbol := range update.Quotes {
				delete(out.Errors, symbol)
			}
		}
		maps.Copy(out.Quotes, update.Quotes)
	}
	if len(update.Errors) > 0 {
		if out.Errors == nil {
			out.Errors = map[string]string{}
		}
		maps.Copy(out.Errors, update.Errors)
	} else if len(update.Quotes) > 0 && out.Errors != nil && len(out.Errors) == 0 {
		out.Errors = nil
	}
	if len(out.Quotes) == 0 {
		out.Quotes = nil
	}
	if len(out.Errors) == 0 {
		out.Errors = nil
	}
	return out
}

func cloneRegimeMonitor(in *rpc.RegimeMonitorResult) *rpc.RegimeMonitorResult {
	if in == nil {
		return nil
	}
	out := *in
	if in.AuthorityHealth != nil {
		health := *in.AuthorityHealth
		if in.AuthorityHealth.LastSuccessAt != nil {
			lastSuccess := *in.AuthorityHealth.LastSuccessAt
			health.LastSuccessAt = &lastSuccess
		}
		if in.AuthorityHealth.LastSuccessAgeSeconds != nil {
			age := *in.AuthorityHealth.LastSuccessAgeSeconds
			health.LastSuccessAgeSeconds = &age
		}
		out.AuthorityHealth = &health
	}
	out.Lifecycle.Evidence = append([]rpc.LifecycleEvidence(nil), in.Lifecycle.Evidence...)
	out.Lifecycle.ConfirmedBy = append([]string(nil), in.Lifecycle.ConfirmedBy...)
	out.Lifecycle.Unconfirmed = append([]string(nil), in.Lifecycle.Unconfirmed...)
	out.Lifecycle.Suppressed = append([]string(nil), in.Lifecycle.Suppressed...)
	out.Lifecycle.RejectedBy = append([]string(nil), in.Lifecycle.RejectedBy...)
	out.WarningDetails = append([]rpc.RegimeWarning(nil), in.WarningDetails...)
	out.DataQuality = append([]rpc.DataQualityHealth(nil), in.DataQuality...)
	out.SourceHealth = append([]rpc.CompactSourceHealth(nil), in.SourceHealth...)
	out.Indicators = append([]rpc.RegimeMonitorIndicator(nil), in.Indicators...)
	out.GammaInsights = make([]*rpc.GammaInsight, len(in.GammaInsights))
	for i, insight := range in.GammaInsights {
		out.GammaInsights[i] = rpc.CloneGammaInsight(insight)
	}
	return &out
}

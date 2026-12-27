// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Runtime capital state for the risk constitution (internal-docs/design/risk-policy.md):
// the cash-flow-adjusted equity peak, the drawdown latch, declared capital
// events, statement-authoritative facts, and one-shot overrides.
//
// Authority split: risk-policy.toml owns the numbers, internal/risk owns the
// evaluation, this store owns observed and derived runtime facts. Aggregates
// that can be re-derived from SQLite capital events (declared flows, reconcile
// evidence) are replayed on every bind; statement facts come from retained
// broker evidence. A versioned CAS document owns what those sources cannot
// rebuild: peak, latch, applied statement corrections, daily equity samples,
// overrides. The JSON files below are used only by a store that tests build
// without daemon.db.
//
// The drawdown brake reads this state, and its block tier refuses risk-adding
// orders at preview, at admission and at the final send. A fact this store
// cannot establish must therefore stay unknown, never read as clear.

const (
	StateFile            = "risk-capital-state.json"
	CapitalEventsJournal = "capital-events.jsonl"
	RiskPolicyJournal    = "risk-policy-journal.jsonl"
	StateVer             = 1
	SQLiteDocVer         = 2
	// riskCapitalDailySampleKeep bounds the per-day equity sample cache
	// feeding the same-day recon equity check and the backtest replay.
	riskCapitalDailySampleKeep = 45 * 24 * time.Hour
	// persistEvery throttles equity-cache persistence; latch,
	// peak, and event writes always persist immediately.
	persistEvery = time.Minute
	// repeatPersistEvery throttles a reading that repeats the committed one in
	// everything but its clocks (repeatsCommittedLocked).
	repeatPersistEvery      = 5 * time.Minute
	riskCapitalAutoOrigin   = "daemon-auto"
	riskCapitalScopeVersion = "risk-capital-scope-v1"
)

var errRiskCapitalScopeUnresolved = errors.New("risk capital state requires one concrete account and mode")
var errLegacyRiskCapitalScopeUnresolved = errors.New("legacy risk capital safety state has no account binding; refusing to assign it to an account")

// StateFileV1 is the persisted capital state of one account and mode.
type StateFileV1 struct {
	Broker    string    `json:"broker,omitempty"`
	Version   int       `json:"version"`
	GenesisAt time.Time `json:"genesis_at,omitzero"`
	Seeded    bool      `json:"seeded"`
	// AccountID/AccountMode bind this capital document to one broker identity.
	// SQLite gives every account/mode its own document; the legacy file helper
	// adopts the first accepted live scope and then refuses every other one.
	// A non-live observation can never write a live peak
	// (a paper-pinned rehearsal daemon sharing this state dir once ratcheted
	// the live peak with the paper account's equity).
	AccountID        string    `json:"account_id,omitempty"`
	AccountMode      string    `json:"account_mode,omitempty"`
	AdjustedPeakBase float64   `json:"adjusted_peak_base"`
	PeakAsOf         time.Time `json:"peak_as_of,omitzero"`
	// BrakePeakFromMandate records that the brake last measured from the
	// mandate's confirmed high (brakePeakLocked), so a change of source is
	// journaled once.
	BrakePeakFromMandate  bool                                 `json:"brake_peak_from_mandate,omitempty"`
	LastEquityBase        float64                              `json:"last_equity_base"`
	LastEquityAsOf        time.Time                            `json:"last_equity_as_of,omitzero"`
	DailyEquity           map[string]float64                   `json:"daily_equity,omitempty"`
	DailyValuation        map[string]rpc.ReconRuntimeValuation `json:"daily_valuation,omitempty"`
	LastValuationReportID string                               `json:"last_valuation_report_id,omitempty"`
	LastTier              string                               `json:"last_tier,omitempty"`
	BlockLatched          bool                                 `json:"block_latched"`
	LatchedAt             time.Time                            `json:"latched_at,omitzero"`
	LatchEpisodeSeq       uint64                               `json:"latch_episode_seq,omitempty"`
	LatchConsumedPct      float64                              `json:"latch_consumed_pct,omitempty"`
	// LatchProvisional marks a latch the statement window covering its day
	// has not yet decided; absent on pre-two-stage latches, which therefore
	// stay durable. LatchEquityBase freezes the engagement equity so the
	// statement replay can never dissolve a latch on mark recovery.
	LatchProvisional                  bool                 `json:"latch_provisional,omitempty"`
	LatchEquityBase                   float64              `json:"latch_equity_base,omitempty"`
	Overrides                         []rpc.OverrideRecord `json:"overrides,omitempty"`
	StatementFlowsBase                float64              `json:"statement_flows_base,omitempty"`
	StatementCoverageTo               time.Time            `json:"statement_coverage_to,omitzero"`
	StatementAuthorityActive          bool                 `json:"statement_authority_active,omitempty"`
	IncorporatedStatementLineIDs      []string             `json:"incorporated_statement_line_ids,omitempty"`
	AppliedStatementPeakCorrectionIDs []string             `json:"applied_statement_peak_correction_ids,omitempty"`
	// Mandate is the mandate risk budget's high-water mark and samples
	// (mandate_capital.go); nil until the constitution carries [mandate].
	Mandate *MandateCapitalStateV1 `json:"mandate,omitempty"`
	// OwnerSleeve is the owner sleeve's drawdown-stop series
	// (mandate_sleeve_stop.go); nil until the owner writes
	// [mandate.sleeves] owner_stop_pct.
	OwnerSleeve *MandateOwnerSleeveStateV1 `json:"mandate_owner_sleeve,omitempty"`
}

// CapitalEventV1 is one declared deposit, withdrawal or reconciliation.
type CapitalEventV1 struct {
	Version     int       `json:"version"`
	At          time.Time `json:"at"`
	Type        string    `json:"type"` // deposit | withdrawal | reconcile
	AmountBase  float64   `json:"amount_base,omitempty"`
	EffectiveAt time.Time `json:"effective_at,omitzero"`
	Note        string    `json:"note,omitempty"`
	Origin      string    `json:"origin,omitempty"`
	// ReportID and CoverageTo record which recon report a reconcile signed
	// off: an audit fact previously preserved only in the human message.
	ReportID   string    `json:"report_id,omitempty"`
	CoverageTo time.Time `json:"coverage_to,omitzero"`
}

// CapitalReconRef names the reconciliation report an event signed off.
type CapitalReconRef struct {
	ReportID   string
	CoverageTo time.Time
}

type capitalEventReplay struct {
	declaredFlowsBase      float64
	declaredEvents         []CapitalEventV1
	lastReconciledAt       time.Time
	lastReconcileReportID  string
	lastReconcileSource    string
	lastAutoExtendedAt     time.Time
	lastAutoExtendReportID string
	reconciledReportIDs    map[string]struct{}
}

// SQLiteDocument is the complete authoritative capital state.
// Capital declarations and governance evidence live with the current facts
// so a state transition and the evidence explaining it commit under one CAS.
// The JSONL files are read only by a store without daemon.db, which tests alone
// build.
type SQLiteDocument struct {
	Version     int         `json:"version"`
	State       StateFileV1 `json:"state"`
	OverrideSeq int         `json:"override_seq,omitempty"`
}

// Store is the runtime authority for capital facts. Its methods lock for
// themselves.
type Store struct {
	mu                     sync.Mutex
	now                    func() time.Time
	core                   *corestore.Store
	scope                  stateio.BrokerScope
	scopeKey               string
	revision               int64
	committed              SQLiteDocument
	committedCapitalEvents []CapitalEventV1
	pendingEvents          []corestore.EventInput
	capitalEvents          []CapitalEventV1
	observeConfirmedFlows  func(NudgeConfirmedFlowSnapshot)
	// nudgeCaptureHook is a test-only barrier invoked while mu is held before
	// the atomic capital-report/latch capture.
	nudgeCaptureHook func()
	loaded           bool
	state            StateFileV1
	// Re-derived from capital-events.jsonl on load, maintained incrementally
	// afterwards; never trusted from the state file.
	cumFlowsBase           float64
	declaredEvents         []CapitalEventV1
	lastReconciledAt       time.Time
	lastReconcileReportID  string
	lastReconcileSource    string
	lastAutoExtendedAt     time.Time
	lastAutoExtendReportID string
	reconciledReportIDs    map[string]struct{}
	lastPersistAt          time.Time
	// repeatSeenAt is when the state was last found to repeat the committed
	// one; zero after a commit.
	repeatSeenAt time.Time
	overrideSeq  int
	// scopeRejectionsJournaled throttles equity_observation_rejected journal
	// rows to one per (reason, account) per process.
	scopeRejectionsJournaled map[string]bool
	legacyHasUnscopedSafety  bool
	// warnf reports a save that failed, once per episode, and the first save
	// after it; the daemon's logger, absent in some tests.
	warnf      func(format string, args ...any)
	saveFailed bool
}

// BindCore attaches daemon.db and replays its capital events. The daemon must
// not judge an order before it succeeds.
func (st *Store) BindCore(ctx context.Context, core *corestore.Store) error {
	if st == nil || core == nil {
		return fmt.Errorf("risk capital SQLite authority is unavailable")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, stateio.StateKindRiskCapital)
	if err != nil {
		return fmt.Errorf("load risk capital state from SQLite: %w", err)
	}
	persisted := SQLiteDocument{
		Version: SQLiteDocVer,
		State:   StateFileV1{Version: StateVer},
	}
	revision := int64(0)
	if ok {
		if err := json.Unmarshal(doc.JSON, &persisted); err != nil || persisted.Version != SQLiteDocVer || persisted.State.Version != StateVer {
			if err == nil {
				err = fmt.Errorf("unsupported capital document version %d/state version %d", persisted.Version, persisted.State.Version)
			}
			return fmt.Errorf("decode risk capital state from SQLite: %w", err)
		}
		revision = doc.Revision
	} else {
		return fmt.Errorf("risk capital state is missing from SQLite; cutover bootstrap was not completed")
	}
	events, err := LoadCoreEventsForScope(ctx, core, stateio.DaemonStateScope, stateio.CoreEventCapital)
	if err != nil {
		return fmt.Errorf("load capital events from SQLite: %w", err)
	}
	capitalEvents := make([]CapitalEventV1, 0, len(events))
	for _, event := range events {
		var capital CapitalEventV1
		if err := json.Unmarshal(event.PayloadJSON, &capital); err != nil || capital.Version != 1 {
			return fmt.Errorf("decode capital event %d from SQLite", event.EventSeq)
		}
		capitalEvents = append(capitalEvents, capital)
	}
	legacyScope := riskCapitalDocumentScope(persisted)
	if brokerScopeConcrete(legacyScope) {
		if err := migrateLegacyRiskCapitalScope(ctx, core, legacyScope, persisted); err != nil {
			return err
		}
	}
	st.mu.Lock()
	st.core, st.revision, st.loaded = core, revision, true
	st.scope, st.scopeKey = stateio.BrokerScope{}, stateio.DaemonStateScope
	st.legacyHasUnscopedSafety = !brokerScopeConcrete(legacyScope) && riskCapitalAuthorityHasSafetyContinuity(persisted, capitalEvents)
	st.capitalEvents = append([]CapitalEventV1(nil), capitalEvents...)
	st.installSQLiteDocumentLocked(persisted)
	st.committed = cloneRiskCapitalDocument(persisted)
	st.committedCapitalEvents = append([]CapitalEventV1(nil), capitalEvents...)
	st.mu.Unlock()
	return nil
}

func riskCapitalDocumentScope(doc SQLiteDocument) stateio.BrokerScope {
	mode := strings.ToLower(strings.TrimSpace(doc.State.AccountMode))
	if mode == "" && stateio.BrokerScopeAccountConcrete(doc.State.AccountID) {
		// Account binding predates the mode field. Observe has always accepted
		// live state only, so this legacy value has one safe interpretation.
		mode = rpc.AccountModeLive
	}
	return stateio.RecordScope(doc.State.Broker, strings.ToUpper(strings.TrimSpace(doc.State.AccountID)), mode)
}

// ScopeKey is the opaque storage key of an account and mode. It refuses a
// scope without a concrete account and a paper or live mode.
func ScopeKey(scope stateio.BrokerScope) (string, error) {
	if !brokerScopeConcrete(scope) {
		return "", errRiskCapitalScopeUnresolved
	}
	return riskCapitalScopeVersion + ":" + strings.TrimPrefix(stateio.OpaqueIdentity(riskCapitalScopeVersion,
		strings.ToUpper(strings.TrimSpace(scope.KeyAccount())), strings.ToLower(strings.TrimSpace(scope.Mode))), "sha256:"), nil
}

func riskCapitalAuthorityHasSafetyContinuity(doc SQLiteDocument, events []CapitalEventV1) bool {
	s := doc.State
	return len(events) > 0 || s.Seeded || s.BlockLatched || s.AdjustedPeakBase != 0 || s.LastEquityBase != 0 ||
		!s.GenesisAt.IsZero() || !s.PeakAsOf.IsZero() || !s.LastEquityAsOf.IsZero() || len(s.DailyEquity) > 0 || len(s.DailyValuation) > 0 || s.LastValuationReportID != "" ||
		len(s.Overrides) > 0 || s.StatementAuthorityActive || s.StatementFlowsBase != 0 ||
		!s.StatementCoverageTo.IsZero() || len(s.IncorporatedStatementLineIDs) > 0 || len(s.AppliedStatementPeakCorrectionIDs) > 0
}

// migrateLegacyRiskCapitalScope copies the singleton document and its events
// into the one account/mode scope named inside that document. The singleton
// remains immutable compatibility evidence; all later writes use the scoped
// authority. Existing scoped state always wins, making restart idempotent.
func migrateLegacyRiskCapitalScope(ctx context.Context, core *corestore.Store, scope stateio.BrokerScope, legacy SQLiteDocument) error {
	scopeKey, err := ScopeKey(scope)
	if err != nil {
		return err
	}
	if _, ok, err := core.GetStateDocument(ctx, scopeKey, stateio.StateKindRiskCapital); err != nil {
		return fmt.Errorf("inspect scoped risk capital state: %w", err)
	} else if ok {
		return nil
	}
	legacy.State.AccountID = strings.ToUpper(strings.TrimSpace(scope.Account))
	legacy.State.AccountMode = strings.ToLower(strings.TrimSpace(scope.Mode))
	raw, err := json.Marshal(legacy)
	if err != nil {
		return fmt.Errorf("encode scoped risk capital state: %w", err)
	}
	inputs, err := legacyRiskCapitalEventInputs(ctx, core, scopeKey)
	if err != nil {
		return err
	}
	update := corestore.StateDocumentCAS{ScopeKey: scopeKey, Kind: stateio.StateKindRiskCapital, JSON: raw}
	if len(inputs) == 0 {
		_, err = core.CompareAndSwapStateDocument(ctx, update)
	} else {
		_, _, err = core.CompareAndSwapStateDocumentWithEvents(ctx, update, inputs)
	}
	if err != nil {
		return fmt.Errorf("migrate risk capital state to account scope: %w", err)
	}
	return nil
}

func legacyRiskCapitalEventInputs(ctx context.Context, core *corestore.Store, scopeKey string) ([]corestore.EventInput, error) {
	type sequencedInput struct {
		seq   int64
		input corestore.EventInput
	}
	var all []sequencedInput
	for _, eventType := range []string{stateio.CoreEventCapital, stateio.CoreEventRiskPolicy} {
		events, err := LoadCoreEventsForScope(ctx, core, stateio.DaemonStateScope, eventType)
		if err != nil {
			return nil, fmt.Errorf("load legacy %s events: %w", eventType, err)
		}
		for _, event := range events {
			input := corestore.EventInput{
				ScopeKey: scopeKey, EventKey: event.EventKey, Type: event.Type,
				Action: "scope_migration", Origin: stateio.CoreEventOriginDaemon,
				OccurredAt: event.OccurredAt, PayloadJSON: append([]byte(nil), event.PayloadJSON...),
			}
			switch event.Type {
			case stateio.CoreEventCapital:
				var capital CapitalEventV1
				if err := json.Unmarshal(event.PayloadJSON, &capital); err != nil || capital.Version != 1 {
					return nil, fmt.Errorf("decode legacy capital event %d", event.EventSeq)
				}
				input.Projection.CapitalEvent = &corestore.CapitalEventProjection{
					Kind: capital.Type, AmountBaseText: strconv.FormatFloat(capital.AmountBase, 'g', -1, 64),
					EffectiveAt: capital.EffectiveAt.UTC().Format(time.RFC3339Nano), ReportID: capital.ReportID,
				}
			case stateio.CoreEventRiskPolicy:
				var header struct {
					Kind              string `json:"kind"`
					PolicyID          string `json:"policy_id"`
					PolicyFingerprint string `json:"policy_fingerprint"`
					PolicyVersion     *int64 `json:"policy_version"`
				}
				if err := json.Unmarshal(event.PayloadJSON, &header); err != nil || strings.TrimSpace(header.Kind) == "" {
					return nil, fmt.Errorf("decode legacy risk policy event %d", event.EventSeq)
				}
				input.Projection.RiskPolicyEvent = &corestore.RiskPolicyEventProjection{
					Kind: header.Kind, PolicyID: header.PolicyID, PolicyVersion: header.PolicyVersion,
					PolicyFingerprint: header.PolicyFingerprint,
				}
			}
			all = append(all, sequencedInput{seq: event.EventSeq, input: input})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].seq < all[j].seq })
	out := make([]corestore.EventInput, 0, len(all))
	for _, item := range all {
		out = append(out, item.input)
	}
	return out, nil
}

// LoadCoreEventsForScope reads every event of one type in a scope, oldest
// first.
func LoadCoreEventsForScope(ctx context.Context, core *corestore.Store, scopeKey, eventType string) ([]corestore.EventRecord, error) {
	var out []corestore.EventRecord
	var after int64
	for {
		page, err := core.LoadEvents(ctx, corestore.EventQuery{ScopeKey: scopeKey, Type: eventType, AfterEventSeq: after, Limit: 10000})
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < 10000 {
			return out, nil
		}
		after = page[len(page)-1].EventSeq
	}
}

func cloneRiskCapitalDocument(in SQLiteDocument) SQLiteDocument {
	raw, err := json.Marshal(in)
	if err != nil {
		return SQLiteDocument{Version: SQLiteDocVer, State: StateFileV1{Version: StateVer}}
	}
	var out SQLiteDocument
	if json.Unmarshal(raw, &out) != nil {
		return SQLiteDocument{Version: SQLiteDocVer, State: StateFileV1{Version: StateVer}}
	}
	return out
}

// repeatStandsLocked answers repeatsCommittedLocked at most once per
// persistEvery, since comparing encodes the whole state twice and an account
// is read far more often. In between, a repeat stands: a figure that changes
// then waits for the next look, no longer than persistEvery, which is what a
// change just after a commit has always waited.
func (st *Store) repeatStandsLocked() bool {
	now := st.now()
	if since := now.Sub(st.repeatSeenAt); !st.repeatSeenAt.IsZero() && since >= 0 && since < persistEvery {
		return true
	}
	if !st.repeatsCommittedLocked() {
		return false
	}
	st.repeatSeenAt = now
	return true
}

// repeatsCommittedLocked reports whether the state differs from the committed
// one in nothing but the time of its readings: on a closed market the account
// answers the same figures every minute. Every other field counts as a change,
// one added later included, so a changed figure is never held back. After a
// restart the drawdown brake then reads the same equity, stamped at most
// repeatPersistEvery earlier; an age limit on it can only refuse sooner, and
// the first new reading replaces it.
func (st *Store) repeatsCommittedLocked() bool {
	now, nowErr := json.Marshal(withoutReadingClocks(st.sqliteDocumentLocked()))
	committed, committedErr := json.Marshal(withoutReadingClocks(st.committed))
	return nowErr == nil && committedErr == nil && bytes.Equal(now, committed)
}

// SaveUnsaved commits what the save pace has held back, so an orderly restart
// reads the state exactly as it stood. Only a crash can read it older.
func (st *Store) SaveUnsaved() error {
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.core == nil || st.scopeKey == "" || st.scopeKey == stateio.DaemonStateScope || st.lastPersistAt.IsZero() {
		return nil
	}
	now, err := json.Marshal(st.sqliteDocumentLocked())
	if err != nil {
		return err
	}
	committed, err := json.Marshal(st.committed)
	if err != nil {
		return err
	}
	if len(st.pendingEvents) == 0 && bytes.Equal(now, committed) {
		return nil
	}
	return st.persistLocked(true)
}

// withoutReadingClocks returns a copy of doc without the times its readings
// were taken at. It leaves doc and all it points to untouched.
func withoutReadingClocks(doc SQLiteDocument) SQLiteDocument {
	doc = cloneRiskCapitalDocument(doc)
	doc.State.LastEquityAsOf = time.Time{}
	if m := doc.State.Mandate; m != nil && m.Last != nil {
		m.Last.At = time.Time{}
	}
	if m := doc.State.OwnerSleeve; m != nil {
		m.LastAt = time.Time{}
	}
	for day, v := range doc.State.DailyValuation {
		v.AsOf = time.Time{}
		for i := range v.Positions {
			v.Positions[i].ObservedAt = time.Time{}
		}
		for currency, native := range v.Currencies {
			native.FXObservedAt = time.Time{}
			v.Currencies[currency] = native
		}
		doc.State.DailyValuation[day] = v
	}
	return doc
}

func (st *Store) sqliteDocumentLocked() SQLiteDocument {
	return SQLiteDocument{
		Version: SQLiteDocVer, State: st.state,
		OverrideSeq: st.overrideSeq,
	}
}

func (st *Store) installSQLiteDocumentLocked(doc SQLiteDocument) {
	st.state = doc.State
	st.state.Version = StateVer
	if st.state.BlockLatched && st.state.LatchEpisodeSeq == 0 {
		st.state.LatchEpisodeSeq = 1
	}
	st.overrideSeq = doc.OverrideSeq
	replayed := replayCapitalEventSlice(st.capitalEvents)
	st.cumFlowsBase = replayed.declaredFlowsBase
	st.declaredEvents = replayed.declaredEvents
	st.lastReconciledAt = replayed.lastReconciledAt
	st.lastReconcileReportID = replayed.lastReconcileReportID
	st.lastReconcileSource = replayed.lastReconcileSource
	st.lastAutoExtendedAt = replayed.lastAutoExtendedAt
	st.lastAutoExtendReportID = replayed.lastAutoExtendReportID
	st.reconciledReportIDs = replayed.reconciledReportIDs
}

// selectScopeLocked installs the current document for one explicit account
// and mode. The mutex makes a scope switch one serialized generation: pending
// writes from the old account are committed before the new account can load.
func (st *Store) selectScopeLocked(scope stateio.BrokerScope) error {
	if st.core == nil {
		return nil
	}
	scopeKey, err := ScopeKey(scope)
	if err != nil {
		return err
	}
	if st.scopeKey == scopeKey && sameBrokerScope(st.scope, scope) {
		return nil
	}
	if st.legacyHasUnscopedSafety {
		return errLegacyRiskCapitalScopeUnresolved
	}
	if st.scopeKey != "" && st.scopeKey != stateio.DaemonStateScope {
		if err := st.persistLocked(true); err != nil {
			return fmt.Errorf("commit previous risk capital scope: %w", err)
		}
	}
	doc := SQLiteDocument{
		Version: SQLiteDocVer,
		State: StateFileV1{
			Version: StateVer, Broker: scope.BrokerField(), AccountID: strings.ToUpper(strings.TrimSpace(scope.Account)),
			AccountMode: strings.ToLower(strings.TrimSpace(scope.Mode)),
		},
	}
	revision := int64(0)
	persisted, ok, err := st.core.GetStateDocument(context.Background(), scopeKey, stateio.StateKindRiskCapital)
	if err != nil {
		return fmt.Errorf("load scoped risk capital state: %w", err)
	}
	if ok {
		if err := json.Unmarshal(persisted.JSON, &doc); err != nil || doc.Version != SQLiteDocVer || doc.State.Version != StateVer {
			if err == nil {
				err = fmt.Errorf("unsupported capital document version %d/state version %d", doc.Version, doc.State.Version)
			}
			return fmt.Errorf("decode scoped risk capital state: %w", err)
		}
		docScope := riskCapitalDocumentScope(doc)
		if !sameBrokerScope(docScope, scope) {
			return fmt.Errorf("scoped risk capital document identity mismatch")
		}
		revision = persisted.Revision
	}
	events, err := LoadCoreEventsForScope(context.Background(), st.core, scopeKey, stateio.CoreEventCapital)
	if err != nil {
		return fmt.Errorf("load scoped capital events: %w", err)
	}
	capitalEvents := make([]CapitalEventV1, 0, len(events))
	for _, event := range events {
		var capital CapitalEventV1
		if err := json.Unmarshal(event.PayloadJSON, &capital); err != nil || capital.Version != 1 {
			return fmt.Errorf("decode scoped capital event %d", event.EventSeq)
		}
		capitalEvents = append(capitalEvents, capital)
	}
	st.scope = stateio.BrokerScope{Kind: scope.Kind, Account: strings.ToUpper(strings.TrimSpace(scope.Account)), Mode: strings.ToLower(strings.TrimSpace(scope.Mode))}
	st.scopeKey = scopeKey
	st.revision = revision
	st.capitalEvents = append([]CapitalEventV1(nil), capitalEvents...)
	st.pendingEvents = nil
	st.installSQLiteDocumentLocked(doc)
	st.committed = cloneRiskCapitalDocument(doc)
	st.committedCapitalEvents = append([]CapitalEventV1(nil), capitalEvents...)
	return nil
}

// appendCapitalEvent journals one declared capital event.
func (st *Store) appendCapitalEvent(ev CapitalEventV1) error {
	if st != nil && st.core != nil {
		raw, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		st.capitalEvents = append(st.capitalEvents, ev)
		st.pendingEvents = append(st.pendingEvents, corestore.EventInput{
			ScopeKey: st.scopeKey,
			EventKey: stateio.CoreEventKey(stateio.CoreEventCapital, ev.At, raw, len(st.capitalEvents)),
			Type:     stateio.CoreEventCapital, Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon,
			OccurredAt: ev.At, PayloadJSON: raw,
			Projection: corestore.EventProjection{CapitalEvent: &corestore.CapitalEventProjection{
				Kind: ev.Type, AmountBaseText: strconv.FormatFloat(ev.AmountBase, 'g', -1, 64),
				EffectiveAt: ev.EffectiveAt.UTC().Format(time.RFC3339Nano), ReportID: ev.ReportID,
			}},
		})
		return nil
	}
	return appendCapitalEvent(ev)
}

// QueueGovernanceEvent journals one governance fact with the store's next
// commit. Use RecordGovernanceEventForScope for an act that must be durable
// before the caller continues.
func (st *Store) QueueGovernanceEvent(entry map[string]any) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.appendPolicyJournalLocked(entry)
}

// appendPolicyJournalLocked queues one governance event; the caller holds mu.
func (st *Store) appendPolicyJournalLocked(entry map[string]any) {
	if st != nil && st.core != nil {
		raw, err := json.Marshal(entry)
		if err == nil {
			at := st.now().UTC()
			if value, ok := entry["at"].(time.Time); ok && !value.IsZero() {
				at = value.UTC()
			}
			kind := strings.TrimSpace(fmt.Sprint(entry["kind"]))
			if kind == "" {
				kind = "governance_event"
			}
			projection := corestore.RiskPolicyEventProjection{
				Kind: kind, PolicyID: strings.TrimSpace(fmt.Sprint(entry["policy_id"])),
				PolicyFingerprint: strings.TrimSpace(fmt.Sprint(entry["policy_fingerprint"])),
			}
			if version, ok := integerAny(entry["policy_version"]); ok {
				projection.PolicyVersion = &version
			}
			st.pendingEvents = append(st.pendingEvents, corestore.EventInput{
				ScopeKey: st.scopeKey,
				EventKey: stateio.CoreEventKey(stateio.CoreEventRiskPolicy, at, raw, int(st.revision)+len(st.pendingEvents)+1),
				Type:     stateio.CoreEventRiskPolicy, Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon,
				OccurredAt: at, PayloadJSON: raw,
				Projection: corestore.EventProjection{RiskPolicyEvent: &projection},
			})
		}
		return
	}
	appendRiskPolicyJournal(entry)
}

func integerAny(value any) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		return int64(v), v == float64(int64(v))
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	default:
		return 0, false
	}
}

func (st *Store) loadLocked() {
	if st.loaded {
		return
	}
	st.loaded = true
	if path, err := stateio.DefaultTradingStatePath(StateFile); err == nil {
		if data, err := os.ReadFile(path); err == nil {
			var f StateFileV1
			if json.Unmarshal(data, &f) == nil && f.Version == StateVer {
				st.state = f
			}
		}
	}
	st.state.Version = StateVer
	if st.state.BlockLatched && st.state.LatchEpisodeSeq == 0 {
		// Backward-compatible replay for a latch created before the opaque
		// episode counter existed. Snapshot reads do not persist this upgrade.
		st.state.LatchEpisodeSeq = 1
	}
	// Journal replay owns flows and reconciliation recency.
	replayed := replayCapitalEvents()
	st.cumFlowsBase = replayed.declaredFlowsBase
	st.declaredEvents = replayed.declaredEvents
	st.lastReconciledAt = replayed.lastReconciledAt
	st.lastReconcileReportID = replayed.lastReconcileReportID
	st.lastReconcileSource = replayed.lastReconcileSource
	st.lastAutoExtendedAt = replayed.lastAutoExtendedAt
	st.lastAutoExtendReportID = replayed.lastAutoExtendReportID
	st.reconciledReportIDs = replayed.reconciledReportIDs
}

func replayCapitalEvents() capitalEventReplay {
	path, err := stateio.DefaultTradingStatePath(CapitalEventsJournal)
	if err != nil {
		return capitalEventReplay{reconciledReportIDs: make(map[string]struct{})}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return capitalEventReplay{reconciledReportIDs: make(map[string]struct{})}
	}
	var events []CapitalEventV1
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev CapitalEventV1
		if json.Unmarshal([]byte(line), &ev) != nil || ev.Version != 1 {
			continue
		}
		events = append(events, ev)
	}
	return replayCapitalEventSlice(events)
}

func replayCapitalEventSlice(events []CapitalEventV1) capitalEventReplay {
	out := capitalEventReplay{reconciledReportIDs: make(map[string]struct{})}
	for _, ev := range events {
		switch ev.Type {
		case "deposit":
			out.declaredFlowsBase += ev.AmountBase
			out.declaredEvents = append(out.declaredEvents, ev)
		case "withdrawal":
			out.declaredFlowsBase -= ev.AmountBase
			out.declaredEvents = append(out.declaredEvents, ev)
		case "reconcile":
			if ev.ReportID != "" {
				out.reconciledReportIDs[ev.ReportID] = struct{}{}
			}
			if ev.At.After(out.lastReconciledAt) {
				out.lastReconciledAt = ev.At
				out.lastReconcileReportID = ev.ReportID
				out.lastReconcileSource = rpc.ReconcileSourceHuman
				if ev.Origin == riskCapitalAutoOrigin {
					out.lastReconcileSource = rpc.ReconcileSourceAutomatic
				}
			}
			if ev.Origin == riskCapitalAutoOrigin && ev.At.After(out.lastAutoExtendedAt) {
				out.lastAutoExtendedAt = ev.At
				out.lastAutoExtendReportID = ev.ReportID
			}
		}
	}
	return out
}

func (st *Store) persistLocked(force bool) error {
	if st.core != nil {
		// The equity cache (last reading, daily samples) is throttled as
		// persistEvery says; latch, peak, tier, scope and event
		// writes arrive forced and always commit. Until 2026-12 the throttle
		// sat below this branch and guarded only the legacy file, so every
		// account read (the 30 s proposal refresh among them) rewrote the
		// whole document, valuation samples included, under the store's
		// write lock. A scope switch forces the previous scope's commit, and
		// the first reading of a day is forced by the caller.
		// A wall-clock step backwards reads as elapsed, so it cannot hold
		// writes back until the clock catches up.
		if since := st.now().Sub(st.lastPersistAt); !force && len(st.pendingEvents) == 0 && !st.saveFailed && !st.lastPersistAt.IsZero() && since >= 0 &&
			(since < persistEvery || since < repeatPersistEvery && st.repeatStandsLocked()) {
			return nil
		}
		doc := st.sqliteDocumentLocked()
		raw, err := json.Marshal(doc)
		if err == nil {
			var saved corestore.StateDocument
			if st.scopeKey == "" || st.scopeKey == stateio.DaemonStateScope {
				err = errRiskCapitalScopeUnresolved
			} else {
				update := corestore.StateDocumentCAS{ScopeKey: st.scopeKey, Kind: stateio.StateKindRiskCapital, ExpectedRevision: st.revision, JSON: raw}
				if len(st.pendingEvents) > 0 {
					saved, _, err = st.core.CompareAndSwapStateDocumentWithEvents(context.Background(), update, st.pendingEvents)
				} else {
					saved, err = st.core.CompareAndSwapStateDocument(context.Background(), update)
				}
			}
			if err == nil {
				st.revision = saved.Revision
				st.committed = cloneRiskCapitalDocument(doc)
				st.committedCapitalEvents = append([]CapitalEventV1(nil), st.capitalEvents...)
				st.pendingEvents = nil
				st.lastPersistAt, st.repeatSeenAt = st.now(), time.Time{}
				if st.saveFailed {
					st.saveFailed = false
					st.warn("risk capital state saves again at revision %d", saved.Revision)
				}
				return nil
			}
		}
		// The mutex keeps the uncommitted state private; restore the last
		// committed generation before any caller can observe it.
		st.installSQLiteDocumentLocked(cloneRiskCapitalDocument(st.committed))
		st.capitalEvents = append([]CapitalEventV1(nil), st.committedCapitalEvents...)
		replayed := replayCapitalEventSlice(st.capitalEvents)
		st.cumFlowsBase = replayed.declaredFlowsBase
		st.declaredEvents = replayed.declaredEvents
		st.lastReconciledAt = replayed.lastReconciledAt
		st.lastReconcileReportID = replayed.lastReconcileReportID
		st.lastReconcileSource = replayed.lastReconcileSource
		st.lastAutoExtendedAt = replayed.lastAutoExtendedAt
		st.lastAutoExtendReportID = replayed.lastAutoExtendReportID
		st.reconciledReportIDs = replayed.reconciledReportIDs
		st.pendingEvents = nil
		if err == nil {
			err = fmt.Errorf("encode risk capital SQLite document")
		}
		// A conflict means the database holds another revision than the one
		// this store last saved: a save it lost, or another writer. The
		// database is the authority, so reload it; kept, the stale revision
		// failed every later save until a restart (nine hours, live). The
		// change is dropped and the next one is judged on the saved state.
		if _, conflict := errors.AsType[*corestore.RevisionConflictError](err); conflict {
			scope := st.scope
			st.scopeKey = ""
			if reloadErr := st.selectScopeLocked(scope); reloadErr != nil {
				err = errors.Join(err, fmt.Errorf("reload saved risk capital state: %w", reloadErr))
			}
		}
		if !st.saveFailed {
			st.saveFailed = true
			st.warn("risk capital state could not be saved; the change is dropped and the next one is judged on the saved state: %v", err)
		}
		return fmt.Errorf("persist risk capital state in SQLite: %w", err)
	}
	now := st.now()
	if !force && now.Sub(st.lastPersistAt) < persistEvery {
		return nil
	}
	st.lastPersistAt = now
	if path, err := stateio.DefaultTradingStatePath(StateFile); err == nil {
		if data, err := json.Marshal(st.state); err == nil {
			_ = stateio.WritePrivateStateAtomic(path, data) // best-effort, never fails the hot path
		}
	}
	return nil
}

// mandateBrakeMarkLocked is the mandate's confirmed high-water mark in the
// brake's own series (equity − flows; the mandate's series counts flows from
// its start), and when it was set. ok is false without a [mandate] whose
// series has started, the condition MandateCapitalForScope reads the mark on.
func (st *Store) mandateBrakeMarkLocked(c *risk.Constitution) (mark float64, asOf time.Time, ok bool) {
	m := st.state.Mandate
	if c == nil || c.Mandate == nil || m == nil || m.StartedAt != c.Mandate.StartedAt || !m.Seeded {
		return 0, time.Time{}, false
	}
	return m.HWMAdjustedEquity - m.FlowsAtStart, m.HWMAsOf, true
}

// brakePeakLocked is the adjusted peak the drawdown brake measures the fall
// from. While a [mandate] is active that is the mandate's confirmed
// high-water mark, so the brake and the mandate read one drawdown and the
// rule that confirms a high has one owner (ObserveMandateLockedForTest). The stored
// peak, which every single print ratchets, still bounds it from above: a
// journaled reset, a peak correction or a statement deposit correction that
// lowered the stored peak under the mark keeps its effect, and the mandate
// never moves the block earlier than the brake's own peak puts it. Without
// an active mandate it is the stored peak, as before.
func (st *Store) brakePeakLocked(c *risk.Constitution) (peak float64, asOf time.Time, fromMandate bool) {
	if mark, at, ok := st.mandateBrakeMarkLocked(c); ok && st.state.Seeded && mark <= st.state.AdjustedPeakBase {
		return mark, at, true
	}
	return st.state.AdjustedPeakBase, st.state.PeakAsOf, false
}

// runtimeLocked builds the evaluator's view of the state.
func (st *Store) runtimeLocked(c *risk.Constitution, now time.Time) risk.CapitalRuntime {
	flows, _, _ := st.effectiveFlowsLocked(c)
	peak, peakAsOf, _ := st.brakePeakLocked(c)
	var overrideUntil time.Time
	for _, o := range st.state.Overrides {
		if o.Active && o.Control == "capital.max_unreconciled_days" && !now.After(o.ExpiresAt) && o.ExpiresAt.After(overrideUntil) {
			overrideUntil = o.ExpiresAt
		}
	}
	return risk.CapitalRuntime{
		AdjustedPeakBase:          peak,
		PeakAsOf:                  peakAsOf,
		CumExternalFlowsBase:      flows,
		Seeded:                    st.state.Seeded,
		BlockLatched:              st.state.BlockLatched,
		LatchProvisional:          st.state.LatchProvisional,
		LastReconciledAt:          st.lastReconciledAt,
		UnreconciledOverrideUntil: overrideUntil,
	}
}

func (st *Store) effectiveFlowsLocked(c *risk.Constitution) (effective, statement float64, source string) {
	if c == nil || !c.Semantics().StatementReconciliation {
		return st.cumFlowsBase, 0, rpc.CapitalFlowSourceDeclared
	}
	statement = st.state.StatementFlowsBase
	for _, ev := range st.declaredEvents {
		effectiveAt := ev.EffectiveAt
		if effectiveAt.IsZero() {
			effectiveAt = ev.At
		}
		if st.state.Seeded && !st.state.GenesisAt.IsZero() && UTCDateBefore(effectiveAt, st.state.GenesisAt) {
			continue
		}
		if !st.state.StatementCoverageTo.IsZero() && !UTCDateAfter(effectiveAt, st.state.StatementCoverageTo) {
			continue
		}
		if ev.Type == "deposit" {
			statement += ev.AmountBase
		} else if ev.Type == "withdrawal" {
			statement -= ev.AmountBase
		}
	}
	return statement, statement, rpc.CapitalFlowSourceStatement
}

// Observe incorporates one live, same-account equity reading and journals
// peak and brake transitions. recoveryAllowed requires an active policy and
// proven account currency at the caller; a latched brake clears on recovery
// only when that policy also sets drawdown.release = automatic. It returns whether this is the first
// reading for the day, so the caller can refresh reconciliation evidence.

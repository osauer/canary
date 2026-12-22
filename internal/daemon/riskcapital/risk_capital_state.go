// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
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
// overrides. The legacy files below are read only by the importer and tests.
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
	// PersistEvery throttles equity-cache persistence; latch,
	// peak, and event writes always persist immediately.
	PersistEvery            = time.Minute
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
	OwnerSleeve *mandateOwnerSleeveStateV1 `json:"mandate_owner_sleeve,omitempty"`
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
// The old JSONL files are read only by the explicit cutover importer.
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
	overrideSeq            int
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
	AppendRiskPolicyJournal(entry)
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
		// PersistEvery says; latch, peak, tier, scope and event
		// writes arrive forced and always commit. Until 2026-12 the throttle
		// sat below this branch and guarded only the legacy file, so every
		// account read (the 30 s proposal refresh among them) rewrote the
		// whole document, valuation samples included, under the store's
		// write lock. A scope switch forces the previous scope's commit, and
		// the first reading of a day is forced by the caller.
		// A wall-clock step backwards reads as elapsed, so it cannot hold
		// writes back until the clock catches up.
		if since := st.now().Sub(st.lastPersistAt); !force && len(st.pendingEvents) == 0 && !st.saveFailed && !st.lastPersistAt.IsZero() && since >= 0 && since < PersistEvery {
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
				st.lastPersistAt = st.now()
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
	if !force && now.Sub(st.lastPersistAt) < PersistEvery {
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
func (st *Store) Observe(equityBase float64, asOf time.Time, c *risk.Constitution, scope stateio.BrokerScope, recoveryAllowed bool) bool {
	return st.ObserveWithPnL(equityBase, MandatePnLReading{}, asOf, c, scope, recoveryAllowed)
}

// ObserveWithPnL is Observe with the broker's daily P&L of the same read,
// which the mandate's flow check sets against the equity move
// (mandate_capital.go).
func (st *Store) ObserveWithPnL(equityBase float64, pnl MandatePnLReading, asOf time.Time, c *risk.Constitution, scope stateio.BrokerScope, recoveryAllowed bool) bool {
	return st.ObserveWithValuation(equityBase, pnl, asOf, c, scope, recoveryAllowed, nil)
}

// ObserveWithValuation is ObserveWithValuationAndSession with the options
// market open.
func (st *Store) ObserveWithValuation(equityBase float64, pnl MandatePnLReading, asOf time.Time, c *risk.Constitution, scope stateio.BrokerScope, recoveryAllowed bool, valuation *rpc.ReconRuntimeValuation) bool {
	return st.ObserveWithValuationAndSession(equityBase, pnl, asOf, c, scope, recoveryAllowed, valuation, true)
}

// ObserveWithValuationAndSession records an account equity reading and evaluates
// the drawdown brake. When optionsOpen is false (US options session closed
// under 23/5 overnight stock trading), ratcheting high-water marks (drawdown
// peak and mandate HWM) stay frozen once seeded so mixed overnight marks cannot
// manufacture a phantom peak, while the drawdown brake latch and automatic
// release stay live 24/7.
func (st *Store) ObserveWithValuationAndSession(equityBase float64, pnl MandatePnLReading, asOf time.Time, c *risk.Constitution, scope stateio.BrokerScope, recoveryAllowed bool, valuation *rpc.ReconRuntimeValuation, optionsOpen bool) bool {
	if st == nil || equityBase <= 0 || math.IsNaN(equityBase) || math.IsInf(equityBase, 0) || asOf.IsZero() {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()

	now := st.now()
	if st.core != nil {
		// Preserve the existing live-only observation guard before selecting a
		// document. A paper observation cannot even create a live-like ladder.
		if !brokerScopeConcrete(scope) || scope.Mode != rpc.AccountModeLive {
			return false
		}
		if err := st.selectScopeLocked(scope); err != nil {
			return false
		}
	}
	if reason := st.observationScopeRejectionLocked(scope); reason != "" {
		st.journalScopeRejectionLocked(scope, equityBase, asOf, reason, c, now)
		return false
	}
	if asOf.After(now) || asOf.Before(st.state.LastEquityAsOf) {
		return false
	}
	force := false
	if st.state.GenesisAt.IsZero() {
		st.state.GenesisAt = now.UTC()
		force = true
	}
	if st.state.AccountID == "" {
		// The binding must hit disk immediately: until it persists, a
		// mis-pinned daemon sharing this state dir could adopt instead.
		st.state.AccountID = scope.Account
		st.state.AccountMode = scope.Mode
		st.state.Broker = scope.BrokerField()
		force = true
		st.appendPolicyJournalLocked(map[string]any{
			"version": 1, "at": now.UTC(), "kind": "capital_state_scoped",
			"account": scope.Account, "account_mode": scope.Mode,
			"policy_fingerprint": ConstitutionFingerprint(c),
		})
	}
	st.state.LastEquityBase = equityBase
	st.state.LastEquityAsOf = asOf
	if st.state.DailyEquity == nil {
		st.state.DailyEquity = make(map[string]float64)
	}
	dayKey := asOf.UTC().Format("2006-01-02")
	_, alreadyObservedToday := st.state.DailyEquity[dayKey]
	if !alreadyObservedToday {
		// The day's first reading triggers a reconciliation pass in the
		// caller; commit it at once so a restart cannot report it twice.
		force = true
	}
	st.state.DailyEquity[dayKey] = equityBase
	if valuation != nil && valuation.AsOf.Equal(asOf) && valuation.EquityBase == equityBase {
		if st.state.DailyValuation == nil {
			st.state.DailyValuation = map[string]rpc.ReconRuntimeValuation{}
		}
		// The latest complete sample is the day's evidence. An incomplete one
		// (a frame stamped after the read, near midnight) replaces only another
		// incomplete one; otherwise the day's statement could never compare.
		if previous, ok := st.state.DailyValuation[dayKey]; !ok || valuation.Reason == "" || previous.Reason != "" {
			st.state.DailyValuation[dayKey] = CloneReconValuation(*valuation)
		}
	}
	cutoff := now.UTC().Add(-riskCapitalDailySampleKeep)
	cutoff = time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, time.UTC)
	for day := range st.state.DailyEquity {
		parsed, err := time.Parse("2006-01-02", day)
		if err != nil || parsed.Before(cutoff) {
			delete(st.state.DailyEquity, day)
			delete(st.state.DailyValuation, day)
		}
	}

	flows, _, _ := st.effectiveFlowsLocked(c)
	if st.observeMandateWithSessionLocked(c, equityBase, pnl, asOf, flows, now, optionsOpen) {
		force = true
	}
	adjusted := equityBase - flows
	// Freeze peak ratcheting while US options are closed (23/5 mixed-mark
	// policy). Initial seeding still
	// succeeds so the 24/7 drawdown brake has a baseline on a brand-new store.
	if !st.state.Seeded || (optionsOpen && adjusted > st.state.AdjustedPeakBase) {
		// Every peak ratchet is journaled: the peak is monotonic runtime
		// state that a single bad equity observation (e.g. a reconnect-window
		// glitch) can poison, and an unexplained jump must be diagnosable
		// after the fact from the journal alone.
		st.appendPolicyJournalLocked(map[string]any{
			"version": 1, "at": now.UTC(), "kind": "adjusted_peak_advanced",
			"from_base": st.state.AdjustedPeakBase, "to_base": adjusted,
			"seed": !st.state.Seeded, "equity_base": equityBase, "equity_as_of": asOf.UTC(),
			"policy_fingerprint": ConstitutionFingerprint(c),
		})
		st.state.Seeded = true
		st.state.AdjustedPeakBase = adjusted
		st.state.PeakAsOf = asOf
		force = true
	}
	// The stored peak above is the brake's own; which peak the brake measures
	// from (brakePeakLocked) is journaled whenever it changes, with both
	// figures, so the block point never moves without a line saying so.
	if brakePeak, _, fromMandate := st.brakePeakLocked(c); fromMandate != st.state.BrakePeakFromMandate {
		entry := map[string]any{
			"version": 1, "at": now.UTC(), "kind": "brake_peak_source_changed",
			"source": "stored", "brake_peak_base": brakePeak, "stored_peak_base": st.state.AdjustedPeakBase,
			"equity_base": equityBase, "equity_as_of": asOf.UTC(),
			"policy_fingerprint": ConstitutionFingerprint(c),
		}
		if fromMandate {
			entry["source"] = "mandate"
		}
		if mark, _, ok := st.mandateBrakeMarkLocked(c); ok {
			entry["mandate_peak_base"] = mark
		}
		st.appendPolicyJournalLocked(entry)
		st.state.BrakePeakFromMandate = fromMandate
		force = true
	}

	obs := risk.CapitalObservation{EquityBase: equityBase, AsOf: asOf}
	runtime := st.runtimeLocked(c, now)
	// Recovery is a fresh evaluation against the same peak and flows. Keep
	// the persisted brake until usable evidence proves the breach has ended.
	if recoveryAllowed && c.ReleasesAutomatically() && c.Validate() == nil && st.state.BlockLatched && !asOf.Before(st.state.LatchedAt) {
		current := runtime
		current.BlockLatched, current.LatchProvisional = false, false
		recovery := risk.EvaluateCapital(c, current, &obs, now)
		if (recovery.Tier == risk.CapitalTierOK || recovery.Tier == risk.CapitalTierWarn) &&
			recovery.ConsumedPct != nil && !math.IsNaN(*recovery.ConsumedPct) && !math.IsInf(*recovery.ConsumedPct, 0) &&
			c.Drawdown.BlockConsumedPct != nil && *recovery.ConsumedPct < *c.Drawdown.BlockConsumedPct {
			st.appendPolicyJournalLocked(map[string]any{
				"version": 1, "at": now.UTC(), "kind": "drawdown_latch_recovered",
				"latched_at": st.state.LatchedAt, "episode_seq": st.state.LatchEpisodeSeq,
				"was_provisional": st.state.LatchProvisional, "latch_consumed_pct": st.state.LatchConsumedPct,
				"consumed_pct": recovery.ConsumedPct, "block_consumed_pct": c.Drawdown.BlockConsumedPct,
				"equity_as_of": asOf.UTC(), "adjusted_peak_base": runtime.AdjustedPeakBase,
				"policy_fingerprint": ConstitutionFingerprint(c),
			})
			st.state.BlockLatched, st.state.LatchProvisional = false, false
			st.state.LatchedAt = time.Time{}
			st.state.LatchConsumedPct, st.state.LatchEquityBase = 0, 0
			runtime.BlockLatched, runtime.LatchProvisional = false, false
			force = true
		}
	}
	v := risk.EvaluateCapital(c, runtime, &obs, now)
	if v.Tier == risk.CapitalTierBlock && !st.state.BlockLatched && v.ConsumedPct != nil {
		st.state.LatchEpisodeSeq++
		st.state.BlockLatched = true
		st.state.LatchedAt = now.UTC()
		st.state.LatchConsumedPct = *v.ConsumedPct
		// Engagement is provisional: the breach journals and alerts now,
		// and the statement window covering the latch day later dissolves
		// it (an external flow explains the drop) or promotes it to durable.
		st.state.LatchProvisional = true
		st.state.LatchEquityBase = equityBase
		force = true
		st.appendPolicyJournalLocked(map[string]any{
			"version": 1, "at": now.UTC(), "kind": "drawdown_block_latched",
			"consumed_pct": *v.ConsumedPct, "enforcement": constitutionEnforcement(c),
			"provisional":        true,
			"policy_fingerprint": ConstitutionFingerprint(c),
		})
	}
	if prev := st.state.LastTier; prev != v.Tier {
		st.appendPolicyJournalLocked(map[string]any{
			"version": 1, "at": now.UTC(), "kind": "capital_tier", "from": prev, "to": v.Tier,
			"policy_fingerprint": ConstitutionFingerprint(c),
		})
		st.state.LastTier = v.Tier
		force = true
	}
	st.persistLocked(force)
	return !alreadyObservedToday
}

// observationScopeRejectionLocked names why an equity observation may not
// touch this capital state, or returns "" when it may. Fail closed: an
// unidentified session is treated exactly like a wrong one.
func (st *Store) observationScopeRejectionLocked(scope stateio.BrokerScope) string {
	if !brokerScopeConcrete(scope) {
		return "scope_unresolved"
	}
	if scope.Mode != rpc.AccountModeLive {
		return "non_live_mode"
	}
	if st.state.AccountID != "" && !strings.EqualFold(st.state.AccountID, scope.Account) {
		return "account_mismatch"
	}
	return ""
}

// journalScopeRejectionLocked records a refused observation once per
// (reason, account) per process — loud enough to diagnose, quiet enough that
// a mis-pinned daemon polling every few seconds cannot flood the journal.
func (st *Store) journalScopeRejectionLocked(scope stateio.BrokerScope, equityBase float64, asOf time.Time, reason string, c *risk.Constitution, now time.Time) {
	key := reason + "\x00" + strings.ToUpper(scope.Account)
	if st.scopeRejectionsJournaled == nil {
		st.scopeRejectionsJournaled = make(map[string]bool)
	}
	if st.scopeRejectionsJournaled[key] {
		return
	}
	st.scopeRejectionsJournaled[key] = true
	st.appendPolicyJournalLocked(map[string]any{
		"version": 1, "at": now.UTC(), "kind": "equity_observation_rejected",
		"reason": reason, "observed_account": scope.Account, "observed_mode": scope.Mode,
		"bound_account": st.state.AccountID, "equity_base": equityBase, "equity_as_of": asOf.UTC(),
		"policy_fingerprint": ConstitutionFingerprint(c),
	})
	_ = st.persistLocked(true)
}

// CorrectPeak lowers a corrupted adjusted peak to an evidence-anchored value.
// Human-only (caller-verified); reason mandatory. It deliberately never
// touches the latch: the latch records a real engagement, and clearing it
// stays ResetDrawdown's job. Corrections may only lower the peak — higher
// peaks come exclusively from scoped observations.
func (st *Store) CorrectPeak(peakBase float64, peakAsOf time.Time, source, reason string, c *risk.Constitution) (float64, error) {
	return st.CorrectPeakForScope(peakBase, peakAsOf, source, reason, c, stateio.BrokerScope{})
}

// CorrectPeakForScope lowers the equity peak to an evidenced value and
// journals why; a higher peak only comes from an observation. It returns the
// previous peak and leaves the brake's latch alone.
func (st *Store) CorrectPeakForScope(peakBase float64, peakAsOf time.Time, source, reason string, c *risk.Constitution, scope stateio.BrokerScope) (float64, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return 0, fmt.Errorf("peak correction requires a reason")
	}
	if peakBase <= 0 {
		return 0, fmt.Errorf("peak correction requires a positive peak value")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return 0, err
		}
	}
	if !st.state.Seeded {
		return 0, fmt.Errorf("capital state is not seeded; there is no peak to correct")
	}
	from := st.state.AdjustedPeakBase
	if peakBase >= from {
		return 0, fmt.Errorf("peak correction must lower the peak (current %.2f, requested %.2f); higher peaks come from observations", from, peakBase)
	}
	now := st.now().UTC()
	st.state.AdjustedPeakBase = peakBase
	if !peakAsOf.IsZero() {
		st.state.PeakAsOf = peakAsOf
	} else {
		st.state.PeakAsOf = now
	}
	st.appendPolicyJournalLocked(map[string]any{
		"version": 1, "at": now, "kind": "adjusted_peak_corrected",
		"from_base": from, "to_base": peakBase, "source": source, "reason": reason,
		"peak_as_of": st.state.PeakAsOf, "latch_untouched": st.state.BlockLatched,
		"policy_fingerprint": ConstitutionFingerprint(c),
	})
	if err := st.persistLocked(true); err != nil {
		return 0, err
	}
	return from, nil
}

// ApplyCapitalEvent journals a declared capital fact and folds it into the
// derived aggregates. A deposit whose effective time precedes the recorded
// peak corrects the peak downward: the peak was observed with the deposit
// already in equity, and an inflated peak would overstate drawdown against
// money that was never earned (never-inflate discipline; the symmetric
// withdrawal case cannot inflate the peak, so no correction is needed).
func (st *Store) ApplyCapitalEvent(p rpc.CapitalEventParams, origin string, refs ...*CapitalReconRef) (CapitalEventV1, error) {
	return st.ApplyCapitalEventForPolicy(p, origin, nil, refs...)
}

// ApplyCapitalEventForPolicy is ApplyCapitalEventForPolicyScope without a
// scope. It works only on a store without daemon.db; with one attached it is
// refused.
func (st *Store) ApplyCapitalEventForPolicy(p rpc.CapitalEventParams, origin string, c *risk.Constitution, refs ...*CapitalReconRef) (CapitalEventV1, error) {
	return st.ApplyCapitalEventForPolicyScope(p, origin, c, stateio.BrokerScope{}, refs...)
}

// ApplyCapitalEventForPolicyScope validates, records and applies one declared
// capital event.
func (st *Store) ApplyCapitalEventForPolicyScope(p rpc.CapitalEventParams, origin string, c *risk.Constitution, scope stateio.BrokerScope, refs ...*CapitalReconRef) (CapitalEventV1, error) {
	typ := strings.ToLower(strings.TrimSpace(p.Type))
	switch typ {
	case "deposit", "withdrawal":
		if p.AmountBase <= 0 {
			return CapitalEventV1{}, fmt.Errorf("capital event amount_base must be positive")
		}
	case "reconcile":
	default:
		return CapitalEventV1{}, fmt.Errorf("capital event type %q is invalid; use deposit, withdrawal, or reconcile", p.Type)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return CapitalEventV1{}, err
		}
	}

	now := st.now().UTC()
	ev := CapitalEventV1{
		Version: 1, At: now, Type: typ, AmountBase: p.AmountBase,
		EffectiveAt: p.EffectiveAt, Note: strings.TrimSpace(p.Note), Origin: origin,
	}
	if ev.EffectiveAt.IsZero() {
		ev.EffectiveAt = now
	}
	if ev.Type == "reconcile" {
		ev.AmountBase = 0
		if len(refs) > 0 && refs[0] != nil {
			ev.ReportID = strings.TrimSpace(refs[0].ReportID)
			ev.CoverageTo = refs[0].CoverageTo
		}
	}
	if err := st.appendCapitalEvent(ev); err != nil {
		return CapitalEventV1{}, err
	}
	switch ev.Type {
	case "deposit":
		st.cumFlowsBase += ev.AmountBase
		st.declaredEvents = append(st.declaredEvents, ev)
		if (c == nil || !c.Semantics().StatementReconciliation) && st.state.Seeded && !st.state.PeakAsOf.IsZero() && !st.state.PeakAsOf.Before(ev.EffectiveAt) {
			st.state.AdjustedPeakBase -= ev.AmountBase
		}
	case "withdrawal":
		st.cumFlowsBase -= ev.AmountBase
		st.declaredEvents = append(st.declaredEvents, ev)
	case "reconcile":
		if ev.ReportID != "" {
			if st.reconciledReportIDs == nil {
				st.reconciledReportIDs = make(map[string]struct{})
			}
			st.reconciledReportIDs[ev.ReportID] = struct{}{}
		}
		if ev.At.After(st.lastReconciledAt) {
			st.lastReconciledAt = ev.At
			st.lastReconcileReportID = ev.ReportID
			st.lastReconcileSource = rpc.ReconcileSourceHuman
			if ev.Origin == riskCapitalAutoOrigin {
				st.lastReconcileSource = rpc.ReconcileSourceAutomatic
			}
		}
		if ev.Origin == riskCapitalAutoOrigin && ev.At.After(st.lastAutoExtendedAt) {
			st.lastAutoExtendedAt = ev.At
			st.lastAutoExtendReportID = ev.ReportID
		}
	}
	if err := st.persistLocked(true); err != nil {
		return CapitalEventV1{}, err
	}
	return ev, nil
}

// ApplyAutomaticReconcile appends daemon-owned evidence while holding the
// same serialization lock as human capital events. The report id is checked
// and recorded atomically, so concurrent startup/fetch evaluations cannot
// append the same pinned report twice.
func (st *Store) ApplyAutomaticReconcile(reportID string, coverageTo time.Time) (CapitalEventV1, bool, error) {
	return st.ApplyAutomaticReconcileForScope(reportID, coverageTo, stateio.BrokerScope{})
}

// ApplyAutomaticReconcileForScope is ApplyAutomaticReconcile for one account
// and mode. The bool is false when the report was already recorded.
func (st *Store) ApplyAutomaticReconcileForScope(reportID string, coverageTo time.Time, scope stateio.BrokerScope) (CapitalEventV1, bool, error) {
	reportID = strings.TrimSpace(reportID)
	if reportID == "" {
		return CapitalEventV1{}, false, fmt.Errorf("automatic reconcile requires a report id")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return CapitalEventV1{}, false, err
		}
	}
	if _, exists := st.reconciledReportIDs[reportID]; exists {
		return CapitalEventV1{}, false, nil
	}
	now := st.now().UTC()
	ev := CapitalEventV1{
		Version: 1, At: now, Type: "reconcile", Origin: riskCapitalAutoOrigin,
		ReportID: reportID, CoverageTo: coverageTo,
	}
	if err := st.appendCapitalEvent(ev); err != nil {
		return CapitalEventV1{}, false, err
	}
	if st.reconciledReportIDs == nil {
		st.reconciledReportIDs = make(map[string]struct{})
	}
	st.reconciledReportIDs[reportID] = struct{}{}
	st.lastReconciledAt = ev.At
	st.lastReconcileReportID = reportID
	st.lastReconcileSource = rpc.ReconcileSourceAutomatic
	st.lastAutoExtendedAt = ev.At
	st.lastAutoExtendReportID = reportID
	if err := st.persistLocked(true); err != nil {
		return CapitalEventV1{}, false, err
	}
	return ev, true, nil
}

// StatementCapitalSnapshot is what broker statements say about the account's
// capital.
type StatementCapitalSnapshot struct {
	Scope      stateio.BrokerScope
	FlowsBase  float64
	CoverageTo time.Time
	Flows      []ReconFlow
	// EquityDayTotals maps calendar days ("2006-01-02") to the broker
	// statement's official end-of-day equity in base currency, already
	// filtered to this reconciliation scope. The legacy-latch replay uses
	// the latch day's row as its engagement-equity reconstruction.
	EquityDayTotals     map[string]float64
	NudgeConfirmedFlows NudgeConfirmedFlowSnapshot
}

// IncorporateStatementSnapshotForScope installs one fully healthy
// reconstruction: statement-authoritative flows and coverage, the one-time R4
// peak corrections keyed by broker value dates, and — once coverage reaches
// the latch day — the provisional-latch decision.
func (st *Store) IncorporateStatementSnapshotForScope(snap StatementCapitalSnapshot, c *risk.Constitution) error {
	st.mu.Lock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(snap.Scope); err != nil {
			st.mu.Unlock()
			return err
		}
	}
	incorporated := make(map[string]struct{}, len(st.state.IncorporatedStatementLineIDs))
	for _, id := range st.state.IncorporatedStatementLineIDs {
		incorporated[id] = struct{}{}
	}
	applied := make(map[string]struct{}, len(st.state.AppliedStatementPeakCorrectionIDs))
	for _, id := range st.state.AppliedStatementPeakCorrectionIDs {
		applied[id] = struct{}{}
	}
	activation := !st.state.StatementAuthorityActive
	for _, flow := range snap.Flows {
		if _, seen := incorporated[flow.ID]; seen {
			continue
		}
		incorporated[flow.ID] = struct{}{}
		st.state.IncorporatedStatementLineIDs = append(st.state.IncorporatedStatementLineIDs, flow.ID)
		if activation || flow.AmountBase <= 0 || !st.state.Seeded || st.state.PeakAsOf.IsZero() || UTCDateAfter(flow.ValueDate, st.state.PeakAsOf) {
			continue
		}
		if _, corrected := applied[flow.ID]; corrected {
			continue
		}
		st.state.AdjustedPeakBase -= flow.AmountBase
		applied[flow.ID] = struct{}{}
		st.state.AppliedStatementPeakCorrectionIDs = append(st.state.AppliedStatementPeakCorrectionIDs, flow.ID)
	}
	st.state.StatementAuthorityActive = true
	st.state.StatementFlowsBase = snap.FlowsBase
	st.state.StatementCoverageTo = snap.CoverageTo
	st.resolveProvisionalLatchLocked(snap, c)
	st.resolveLegacyLatchLocked(snap, c)
	persistErr := st.persistLocked(true)
	persisted := persistErr == nil
	st.mu.Unlock()
	// The nudge store has its own lock and persistence boundary. Observe only
	// after capital state is installed so neither store is held while writing
	// the other, and never let advisory nudge persistence alter capital truth.
	if persisted && st.observeConfirmedFlows != nil {
		st.observeConfirmedFlows(snap.NudgeConfirmedFlows)
	}
	if !persisted {
		return persistErr
	}
	return nil
}

// resolveProvisionalLatchLocked decides a provisional latch once statement
// coverage includes the latch day. The engagement equity is replayed against
// statement-true flows value-dated through that day: a drop those flows
// explain dissolves the latch automatically; anything else — trading loss,
// missing policy numbers, incomplete engagement evidence — promotes it to
// confirmed. This historical replay freezes engagement equity; independently,
// With drawdown.release = automatic, Observe releases either stage when
// verified current drawdown recovers.
func (st *Store) resolveProvisionalLatchLocked(snap StatementCapitalSnapshot, c *risk.Constitution) {
	if !st.state.BlockLatched || !st.state.LatchProvisional || st.state.LatchedAt.IsZero() {
		return
	}
	if snap.CoverageTo.IsZero() || UTCDateBefore(snap.CoverageTo, st.state.LatchedAt) {
		return // the statement window cannot see the latch day yet
	}
	now := st.now().UTC()
	entry := map[string]any{
		"version": 1, "at": now, "latched_at": st.state.LatchedAt,
		"latch_consumed_pct": st.state.LatchConsumedPct, "coverage_to": snap.CoverageTo,
		"policy_fingerprint": ConstitutionFingerprint(c),
	}
	dissolve := false
	if c != nil && c.Capital.DeclaredRiskCapital != nil && c.Drawdown.BlockConsumedPct != nil && st.state.LatchEquityBase > 0 {
		flows := 0.0
		lineIDs := []string{}
		for _, flow := range snap.Flows {
			if !UTCDateAfter(flow.ValueDate, st.state.LatchedAt) {
				flows += flow.AmountBase
				lineIDs = append(lineIDs, flow.ID)
			}
		}
		peak, _, _ := st.brakePeakLocked(c)
		dd := max(peak-(st.state.LatchEquityBase-flows), 0)
		pct := dd / *c.Capital.DeclaredRiskCapital * 100
		entry["statement_flows_to_latch_base"] = flows
		entry["statement_consumed_pct"] = pct
		// The decision's evidence: which broker statement lines were replayed.
		entry["statement_line_ids"] = lineIDs
		dissolve = pct < *c.Drawdown.BlockConsumedPct
	} else {
		entry["reason"] = "policy numbers or engagement evidence incomplete; brake retained pending verified recovery"
	}
	if dissolve {
		entry["kind"] = "drawdown_latch_dissolved"
		st.state.BlockLatched = false
		st.state.LatchedAt = time.Time{}
		st.state.LatchProvisional = false
		st.state.LatchConsumedPct = 0
		st.state.LatchEquityBase = 0
	} else {
		entry["kind"] = "drawdown_latch_promoted"
		st.state.LatchProvisional = false
	}
	st.appendPolicyJournalLocked(entry)
}

// resolveLegacyLatchLocked decides a latch engaged before the two-stage
// feature existed. Such a latch carries no provisional marker and no frozen
// engagement equity, so it reads as durable — but durable is meant to be
// the OUTCOME of a statement replay that failed to explain the drop, and a
// pre-feature latch never received that replay. The broker statement's own
// end-of-day equity for the latch day reconstructs the engagement equity
// (it already reflects that day's flows, exactly as the frozen value would
// have), and the replay is otherwise identical to the provisional path:
// flows through the latch day that explain the drop below the block line
// dissolve the latch with the full evidence journaled. Anything less than
// complete evidence — no statement equity row for the exact latch day,
// missing policy numbers, coverage short of the latch day — leaves the
// latch untouched, where the human reset path still applies. A prior-day
// equity row is deliberately NOT a substitute: it predates the drop, so it
// would understate the replayed drawdown and dissolve unsafely. A
// statement-proven withdrawal must release the brake without a human
// attestation.
func (st *Store) resolveLegacyLatchLocked(snap StatementCapitalSnapshot, c *risk.Constitution) {
	if !st.state.BlockLatched || st.state.LatchProvisional || st.state.LatchedAt.IsZero() || st.state.LatchEquityBase > 0 {
		return
	}
	if snap.CoverageTo.IsZero() || UTCDateBefore(snap.CoverageTo, st.state.LatchedAt) {
		return
	}
	if c == nil || c.Capital.DeclaredRiskCapital == nil || c.Drawdown.BlockConsumedPct == nil {
		return
	}
	day := st.state.LatchedAt.UTC().Format("2006-01-02")
	equity, ok := snap.EquityDayTotals[day]
	if !ok || equity <= 0 {
		return
	}
	flows := 0.0
	lineIDs := []string{}
	for _, flow := range snap.Flows {
		if !UTCDateAfter(flow.ValueDate, st.state.LatchedAt) {
			flows += flow.AmountBase
			lineIDs = append(lineIDs, flow.ID)
		}
	}
	peak, _, _ := st.brakePeakLocked(c)
	dd := max(peak-(equity-flows), 0)
	pct := dd / *c.Capital.DeclaredRiskCapital * 100
	if pct >= *c.Drawdown.BlockConsumedPct {
		return // not explained: the latch stays durable, human path unchanged
	}
	st.appendPolicyJournalLocked(map[string]any{
		"version": 1, "at": st.now().UTC(), "kind": "drawdown_latch_backfill_dissolved",
		"latched_at": st.state.LatchedAt, "latch_consumed_pct": st.state.LatchConsumedPct,
		"coverage_to": snap.CoverageTo, "statement_equity_day": day,
		"statement_equity_base":         equity,
		"statement_flows_to_latch_base": flows, "statement_consumed_pct": pct,
		"statement_line_ids": lineIDs,
		"policy_fingerprint": ConstitutionFingerprint(c),
	})
	st.state.BlockLatched = false
	st.state.LatchedAt = time.Time{}
	st.state.LatchConsumedPct = 0
	st.state.LatchEquityBase = 0
}

// ActivateStatementAuthorityWithoutStatements is the ForScope form without a
// scope. With daemon.db attached it does nothing, and the error is dropped.
func (st *Store) ActivateStatementAuthorityWithoutStatements() {
	_ = st.ActivateStatementAuthorityWithoutStatementsForScope(stateio.BrokerScope{})
}

// ActivateStatementAuthorityWithoutStatementsForScope makes statements the
// authority for capital flows before the first one has arrived.
func (st *Store) ActivateStatementAuthorityWithoutStatementsForScope(scope stateio.BrokerScope) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return err
		}
	}
	if st.state.StatementAuthorityActive {
		return nil
	}
	st.state.StatementAuthorityActive = true
	return st.persistLocked(true)
}

// GrantOverride records a one-shot, expiring exception against one named
// control. The caller has already verified a human origin; this layer
// enforces the policy's lifetime cap and journals the grant.
func (st *Store) GrantOverride(p rpc.OverrideParams, c *risk.Constitution) (rpc.OverrideRecord, error) {
	return st.GrantOverrideForScope(p, c, stateio.BrokerScope{})
}

// GrantOverrideForScope is GrantOverride for one account and mode.
func (st *Store) GrantOverrideForScope(p rpc.OverrideParams, c *risk.Constitution, scope stateio.BrokerScope) (rpc.OverrideRecord, error) {
	rec, _, err := st.grantOverride(p, c, scope, ConsoleOverrideGrant{})
	return rec, err
}

// ConsoleOverrideGrant is the provenance of an override the owner granted on
// the device from Desk's console: the terms Canary prepared, the Desk action
// and the credential whose signature Canary verified. Zero for a grant from
// a terminal.
type ConsoleOverrideGrant struct {
	TermsID, DeskActionID, Verified string
}

// GrantConsoleOverrideForScope records an override the owner confirmed on
// the device from Desk's console. The caller has verified the device
// signature over the terms g names. Terms grant once: a retry of the same
// terms answers with the override they granted (replay true) and grants no
// second one.
func (st *Store) GrantConsoleOverrideForScope(p rpc.OverrideParams, c *risk.Constitution, scope stateio.BrokerScope, g ConsoleOverrideGrant) (rpc.OverrideRecord, bool, error) {
	if g.TermsID == "" || g.Verified == "" {
		return rpc.OverrideRecord{}, false, fmt.Errorf("a console override needs the terms and the verified device")
	}
	return st.grantOverride(p, c, scope, g)
}

// ConsoleOverrideByTerms finds the override prepared terms granted, if any.
func (st *Store) ConsoleOverrideByTerms(scope stateio.BrokerScope, termsID string) (rpc.OverrideRecord, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return rpc.OverrideRecord{}, false
		}
	}
	return st.overrideByTermsLocked(termsID)
}

func (st *Store) overrideByTermsLocked(termsID string) (rpc.OverrideRecord, bool) {
	for _, o := range st.state.Overrides {
		if termsID != "" && o.TermsID == termsID {
			return o, true
		}
	}
	return rpc.OverrideRecord{}, false
}

// ValidateOverride checks one override against the constitution: a control
// that takes a one-shot override, a reason, and hours within
// override.max_duration_hours. It returns the trimmed control and reason.
func ValidateOverride(p rpc.OverrideParams, c *risk.Constitution) (string, string, error) {
	control := strings.TrimSpace(p.Control)
	reason := strings.TrimSpace(p.Reason)
	if control == "" || reason == "" {
		return "", "", fmt.Errorf("override needs both control and reason")
	}
	if p.Hours <= 0 {
		return "", "", fmt.Errorf("override hours must be positive")
	}
	if c == nil || c.Override.MaxDurationHours == nil {
		return "", "", fmt.Errorf("override.max_duration_hours is unapproved; overrides are unavailable until the policy declares the cap")
	}
	if p.Hours > *c.Override.MaxDurationHours {
		return "", "", fmt.Errorf("override hours %d exceed override.max_duration_hours %d", p.Hours, *c.Override.MaxDurationHours)
	}
	known := false
	for _, l := range risk.ConstitutionLimits(c) {
		if l.Key == control {
			known = true
			break
		}
	}
	if !known {
		return "", "", fmt.Errorf("override control %q is not a constitution key; safety invariants have no keys and cannot be overridden", control)
	}
	// Of the order limits only the floor takes a one-shot override, which
	// lifts it to the ceiling until it expires: the ceiling, the option cap
	// and the short and sell-to-open permissions change only by a revision.
	if strings.HasPrefix(control, risk.OrderLimitsTable+".") && control != risk.OrderLimitFloorOverrideControl {
		return "", "", fmt.Errorf("override control %q cannot be overridden; of the order limits only %s takes a one-shot override (it lifts the floor to max_order_ceiling_base); change the others with a policy revision", control, risk.OrderLimitFloorOverrideControl)
	}
	// Of the mandate keys only the volatility target takes a one-shot
	// override: it lifts the volatility budget's additions gate and the
	// premium limits on option buys for the owner's own orders until it
	// expires. What still bounds risk meanwhile: the drawdown brake and the
	// mandate's no-room hold at the 30% maximum loss, the owner sleeve's
	// drawdown stop, every order cap, the device confirmation of every
	// order, and this override's
	// expiry under override.max_duration_hours. The maximum loss, the tax
	// reserve, the start and the gap numbers change only by a revision.
	if strings.HasPrefix(control, "mandate.") && control != risk.MandateAdditionsOverrideControl {
		return "", "", fmt.Errorf("override control %q cannot be overridden; of the mandate keys only %s takes a one-shot override (it lifts the volatility budget's additions gate and the premium limits for your orders; the maximum loss, the owner sleeve's stop and the order caps still bind); change the others with a policy revision", control, risk.MandateAdditionsOverrideControl)
	}
	return control, reason, nil
}

func (st *Store) grantOverride(p rpc.OverrideParams, c *risk.Constitution, scope stateio.BrokerScope, g ConsoleOverrideGrant) (rpc.OverrideRecord, bool, error) {
	control, reason, err := ValidateOverride(p, c)
	if err != nil {
		return rpc.OverrideRecord{}, false, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return rpc.OverrideRecord{}, false, err
		}
	}
	if o, ok := st.overrideByTermsLocked(g.TermsID); ok {
		return o, true, nil
	}
	now := st.now().UTC()
	st.overrideSeq++
	rec := rpc.OverrideRecord{
		ID:                fmt.Sprintf("ov-%s-%d", now.Format("20060102-150405"), st.overrideSeq),
		Control:           control,
		Reason:            reason,
		GrantedAt:         now,
		ExpiresAt:         now.Add(time.Duration(p.Hours) * time.Hour),
		PolicyFingerprint: ConstitutionFingerprint(c),
		Active:            true,
	}
	entry := map[string]any{
		"version": 1, "at": now, "kind": "override_granted", "id": rec.ID,
		"control": rec.Control, "reason": rec.Reason, "expires_at": rec.ExpiresAt,
		"policy_fingerprint": rec.PolicyFingerprint,
	}
	if g.TermsID != "" {
		rec.GrantedFrom, rec.Verified, rec.TermsID = rpc.OverrideGrantedFromConsole, g.Verified, g.TermsID
		entry["granted_from"], entry["verified"], entry["terms_id"], entry["desk_action_id"] = rec.GrantedFrom, rec.Verified, rec.TermsID, g.DeskActionID
	}
	st.state.Overrides = append(st.state.Overrides, rec)
	st.appendPolicyJournalLocked(entry)
	if err := st.persistLocked(true); err != nil {
		return rpc.OverrideRecord{}, false, err
	}
	return rec, false, nil
}

// ResetDrawdown clears the latch and re-bases the adjusted peak to the
// current equity reading. Human-only (caller-verified); reason mandatory.
func (st *Store) ResetDrawdown(reason string, c *risk.Constitution) error {
	return st.ResetDrawdownForScope(reason, c, stateio.BrokerScope{})
}

// ResetDrawdownForScope is ResetDrawdown for one account and mode.
func (st *Store) ResetDrawdownForScope(reason string, c *risk.Constitution, scope stateio.BrokerScope) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return fmt.Errorf("drawdown reset requires a reason")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return err
		}
	}
	now := st.now().UTC()
	wasLatched := st.state.BlockLatched
	wasProvisional := st.state.LatchProvisional
	st.state.BlockLatched = false
	st.state.LatchedAt = time.Time{}
	st.state.LatchConsumedPct = 0
	st.state.LatchProvisional = false
	st.state.LatchEquityBase = 0
	if st.state.LastEquityBase > 0 {
		flows, _, _ := st.effectiveFlowsLocked(c)
		st.state.AdjustedPeakBase = st.state.LastEquityBase - flows
		st.state.PeakAsOf = st.state.LastEquityAsOf
		st.state.Seeded = true
	}
	st.appendPolicyJournalLocked(map[string]any{
		"version": 1, "at": now, "kind": "drawdown_reset", "reason": reason,
		"was_latched": wasLatched, "was_provisional": wasProvisional,
		"policy_fingerprint": ConstitutionFingerprint(c),
	})
	return st.persistLocked(true)
}

// Report evaluates the current state under the active constitution for the
// snapshot surface. obs may be nil (no fresh reading): the persisted last
// equity serves with its own timestamp so staleness is honest. scope is the
// caller's connected broker identity, the same one Observe takes: a session
// whose account or mode differs from the document's adopted binding is served
// Tier unknown with the binding disclosed, never a drawdown computed from one
// account's equity against another account's peak (audit A1).
func (st *Store) Report(c *risk.Constitution, obs *risk.CapitalObservation, scope stateio.BrokerScope) rpc.CapitalStateReport {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if !brokerScopeConcrete(scope) {
			return st.unavailableScopeReportLocked(c, "capital state requires one selected broker account")
		}
		if err := st.selectScopeLocked(scope); err != nil {
			return st.unavailableScopeReportLocked(c, riskCapitalPublicScopeReason(err))
		}
	}
	return st.reportLocked(c, obs, scope)
}

func riskCapitalPublicScopeReason(err error) string {
	switch {
	case errors.Is(err, errRiskCapitalScopeUnresolved):
		return "capital state requires one selected broker account"
	case errors.Is(err, errLegacyRiskCapitalScopeUnresolved):
		return "older capital safety state has no account identity; account-scoped capital state is unavailable until it is recovered"
	default:
		return "capital state is unavailable for the selected account"
	}
}

func (st *Store) unavailableScopeReportLocked(c *risk.Constitution, reason string) rpc.CapitalStateReport {
	rep := rpc.CapitalStateReport{
		Tier: risk.CapitalTierUnknown, Enforcement: constitutionEnforcement(c),
		BoundAccount: st.state.AccountID, BlockLatched: st.state.BlockLatched,
		LatchedAt: st.state.LatchedAt, LatchProvisional: st.state.LatchProvisional,
		LatchConsumedPct: latchConsumedPct(st.state),
		Reasons:          []string{reason},
	}
	if c != nil {
		rep.BaseCurrency = c.Capital.BaseCurrency
	}
	return rep
}

// NudgeSnapshot is the capital state the governance reminders are evaluated
// on.
type NudgeSnapshot struct {
	Report     rpc.CapitalStateReport
	LatchOpen  bool
	Episode    string
	OccurredAt time.Time
}

// NudgeSnapshot captures the policy-derived capital report and latch episode
// from one state generation. Snapshot composition cannot pair an old capital
// magnitude with a reset or rearmed latch.
func (st *Store) NudgeSnapshot(c *risk.Constitution, obs *risk.CapitalObservation) NudgeSnapshot {
	return st.NudgeSnapshotForScope(c, obs, stateio.BrokerScope{})
}

// NudgeSnapshotForScope returns the reminder inputs for one account and mode.
func (st *Store) NudgeSnapshotForScope(c *risk.Constitution, obs *risk.CapitalObservation, scope stateio.BrokerScope) NudgeSnapshot {
	if st == nil {
		return NudgeSnapshot{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return NudgeSnapshot{Report: st.unavailableScopeReportLocked(c, riskCapitalPublicScopeReason(err))}
		}
	}
	if st.nudgeCaptureHook != nil {
		st.nudgeCaptureHook()
	}
	// The nudge path passes no fresh observation, so the report pairs the
	// document's own persisted equity with its own peak — self-consistent for
	// the bound account regardless of the current session. An empty scope is
	// therefore correct here, not an oversight.
	report := st.reportLocked(c, obs, stateio.BrokerScope{})
	open, episode, occurredAt := st.nudgeLatchLocked()
	return NudgeSnapshot{Report: report, LatchOpen: open, Episode: episode, OccurredAt: occurredAt}
}

func (st *Store) reportLocked(c *risk.Constitution, obs *risk.CapitalObservation, scope stateio.BrokerScope) rpc.CapitalStateReport {
	now := st.now()

	if reason := st.reportScopeMismatchLocked(scope); reason != "" {
		// No drawdown across accounts: computing this document's peak against
		// a mismatched session's equity fabricates a tier in either direction
		// (a smaller sibling equity manufactures a block, a larger one
		// collapses it to ok). The document facts stay visible and attributed
		// — a latched block must not vanish from view behind a repin — but
		// the computed magnitudes do not cross the binding.
		rep := rpc.CapitalStateReport{
			Tier:             risk.CapitalTierUnknown,
			Enforcement:      constitutionEnforcement(c),
			BoundAccount:     st.state.AccountID,
			BlockLatched:     st.state.BlockLatched,
			LatchedAt:        st.state.LatchedAt,
			LatchProvisional: st.state.LatchProvisional,
			LatchConsumedPct: latchConsumedPct(st.state),
			Reasons:          []string{reason},
		}
		if c != nil {
			rep.BaseCurrency = c.Capital.BaseCurrency
		}
		return rep
	}
	// A fresh observation with no resolvable session identity cannot be
	// attributed to the bound account; the persisted last equity below is
	// self-consistent with the document and serves instead, staleness honest.
	if obs != nil && st.state.AccountID != "" && !brokerScopeConcrete(scope) {
		obs = nil
	}
	// An undated figure (the cached account fallback after a failed read) is
	// no observation; the persisted, dated equity serves instead.
	if obs != nil && obs.AsOf.IsZero() {
		obs = nil
	}

	if obs == nil && st.state.LastEquityBase > 0 {
		obs = &risk.CapitalObservation{EquityBase: st.state.LastEquityBase, AsOf: st.state.LastEquityAsOf}
	}
	_, statementFlows, flowSource := st.effectiveFlowsLocked(c)
	v := risk.EvaluateCapital(c, st.runtimeLocked(c, now), obs, now)

	rep := rpc.CapitalStateReport{
		Tier:                     v.Tier,
		Enforcement:              constitutionEnforcement(c),
		BoundAccount:             st.state.AccountID,
		EquityStale:              v.EquityStale,
		EffectiveRiskCapitalBase: v.EffectiveRiskCapitalBase,
		DrawdownBase:             v.DrawdownBase,
		ConsumedPct:              v.ConsumedPct,
		BlockLatched:             st.state.BlockLatched,
		LatchedAt:                st.state.LatchedAt,
		LatchProvisional:         st.state.LatchProvisional,
		LatchConsumedPct:         latchConsumedPct(st.state),
		LastReconciledAt:         st.lastReconciledAt,
		LastReconcileReportID:    st.lastReconcileReportID,
		LastReconcileSource:      st.lastReconcileSource,
		ReconcileStale:           v.ReconcileStale,
		Reasons:                  v.Reasons,
	}
	declared := st.cumFlowsBase
	rep.DeclaredCumFlowsBase = &declared
	rep.FlowSource = flowSource
	if c != nil && c.Semantics().StatementReconciliation {
		rep.StatementCumFlowsBase = &statementFlows
	}
	if c != nil {
		rep.BaseCurrency = c.Capital.BaseCurrency
		if v.Tier != risk.CapitalTierUnapproved && len(c.UnapprovedKeys()) == 0 {
			if c.Drawdown.WarnConsumedPct != nil {
				w := *c.Drawdown.WarnConsumedPct
				rep.WarnPct = &w
			}
			if c.Drawdown.BlockConsumedPct != nil {
				b := *c.Drawdown.BlockConsumedPct
				rep.BlockPct = &b
			}
			if v.ConsumedPct != nil && !math.IsNaN(*v.ConsumedPct) && !math.IsInf(*v.ConsumedPct, 0) {
				if rep.WarnPct != nil {
					remWarn := math.Round((*rep.WarnPct-*v.ConsumedPct)*100) / 100
					rep.RemainingToWarnPct = &remWarn
				}
				if rep.BlockPct != nil {
					remBlock := math.Round((*rep.BlockPct-*v.ConsumedPct)*100) / 100
					rep.RemainingToBlockPct = &remBlock
					if c.Capital.DeclaredRiskCapital != nil {
						remBase := math.Round((*c.Capital.DeclaredRiskCapital*(*rep.BlockPct-*v.ConsumedPct)/100)*100) / 100
						rep.RemainingToBlockBase = &remBase
					}
				}
			}
		}
	}
	if obs != nil {
		rep.EquityBase = &obs.EquityBase
		rep.EquityAsOf = obs.AsOf
	}
	if st.state.Seeded {
		// The peak the drawdown above was measured from (brakePeakLocked).
		peak, peakAsOf, _ := st.brakePeakLocked(c)
		// Preserve the existing wire field's declared-ledger meaning. The
		// evaluator receives effectiveFlows; the additive dual-compute fields
		// disclose both inputs and FlowSource identifies the selected one.
		flows := declared
		rep.AdjustedPeakBase = &peak
		rep.PeakAsOf = peakAsOf
		rep.CumExternalFlowsBase = &flows
	}
	return rep
}

// reportScopeMismatchLocked names why the calling session may not read this
// capital document as its own, or "" when it may. Unlike observation
// rejection, an unresolved scope serves: with no session identity the report
// pairs the bound account's persisted equity with its own peak, which is
// self-consistent. The hazard this guards is a resolved session handing a
// different account's fresh equity to this document's peak (audit A1).
func (st *Store) reportScopeMismatchLocked(scope stateio.BrokerScope) string {
	if st.state.AccountID == "" || !brokerScopeConcrete(scope) {
		return ""
	}
	if !strings.EqualFold(st.state.AccountID, scope.Account) {
		return "the capital ladder is bound to another account; its drawdown is not computed against this session's equity"
	}
	if st.state.AccountMode != "" && !strings.EqualFold(st.state.AccountMode, scope.Mode) {
		return "the capital ladder is bound to another account mode; its drawdown is not computed against this session's equity"
	}
	return ""
}

// latchConsumedPct discloses the consumed share recorded at latch engagement,
// so a later data glitch inflating the live consumed percentage cannot
// retroactively misrepresent why the latch fired.
func latchConsumedPct(state StateFileV1) *float64 {
	if !state.BlockLatched || state.LatchConsumedPct == 0 {
		return nil
	}
	pct := state.LatchConsumedPct
	return &pct
}

// ActiveOverrides prunes expired overrides and returns the full record list
// (active first ordering is the caller's concern; expiry is journaled once).
func (st *Store) ActiveOverrides() []rpc.OverrideRecord {
	return st.ActiveOverridesForScope(stateio.BrokerScope{})
}

// ActiveOverridesForScope marks overdue overrides inactive, journals that, and
// returns every recorded override; check Active before relying on one.
func (st *Store) ActiveOverridesForScope(scope stateio.BrokerScope) []rpc.OverrideRecord {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return nil
		}
	}
	now := st.now()
	changed := false
	for i := range st.state.Overrides {
		o := &st.state.Overrides[i]
		if o.Active && now.After(o.ExpiresAt) {
			o.Active = false
			changed = true
			st.appendPolicyJournalLocked(map[string]any{
				"version": 1, "at": now.UTC(), "kind": "override_expired", "id": o.ID, "control": o.Control,
			})
		}
	}
	if changed {
		st.persistLocked(true)
	}
	out := make([]rpc.OverrideRecord, len(st.state.Overrides))
	copy(out, st.state.Overrides)
	return out
}

// OverridesSnapshot returns the persisted override rows without expiring or
// journaling them. Read-only compositions use this instead of ActiveOverrides,
// whose expiry maintenance is intentionally write-bearing.
func (st *Store) OverridesSnapshot() []rpc.OverrideRecord {
	return st.OverridesSnapshotForScope(stateio.BrokerScope{})
}

// OverridesSnapshotForScope returns every recorded override without expiring
// any.
func (st *Store) OverridesSnapshotForScope(scope stateio.BrokerScope) []rpc.OverrideRecord {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return nil
		}
	}
	out := make([]rpc.OverrideRecord, len(st.state.Overrides))
	copy(out, st.state.Overrides)
	return out
}

// UnreconciledClock returns the evaluator's exact deadline projection without
// mutating runtime state.
func (st *Store) UnreconciledClock(c *risk.Constitution, now time.Time) risk.UnreconciledClock {
	return st.UnreconciledClockForScope(c, now, stateio.BrokerScope{})
}

// UnreconciledClockForScope reports how long capital has gone without a
// reconciliation.
func (st *Store) UnreconciledClockForScope(c *risk.Constitution, now time.Time, scope stateio.BrokerScope) risk.UnreconciledClock {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return risk.UnreconciledClock{}
		}
	}
	var maxDays *int
	if c != nil {
		maxDays = c.Capital.MaxUnreconciledDays
	}
	rt := st.runtimeLocked(c, now)
	return risk.EvaluateUnreconciledClock(maxDays, rt.LastReconciledAt, rt.UnreconciledOverrideUntil, now)
}

// NudgeLatch returns only an opaque episode identity plus the authoritative
// open/occurred facts. It never exposes capital values or changes latch state.
func (st *Store) NudgeLatch() (open bool, episode string, occurredAt time.Time) {
	return st.NudgeLatchForScope(stateio.BrokerScope{})
}

// NudgeLatchForScope is NudgeLatch for one account and mode.
func (st *Store) NudgeLatchForScope(scope stateio.BrokerScope) (open bool, episode string, occurredAt time.Time) {
	if st == nil {
		return false, "", time.Time{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return false, "", time.Time{}
		}
	}
	return st.nudgeLatchLocked()
}

func (st *Store) nudgeLatchLocked() (open bool, episode string, occurredAt time.Time) {
	if !st.state.BlockLatched || st.state.LatchedAt.IsZero() {
		return false, "", time.Time{}
	}
	sequence := st.state.LatchEpisodeSeq
	if sequence == 0 {
		sequence = 1
	}
	return true, stateio.OpaqueIdentity("drawdown-latch", st.state.LatchedAt.UTC().Format(time.RFC3339Nano), fmt.Sprintf("%d", sequence)), st.state.LatchedAt
}

// BrakeEpisodeForScope reports how many times the drawdown brake has engaged
// and whether it is engaged now. The count only grows, so a mandate confirmed
// at a lower count predates the latest engagement.
func (st *Store) BrakeEpisodeForScope(scope stateio.BrokerScope) (episode uint64, engaged bool, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return 0, false, err
		}
	}
	return st.state.LatchEpisodeSeq, st.state.BlockLatched, nil
}

// LastEquity returns the persisted last equity observation for the recon
// equity-divergence check; zero when never observed.
func (st *Store) LastEquity() (float64, time.Time) {
	return st.LastEquityForScope(stateio.BrokerScope{})
}

// LastEquityForScope is LastEquity for one account and mode.
func (st *Store) LastEquityForScope(scope stateio.BrokerScope) (float64, time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return 0, time.Time{}
		}
	}
	return st.state.LastEquityBase, st.state.LastEquityAsOf
}

// DailySample returns the runtime equity sample for one UTC day key.
func (st *Store) DailySample(day string) (float64, bool) {
	return st.DailySampleForScope(day, stateio.BrokerScope{})
}

// DailySampleForScope is DailySample for one account and mode.
func (st *Store) DailySampleForScope(day string, scope stateio.BrokerScope) (float64, bool) {
	if st == nil {
		return 0, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return 0, false
		}
	}
	equity, ok := st.state.DailyEquity[day]
	return equity, ok
}

// CapitalReplayContext is the read-only snapshot the backtest replay and
// the statement reconciliation (recon_engine.go) consume.
type CapitalReplayContext struct {
	GenesisAt        time.Time
	Seeded           bool
	AdjustedPeakBase float64
	PeakAsOf         time.Time
	LatchedAt        time.Time
	CumFlowsBase     float64
	DailyEquity      map[string]float64                   // copy
	DailyValuation   map[string]rpc.ReconRuntimeValuation // deep copy
}

// ReplayContext returns an isolated copy of the runtime facts used by the
// capital-ladder backtest.
func (st *Store) ReplayContext() CapitalReplayContext {
	ctx, _ := st.ReplayContextForScope(stateio.BrokerScope{})
	return ctx
}

// ReplayContextForScope is ReplayContext for one account and mode.
func (st *Store) ReplayContextForScope(scope stateio.BrokerScope) (CapitalReplayContext, error) {
	if st == nil {
		return CapitalReplayContext{}, fmt.Errorf("risk capital store is unavailable")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return CapitalReplayContext{}, err
		}
	}
	ctx := CapitalReplayContext{
		GenesisAt:        st.state.GenesisAt,
		Seeded:           st.state.Seeded,
		AdjustedPeakBase: st.state.AdjustedPeakBase,
		PeakAsOf:         st.state.PeakAsOf,
		LatchedAt:        st.state.LatchedAt,
		CumFlowsBase:     st.cumFlowsBase,
	}
	if len(st.state.DailyEquity) > 0 {
		ctx.DailyEquity = make(map[string]float64, len(st.state.DailyEquity))
		maps.Copy(ctx.DailyEquity, st.state.DailyEquity)
	}
	ctx.DailyValuation = make(map[string]rpc.ReconRuntimeValuation, len(st.state.DailyValuation))
	for day, sample := range st.state.DailyValuation {
		ctx.DailyValuation[day] = CloneReconValuation(sample)
	}
	return ctx, nil
}

// CapitalFlowEventsContext is CapitalFlowEventsContextForScope without a
// scope. It works only on a store without daemon.db; with one attached it is
// refused.
func (st *Store) CapitalFlowEventsContext(ctx context.Context, checkpoint func(string) error) ([]CapitalEventV1, error) {
	return st.CapitalFlowEventsContextForScope(ctx, checkpoint, stateio.BrokerScope{})
}

// CapitalFlowEventsContextForScope returns the declared deposits and
// withdrawals of one account and mode.
func (st *Store) CapitalFlowEventsContextForScope(ctx context.Context, checkpoint func(string) error, scope stateio.BrokerScope) ([]CapitalEventV1, error) {
	if checkpoint != nil {
		if err := checkpoint("capital_events_start"); err != nil {
			return nil, err
		}
	} else if err := ctx.Err(); err != nil {
		return nil, err
	}
	if st == nil {
		return nil, fmt.Errorf("risk capital store is unavailable")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return nil, err
		}
	}
	out := make([]CapitalEventV1, 0, len(st.capitalEvents))
	if st.core == nil {
		// Explicit legacy unit/import helper; a started daemon is core-bound.
		out = append(out, replayCapitalEvents().declaredEvents...)
		return out, nil
	}
	for _, event := range st.capitalEvents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if event.Type == "deposit" || event.Type == "withdrawal" {
			out = append(out, event)
		}
	}
	return out, nil
}

// GovernanceEventPayloads passes no scope, so it always returns an error; use
// GovernanceEventPayloadsForScope.
func (st *Store) GovernanceEventPayloads(ctx context.Context) ([][]byte, error) {
	return st.GovernanceEventPayloadsForScope(ctx, stateio.BrokerScope{})
}

// GovernanceEventPayloadsForScope returns copies of the raw governance journal
// entries, oldest first.
func (st *Store) GovernanceEventPayloadsForScope(ctx context.Context, scope stateio.BrokerScope) ([][]byte, error) {
	if st == nil || st.core == nil {
		return nil, fmt.Errorf("risk governance SQLite authority is unavailable")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if err := st.selectScopeLocked(scope); err != nil {
		return nil, err
	}
	events, err := LoadCoreEventsForScope(ctx, st.core, st.scopeKey, stateio.CoreEventRiskPolicy)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0, len(events))
	for _, event := range events {
		out = append(out, append([]byte(nil), event.PayloadJSON...))
	}
	return out, nil
}

// LastAutoExtend is LastAutoExtendForScope without a scope. With daemon.db
// attached it returns zero values.
func (st *Store) LastAutoExtend() (string, time.Time) {
	return st.LastAutoExtendForScope(stateio.BrokerScope{})
}

// LastAutoExtendForScope returns the last report that reconciled
// automatically, and when.
func (st *Store) LastAutoExtendForScope(scope stateio.BrokerScope) (string, time.Time) {
	if st == nil {
		return "", time.Time{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return "", time.Time{}
		}
	}
	return st.lastAutoExtendReportID, st.lastAutoExtendedAt
}

// EnsureLoaded reads the persisted state if nothing has yet.
func (st *Store) EnsureLoaded() {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
}

// ConstitutionFingerprint identifies the policy c, or is empty without one.
func ConstitutionFingerprint(c *risk.Constitution) string {
	if c == nil {
		return ""
	}
	return c.FingerprintKey()
}

func constitutionEnforcement(c *risk.Constitution) string {
	if c == nil {
		return risk.EnforcementShadow
	}
	return c.EffectiveBlockEnforcement()
}

func appendCapitalEvent(ev CapitalEventV1) error {
	path, err := stateio.DefaultTradingStatePath(CapitalEventsJournal)
	if err != nil {
		return err
	}
	if err := stateio.EnsurePrivateStateDir(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(ev)
}

// AppendRiskPolicyJournal is the legacy file-backed test/import seam. Runtime
// governance events use the Store method and daemon.db. The payload
// always carries the policy fingerprint so replay can prove which exact policy
// produced a transition. Best-effort: journaling never fails the caller.
func AppendRiskPolicyJournal(entry map[string]any) {
	path, err := stateio.DefaultTradingStatePath(RiskPolicyJournal)
	if err != nil {
		return
	}
	if err := stateio.EnsurePrivateStateDir(path); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_ = json.NewEncoder(f).Encode(entry)
}

// RecordGovernanceEvent is RecordGovernanceEventForScope without a scope. It
// works only on a store without daemon.db; with one attached it is refused.
func (st *Store) RecordGovernanceEvent(entry map[string]any) error {
	return st.RecordGovernanceEventForScope(entry, stateio.BrokerScope{})
}

// RecordGovernanceEventForScope journals one governance act and persists it
// before returning.
func (st *Store) RecordGovernanceEventForScope(entry map[string]any, scope stateio.BrokerScope) error {
	if st == nil {
		return fmt.Errorf("risk capital persistence is unavailable")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return err
		}
	}
	st.appendPolicyJournalLocked(entry)
	return st.persistLocked(true)
}

// RecordDeskGovernanceEvent keeps accountless policy-manager lifecycle facts
// in the daemon scope. Account-derived tiers, dismissals, overrides, and
// capital events use RecordGovernanceEventForScope instead.
func (st *Store) RecordDeskGovernanceEvent(entry map[string]any) error {
	if st == nil {
		return fmt.Errorf("risk capital persistence is unavailable")
	}
	if st.core == nil {
		AppendRiskPolicyJournal(entry)
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	at := st.now().UTC()
	if value, ok := entry["at"].(time.Time); ok && !value.IsZero() {
		at = value.UTC()
	}
	kind := strings.TrimSpace(fmt.Sprint(entry["kind"]))
	if kind == "" {
		kind = "governance_event"
	}
	key, err := stateio.CoreStoreEventKey(context.Background(), st.core, stateio.CoreEventRiskPolicy, at, raw, 0)
	if err != nil {
		return err
	}
	projection := corestore.RiskPolicyEventProjection{
		Kind: kind, PolicyID: strings.TrimSpace(fmt.Sprint(entry["policy_id"])),
		PolicyFingerprint: strings.TrimSpace(fmt.Sprint(entry["policy_fingerprint"])),
	}
	if version, ok := integerAny(entry["policy_version"]); ok {
		projection.PolicyVersion = &version
	}
	_, err = st.core.AppendEvents(context.Background(), []corestore.EventInput{{
		ScopeKey: stateio.DaemonStateScope, EventKey: key, Type: stateio.CoreEventRiskPolicy,
		Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon,
		OccurredAt: at, PayloadJSON: raw,
		Projection: corestore.EventProjection{RiskPolicyEvent: &projection},
	}})
	return err
}

func (st *Store) warn(format string, args ...any) {
	if st.warnf != nil {
		st.warnf(format, args...)
	}
}

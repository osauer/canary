// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"context"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/mandate"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

const (
	daemonStateScope      = stateio.DaemonStateScope
	stateKindRiskCapital  = stateio.StateKindRiskCapital
	coreEventCapital      = stateio.CoreEventCapital
	coreEventRiskPolicy   = stateio.CoreEventRiskPolicy
	coreEventActionRecord = stateio.CoreEventActionRecord
	coreEventOriginDaemon = stateio.CoreEventOriginDaemon
)

type brokerStateScope = stateio.BrokerScope

func brokerScopeAccountConcrete(account string) bool {
	return stateio.BrokerScopeAccountConcrete(account)
}

func brokerScopeConcrete(scope brokerStateScope) bool {
	return scope.Concrete()
}

func sameBrokerScope(a, b brokerStateScope) bool {
	return a.Same(b)
}

func recordScope(kind, account, mode string) brokerStateScope {
	return stateio.RecordScope(kind, account, mode)
}

func defaultTradingStatePath(filename string) (string, error) {
	return stateio.DefaultTradingStatePath(filename)
}

func ensurePrivateStateDir(path string) error {
	return stateio.EnsurePrivateStateDir(path)
}

func writePrivateStateAtomic(path string, data []byte) error {
	return stateio.WritePrivateStateAtomic(path, data)
}

func opaqueIdentity(domain string, values ...string) string {
	return stateio.OpaqueIdentity(domain, values...)
}

func coreEventKey(prefix string, at time.Time, payload []byte, ordinal int) string {
	return stateio.CoreEventKey(prefix, at, payload, ordinal)
}

func coreStoreEventKey(ctx context.Context, core *corestore.Store, prefix string, at time.Time, payload []byte, offset int) (string, error) {
	return stateio.CoreStoreEventKey(ctx, core, prefix, at, payload, offset)
}

func cloneFloat64Ptr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	return new(*v)
}

func cloneReconValuation(v rpc.ReconRuntimeValuation) rpc.ReconRuntimeValuation {
	v.Currencies = maps.Clone(v.Currencies)
	v.Positions = slices.Clone(v.Positions)
	return v
}

func policyCheckDeref(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

func utcDateBefore(a, b time.Time) bool {
	a = a.UTC()
	b = b.UTC()
	ad := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC)
	bd := time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
	return ad.Before(bd)
}

func utcDateAfter(a, b time.Time) bool {
	return utcDateBefore(b, a)
}

func mandateSleeveName(sleeve string) string {
	switch sleeve {
	case mandate.SleeveOwner:
		return "your sleeve"
	case mandate.SleeveCore:
		return "the core's sleeve"
	case mandate.SleeveOverlay:
		return "the overlay's sleeve"
	}
	return "the " + sleeve + " sleeve"
}

func policyCheckNumber(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	digits, frac, _ := strings.Cut(strconv.FormatFloat(math.Abs(v), 'f', 2, 64), ".")
	frac = strings.TrimRight(frac, "0")
	var b strings.Builder
	if v < 0 && (digits != "0" || frac != "") {
		b.WriteByte('-')
	}
	for i, r := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if frac != "" {
		b.WriteString("." + frac)
	}
	return b.String()
}

func mandateMoney(v float64, ccy string) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "unmeasurable"
	}
	num := policyCheckNumber(math.Round(v))
	if ccy == "" {
		return num
	}
	return num + " " + ccy
}

// ReconFlow is one statement-side capital flow candidate after merge.
type ReconFlow struct {
	ID         string
	Type       string
	Desc       string
	ValueDate  time.Time
	AmountBase float64
}

type reconFlow = ReconFlow

// NudgeConfirmedFlowSnapshot carries confirmed flow coverage from statement incorporation
// to the governance nudge store.
type NudgeConfirmedFlowSnapshot struct {
	PolicyVersion     int // provenance only
	ProcessReminders  bool
	PolicyIdentity    string
	ReportStatus      string
	ReportIdentity    string
	StatementAsOf     time.Time
	StatementsHealthy bool
	ConfirmedRows     []string
}

type nudgeConfirmedFlowSnapshot = NudgeConfirmedFlowSnapshot

// Exported constants.
const (
	StateFile            = riskCapitalStateFile
	CapitalEventsJournal = capitalEventsJournalFile
	RiskPolicyJournal    = riskPolicyJournalFile
	StateVer             = riskCapitalStateVer
	SQLiteDocVer         = riskCapitalSQLiteDocVer
	PersistEvery         = riskCapitalPersistEvery
)

// Exported types.
type (
	Store                    = riskCapitalStore
	StateFileV1              = riskCapitalStateFileV1
	SQLiteDocument           = riskCapitalSQLiteDocument
	CapitalEventV1           = capitalEventV1
	CapitalReconRef          = capitalReconRef
	CapitalReplayContext     = capitalReplayContext
	StatementCapitalSnapshot = statementCapitalSnapshot
	NudgeSnapshot            = riskCapitalNudgeSnapshot
	ConsoleOverrideGrant     = consoleOverrideGrant
	MandateCapitalStateV1    = mandateCapitalStateV1
	MandateFlowBase          = mandateFlowBase
	MandateFlowSuspect       = mandateFlowSuspect
	MandatePnLReading        = mandatePnLReading
	MandateRealised          = mandateRealised
)

// NewStore constructs a risk capital store with optional clock and warning logger.
func NewStore(now func() time.Time, warnf func(format string, args ...any)) *Store {
	return &riskCapitalStore{now: now, warnf: warnf}
}

// Promoted Store methods for daemon integration and tests.
func (st *riskCapitalStore) HasCore() bool {
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.core != nil
}

func (st *riskCapitalStore) BindCore(ctx context.Context, core *corestore.Store) error {
	return st.bindCore(ctx, core)
}

func (st *riskCapitalStore) SetNow(now func() time.Time) {
	st.mu.Lock()
	st.now = now
	st.mu.Unlock()
}

func (st *riskCapitalStore) SetObserveConfirmedFlows(fn func(NudgeConfirmedFlowSnapshot)) {
	st.mu.Lock()
	st.observeConfirmedFlows = fn
	st.mu.Unlock()
}

func (st *riskCapitalStore) ConsoleOverrideByTerms(scope brokerStateScope, termsID string) (rpc.OverrideRecord, bool) {
	return st.consoleOverrideByTerms(scope, termsID)
}

func (st *riskCapitalStore) ObserveWithValuation(
	equity float64,
	pnl MandatePnLReading,
	at time.Time,
	c *risk.Constitution,
	scope brokerStateScope,
	recoveryAllowed bool,
	valuation *rpc.ReconRuntimeValuation,
) {
	st.observeWithValuation(equity, pnl, at, c, scope, recoveryAllowed, valuation)
}

func (st *riskCapitalStore) ObserveWithValuationAndSession(
	equity float64,
	pnl MandatePnLReading,
	at time.Time,
	c *risk.Constitution,
	scope brokerStateScope,
	recoveryAllowed bool,
	valuation *rpc.ReconRuntimeValuation,
	sessionOpen bool,
) bool {
	return st.observeWithValuationAndSession(equity, pnl, at, c, scope, recoveryAllowed, valuation, sessionOpen)
}

func (st *riskCapitalStore) AppendRiskPolicyJournal(entry map[string]any) {
	st.appendRiskPolicyJournal(entry)
}

// RetainReconValuation retains each evaluated report's full evidence before it
// can extend a clock.
func (st *riskCapitalStore) RetainReconValuation(rep *rpc.ReconResult, scope brokerStateScope) error {
	if rep == nil || rep.ReportID == "" || rep.Equity == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return err
		}
	}
	if st.state.LastValuationReportID == rep.ReportID {
		return nil
	}
	st.appendRiskPolicyJournal(map[string]any{"version": 1, "kind": "recon_valuation_evaluated", "at": st.now().UTC(), "report_id": rep.ReportID, "equity": rep.Equity})
	st.state.LastValuationReportID = rep.ReportID
	return st.persistLocked(true)
}

func (st *riskCapitalStore) SetGenesisForTest(genesis time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.state.GenesisAt = genesis
	st.state.Seeded = true
}

func (st *riskCapitalStore) MarshalStateForTest() ([]byte, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return json.Marshal(st.state)
}

func (st *riskCapitalStore) OwnerSleeveForTest() *mandateOwnerSleeveStateV1 {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.state.OwnerSleeve
}

func (st *riskCapitalStore) LockForTest()   { st.mu.Lock() }
func (st *riskCapitalStore) UnlockForTest() { st.mu.Unlock() }

func (st *riskCapitalStore) StateForTest() *StateFileV1 { return &st.state }

func (st *riskCapitalStore) CoreStoreForTest() *corestore.Store { return st.core }
func (st *riskCapitalStore) ScopeKeyForTest() string            { return st.scopeKey }

func (st *riskCapitalStore) ObserveMandateLockedForTest(c *risk.Constitution, equityBase float64, pnl MandatePnLReading, asOf time.Time, flows float64, now time.Time) bool {
	return st.observeMandateLocked(c, equityBase, pnl, asOf, flows, now)
}

func LoadCoreEventsForScope(ctx context.Context, core *corestore.Store, scopeKey, eventType string) ([]corestore.EventRecord, error) {
	return loadCoreEventsForScope(ctx, core, scopeKey, eventType)
}

// Exported free functions.
func AppendRiskPolicyJournal(entry map[string]any) {
	appendRiskPolicyJournal(entry)
}

func ConstitutionFingerprint(c *risk.Constitution) string {
	return constitutionFingerprint(c)
}

func ValidateOverride(p rpc.OverrideParams, c *risk.Constitution) (string, string, error) {
	return validateOverride(p, c)
}

func ScopeKey(scope brokerStateScope) (string, error) {
	return riskCapitalScopeKey(scope)
}

func MandateOwnerStopHolds(v *mandate.Verdict, sleeve, ccy string) string {
	return mandateOwnerStopHolds(v, sleeve, ccy)
}

func MandateOwnerStopReleaseClause(s *mandate.SleeveStop) string {
	return mandateOwnerStopReleaseClause(s)
}

func MandateOwnerStopSentence(s *mandate.SleeveStop, ccy string) string {
	return mandateOwnerStopSentence(s, ccy)
}

func MandatePolicyNumbers(c *risk.Constitution) mandate.Policy {
	return mandatePolicyNumbers(c)
}

func MandatePositionsKey(raw []*ibkrlib.RawPosition) string {
	return mandatePositionsKey(raw)
}

func MandateQuantities(raw []*ibkrlib.RawPosition) map[int]float64 {
	return mandateQuantities(raw)
}

func MandateQuantitiesKey(qty map[int]float64) string {
	return mandateQuantitiesKey(qty)
}

func MandateSessionDate(at time.Time) string {
	return mandateSessionDate(at)
}

func MandateStopOver(v mandate.Verdict) bool {
	return mandateStopOver(v)
}

func MandateRealisedFrom(daily map[string]float64, reserve float64) MandateRealised {
	return mandateRealisedFrom(daily, reserve)
}

func MandateTradesExplain(base MandateFlowBase, pnl MandatePnLReading, asOf time.Time, flows, threshold float64) (float64, int, bool) {
	return mandateTradesExplain(base, pnl, asOf, flows, threshold)
}

func MandateOwnerUse(v *mandate.Verdict) float64 {
	return mandateOwnerUse(v)
}

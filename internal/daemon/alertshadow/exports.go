// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/broker"
	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/earnings"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

const daemonStateScope = "daemon"

// BrokerScopeInput names a broker account and trading mode before validation.
type BrokerScopeInput struct {
	Kind    broker.Kind
	Account string
	Mode    string
}

func (s BrokerScopeInput) brokerField() string {
	if s.Kind.Normalized() == broker.KindIBKR {
		return ""
	}
	return s.Kind.String()
}

func (s BrokerScopeInput) keyAccount() string {
	if field := s.brokerField(); field != "" {
		return field + ":" + s.Account
	}
	return s.Account
}

type brokerStateScope = BrokerScopeInput

func brokerScopeConcrete(scope brokerStateScope) bool {
	account := strings.TrimSpace(scope.Account)
	if account == "" || strings.EqualFold(account, "All") || strings.ContainsAny(account, ", \t") {
		return false
	}
	switch scope.Mode {
	case rpc.AccountModePaper, rpc.AccountModeLive:
		return true
	default:
		return false
	}
}

// AutomaticNotice names one waiting pre-authorised submission record for the
// alert producer. It carries no symbol, quantity, or order data.
type AutomaticNotice struct {
	Key           string
	Revision      string
	Episode       string
	ClockStart    time.Time
	ClockQuantity int
	Bucket        string
	SubmitAt      time.Time
	Latched       bool
	Deferred      bool
	Hold          string
}

type automaticNoticeKey = AutomaticNotice

const (
	AutomaticNoticeHoldHandOrder  = "hand_order"
	AutomaticNoticeHoldUnverified = "unverified"
	AutomaticNoticeHoldMandate    = "mandate_verdict"

	automaticNoticeHoldHandOrder  = AutomaticNoticeHoldHandOrder
	automaticNoticeHoldUnverified = AutomaticNoticeHoldUnverified
	automaticNoticeHoldMandate    = AutomaticNoticeHoldMandate
)

const (
	preAuthorisedBucketTrailingStop      = "trailing_stop"
	preAuthorisedBucketOptionLossExit    = "option_loss_exit"
	preAuthorisedBucketOptionProfitTrail = "option_profit_trail"
	preAuthorisedBucketBudgetReduction   = "budget_reduction"
	preAuthorisedBucketMandateReduction  = "mandate_reduction"
	preAuthorisedBucketCashSweep         = "cash_sweep"
)

// OrderIntegrityInput is the pure value slice of an order-integrity evaluation
// passed from the daemon into the alert composer.
type OrderIntegrityInput struct {
	AsOf         time.Time
	Status       string
	StatusArm    string
	EvidenceAsOf time.Time
	Scope        BrokerScopeInput
	Orders       []rpc.OrderView
}

type orderIntegrityEvaluation = OrderIntegrityInput

const (
	OrderIntegrityHealthCurrent     = "current"
	OrderIntegrityHealthStale       = "stale"
	OrderIntegrityHealthUnavailable = "unavailable"

	orderIntegrityHealthCurrent     = OrderIntegrityHealthCurrent
	orderIntegrityHealthStale       = OrderIntegrityHealthStale
	orderIntegrityHealthUnavailable = OrderIntegrityHealthUnavailable
)

func orderViewKey(view rpc.OrderView) string {
	scope := strings.TrimSpace(view.Endpoint) + "\x1f" +
		strconv.Itoa(view.ClientID) + "\x1f" +
		strings.ToUpper(strings.TrimSpace(view.Account)) + "\x1f" +
		strings.ToLower(strings.TrimSpace(view.Mode))
	if view.OrderRef != "" {
		return scope + "|ref:" + view.OrderRef
	}
	if view.ReservedOrderID != 0 {
		return scope + "|order:" + strconv.Itoa(view.ReservedOrderID)
	}
	if view.PermID != 0 {
		return scope + "|perm:" + strconv.Itoa(view.PermID)
	}
	return ""
}

func opaqueIdentity(domain string, values ...string) string {
	h := sha256.New()
	h.Write([]byte(strings.TrimSpace(domain)))
	for _, value := range values {
		h.Write([]byte{0})
		h.Write([]byte(strings.TrimSpace(value)))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func nonIssuerEarningsSecurityType(secType string) (string, bool) {
	return earnings.NonIssuerSecurityType(secType)
}

func validRulebookBrokerEarningsAuthority(info rpc.EarningsInfo, asOf time.Time) bool {
	return earnings.ValidBrokerEarningsAuthority(info, asOf)
}

func validRulebookTerminalEarningsAuthority(info rpc.EarningsInfo, asOf time.Time) bool {
	return earnings.ValidTerminalEarningsAuthority(info, asOf)
}

// Exported constants for daemon integration.
const (
	EpisodeRegistryStateKind            = alertEpisodeRegistryStateKind
	EpisodeIdlePersistInterval          = alertEpisodeIdlePersistInterval
	HotPollRefreshInterval              = alertShadowHotPollRefreshInterval
	ProtectionOrderSnapshotMaxAge       = protectionOrderSnapshotMaxAge
	ProtectionOrderUniverseJournaledAPI = protectionOrderUniverseJournaledAPI
	GatewayConnecting                   = alertShadowGatewayConnecting
	GatewayFailed                       = alertShadowGatewayFailed
	GatewayReady                        = alertShadowGatewayReady
	DispositionDuplicate                = alertShadowDispositionDuplicate
	StatusPartial                       = alertShadowStatusPartial
	ReasonEvidenceFingerprintInvalid    = alertShadowReasonEvidenceFingerprintInvalid
)

// RulebookHealthRelevance exposes the rulebook dependency map for tests.
var RulebookHealthRelevance = alertShadowRulebookHealthRelevance

// Exported types for daemon integration.
type (
	EpisodeRegistry    = alertEpisodeRegistry
	EpisodeEvaluation  = alertEpisodeEvaluation
	EpisodeObservation = alertEpisodeObservation
	Composer           = alertShadowComposer
	BrokerScope        = alertShadowBrokerScope
	GatewayPhase       = alertShadowGatewayPhase
	ProtectionInput    = alertShadowProtectionInput
	DataHealthInput    = alertShadowDataHealthInput
	DataHealthFact     = alertShadowDataHealthFact
	NudgeInput         = alertShadowNudgeInput
	SourceBatch        = alertShadowSourceBatch
)

func NewEpisodeRegistry(ctx context.Context, core *corestore.Store) (*EpisodeRegistry, error) {
	return newAlertEpisodeRegistry(ctx, core)
}

func NewComposer(registry *EpisodeRegistry) *Composer {
	return newAlertShadowComposer(registry)
}

func NewBrokerScope(scope BrokerScopeInput) (BrokerScope, error) {
	return newAlertShadowBrokerScope(scope)
}

func ValidRegistryFingerprint(value string) bool {
	return validAlertRegistryFingerprint(value)
}

func AutomaticEpisodeKey(scope BrokerScope, notice AutomaticNotice) (string, error) {
	return alertShadowAutomaticEpisodeKey(scope, notice)
}

func ProtectionAutomaticPresentationCode(notice AutomaticNotice) rpc.AlertPresentationCode {
	return alertProtectionAutomaticPresentationCode(notice)
}

func DataHealthInputFingerprint(input DataHealthInput) (string, error) {
	return alertShadowDataHealthInputFingerprint(input)
}

func ExpectedSourceSlice() []rpc.AlertSource {
	return alertShadowExpectedSourceSlice()
}

func UnavailableSourceCoverage(expected []rpc.AlertSource) []rpc.AlertSourceCoverage {
	return unavailableAlertSourceCoverage(expected)
}

func DataHealthPresentationCode(root string) rpc.AlertPresentationCode {
	return alertDataHealthPresentationCode(root)
}

func DataHealthFacts(input DataHealthInput) ([]DataHealthFact, string, bool, bool) {
	return alertShadowDataHealthFacts(input)
}

func MapProtection(input ProtectionInput, observedAt time.Time) SourceBatch {
	return alertShadowMapProtection(input, observedAt)
}

func MapRulebook(scope BrokerScope, res rpc.RulesResult, observedAt time.Time) SourceBatch {
	return alertShadowMapRulebook(scope, res, observedAt)
}

func CanonicalRulebookRow(id string) (int, bool) {
	return alertShadowCanonicalRulebookRow(id)
}

func RegimeEvidence(result rpc.RegimeSnapshotResult, observedAt time.Time) (valid, covered bool, health rpc.AlertEvidenceHealth, reason string, evidenceAsOf time.Time, lifecycle rpc.LifecycleState) {
	return alertShadowRegimeEvidence(result, observedAt)
}

func RegimePageRank(lifecycle rpc.LifecycleState) int {
	return alertShadowRegimePageRank(lifecycle)
}

func RulebookSafeNotEvaluated(row risk.RuleRow, res rpc.RulesResult) bool {
	return alertShadowRulebookSafeNotEvaluated(row, res)
}

func (c *alertShadowComposer) SetWarnLog(warnf func(format string, args ...any)) {
	c.warnf = warnf
}

func (c *alertShadowComposer) SetNowForTest(now func() time.Time) {
	c.now = now
}

func (s alertShadowBrokerScope) Authority() string {
	return s.authority
}

// BrokerScopeForTest builds a BrokerScope directly from account and mode strings for tests.
func BrokerScopeForTest(account, mode string) BrokerScope {
	return alertShadowBrokerScope{account: account, mode: mode}
}

// RulebookModeTestResult builds a passing canonical RulesResult fixture for tests.
func RulebookModeTestResult(now time.Time) rpc.RulesResult {
	result := rpc.RulesResult{
		Enabled: true,
		Status:  "ok",
		AsOf:    now,
		PolicyFingerprint: &rpc.Fingerprint{
			Version: rpc.RulebookPolicyFingerprintVersion,
			Key:     "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
	}
	for _, source := range alertShadowCanonicalRulebookHealth {
		result.InputHealth = append(result.InputHealth, rpc.SourceHealth{Source: source, Status: rpc.SourceStatusOK, AsOf: now})
	}
	for _, canonical := range alertShadowCanonicalRulebookRows {
		result.Rules = append(result.Rules, risk.RuleRow{
			ID: canonical.ID, Number: canonical.Number, Mode: risk.RuleModeAlert, Status: risk.RuleStatusPass,
		})
	}
	return result
}

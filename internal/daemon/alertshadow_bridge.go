// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/alertshadow"
	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

const (
	alertEpisodeRegistryStateKind               = alertshadow.EpisodeRegistryStateKind
	alertEpisodeIdlePersistInterval             = alertshadow.EpisodeIdlePersistInterval
	alertShadowHotPollRefreshInterval           = alertshadow.HotPollRefreshInterval
	protectionOrderSnapshotMaxAge               = alertshadow.ProtectionOrderSnapshotMaxAge
	protectionOrderUniverseJournaledAPI         = alertshadow.ProtectionOrderUniverseJournaledAPI
	alertShadowGatewayConnecting                = alertshadow.GatewayConnecting
	alertShadowGatewayFailed                    = alertshadow.GatewayFailed
	alertShadowGatewayReady                     = alertshadow.GatewayReady
	alertShadowDispositionDuplicate             = alertshadow.DispositionDuplicate
	alertShadowStatusPartial                    = alertshadow.StatusPartial
	alertShadowReasonEvidenceFingerprintInvalid = alertshadow.ReasonEvidenceFingerprintInvalid
)

var alertShadowRulebookHealthRelevance = alertshadow.RulebookHealthRelevance

type (
	alertEpisodeRegistry       = alertshadow.EpisodeRegistry
	alertEpisodeEvaluation     = alertshadow.EpisodeEvaluation
	alertEpisodeObservation    = alertshadow.EpisodeObservation
	alertShadowComposer        = alertshadow.Composer
	alertShadowBrokerScope     = alertshadow.BrokerScope
	alertShadowGatewayPhase    = alertshadow.GatewayPhase
	alertShadowProtectionInput = alertshadow.ProtectionInput
	alertShadowDataHealthInput = alertshadow.DataHealthInput
	alertShadowNudgeInput      = alertshadow.NudgeInput
	alertShadowSourceBatch     = alertshadow.SourceBatch
	automaticNoticeKey         = alertshadow.AutomaticNotice
)

func newAlertEpisodeRegistry(ctx context.Context, core *corestore.Store) (*alertEpisodeRegistry, error) {
	return alertshadow.NewEpisodeRegistry(ctx, core)
}

func newAlertShadowComposer(registry *alertEpisodeRegistry) *alertShadowComposer {
	return alertshadow.NewComposer(registry)
}

func newAlertShadowBrokerScope(scope brokerStateScope) (alertShadowBrokerScope, error) {
	return alertshadow.NewBrokerScope(alertshadow.BrokerScopeInput{
		Kind:    scope.Kind,
		Account: scope.Account,
		Mode:    scope.Mode,
	})
}

func validAlertRegistryFingerprint(value string) bool {
	return alertshadow.ValidRegistryFingerprint(value)
}

func alertShadowAutomaticEpisodeKey(scope alertShadowBrokerScope, notice automaticNoticeKey) (string, error) {
	return alertshadow.AutomaticEpisodeKey(scope, notice)
}

func alertProtectionAutomaticPresentationCode(notice automaticNoticeKey) rpc.AlertPresentationCode {
	return alertshadow.ProtectionAutomaticPresentationCode(notice)
}

func alertShadowDataHealthInputFingerprint(input alertShadowDataHealthInput) (string, error) {
	return alertshadow.DataHealthInputFingerprint(input)
}

func alertShadowExpectedSourceSlice() []rpc.AlertSource {
	return alertshadow.ExpectedSourceSlice()
}

func unavailableAlertSourceCoverage(expected []rpc.AlertSource) []rpc.AlertSourceCoverage {
	return alertshadow.UnavailableSourceCoverage(expected)
}

func alertDataHealthPresentationCode(root string) rpc.AlertPresentationCode {
	return alertshadow.DataHealthPresentationCode(root)
}

func alertShadowDataHealthFacts(input alertShadowDataHealthInput) ([]alertshadow.DataHealthFact, string, bool, bool) {
	return alertshadow.DataHealthFacts(input)
}

func alertShadowMapProtection(input alertShadowProtectionInput, observedAt time.Time) alertShadowSourceBatch {
	return alertshadow.MapProtection(input, observedAt)
}

func alertShadowMapRulebook(scope alertShadowBrokerScope, res rpc.RulesResult, observedAt time.Time) alertShadowSourceBatch {
	return alertshadow.MapRulebook(scope, res, observedAt)
}

func alertShadowCanonicalRulebookRow(id string) (int, bool) {
	return alertshadow.CanonicalRulebookRow(id)
}

func alertShadowRegimeEvidence(result rpc.RegimeSnapshotResult, observedAt time.Time) (valid, covered bool, health rpc.AlertEvidenceHealth, reason string, evidenceAsOf time.Time, lifecycle rpc.LifecycleState) {
	return alertshadow.RegimeEvidence(result, observedAt)
}

func alertShadowRegimePageRank(lifecycle rpc.LifecycleState) int {
	return alertshadow.RegimePageRank(lifecycle)
}

func alertShadowRulebookSafeNotEvaluated(row risk.RuleRow, res rpc.RulesResult) bool {
	return alertshadow.RulebookSafeNotEvaluated(row, res)
}

func rulebookModeTestResult(now time.Time) rpc.RulesResult {
	return alertshadow.RulebookModeTestResult(now)
}

func alertShadowBrokerScopeForTest(account, mode string) alertShadowBrokerScope {
	return alertshadow.BrokerScopeForTest(account, mode)
}

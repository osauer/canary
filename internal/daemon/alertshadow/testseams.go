// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"time"

	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

// Seams for tests in other packages. Production code never calls them.

func (c *Composer) SetNowForTest(now func() time.Time) {
	c.now = now
}

// BrokerScopeForTest builds a BrokerScope directly from account and mode strings for tests.
func BrokerScopeForTest(account, mode string) BrokerScope {
	return BrokerScope{account: account, mode: mode}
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

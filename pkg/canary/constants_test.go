// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/pkg/canary"
	"github.com/osauer/canary/v4/pkg/canaryrpc"
)

// Every exported constant states its value: the package documentation shows
// a constant's declaration as written, so one declared as another package's
// constant reads without a value.
func TestExportedConstantsStateTheirValues(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, id := range vs.Names {
					if !id.IsExported() || i >= len(vs.Values) {
						continue
					}
					if _, literal := vs.Values[i].(*ast.BasicLit); !literal {
						t.Errorf("%s: %s is not declared with its literal value", name, id.Name)
					}
				}
			}
		}
	}
}

// The literal values stay equal to the wire contract they mirror.
func TestExportedConstantsMatchTheWireContract(t *testing.T) {
	for _, c := range []struct{ name, got, want string }{
		{"CodeUnknownMethod", canary.CodeUnknownMethod, rpc.CodeUnknownMethod},
		{"CodeBadRequest", canary.CodeBadRequest, rpc.CodeBadRequest},
		{"CodeGatewayUnavailable", canary.CodeGatewayUnavailable, rpc.CodeGatewayUnavailable},
		{"CodeSymbolInactive", canary.CodeSymbolInactive, rpc.CodeSymbolInactive},
		{"CodeTimeout", canary.CodeTimeout, rpc.CodeTimeout},
		{"CodeTradingDisabled", canary.CodeTradingDisabled, rpc.CodeTradingDisabled},
		{"CodeInternal", canary.CodeInternal, rpc.CodeInternal},
		{"CodeRegimeUnavailable", canary.CodeRegimeUnavailable, rpc.CodeRegimeUnavailable},
		{"CashPolicyPresetCautious", canary.CashPolicyPresetCautious, rpc.CashPolicyPresetCautious},
		{"CashPolicyPresetBalanced", canary.CashPolicyPresetBalanced, rpc.CashPolicyPresetBalanced},
		{"CashPolicyPresetAggressive", canary.CashPolicyPresetAggressive, rpc.CashPolicyPresetAggressive},
		{"CashPolicyPresetCustom", canary.CashPolicyPresetCustom, rpc.CashPolicyPresetCustom},
		{"CashPolicySectionOrderLimits", canary.CashPolicySectionOrderLimits, rpc.CashPolicySectionOrderLimits},
		{"CodePolicyInvalid", canary.CodePolicyInvalid, rpc.CodePolicyInvalid},
		{"CodePolicyUnwritable", canary.CodePolicyUnwritable, rpc.CodePolicyUnwritable},
		{"CodeConfirmationRequired", canary.CodeConfirmationRequired, rpc.CodeConfirmationRequired},
		{"CodeConfirmationUnverifiable", canary.CodeConfirmationUnverifiable, rpc.CodeConfirmationUnverifiable},
		{"CodeRequestReused", canary.CodeRequestReused, rpc.CodeRequestReused},
		{"CodeSettingsConflict", canary.CodeSettingsConflict, rpc.CodeSettingsConflict},
		{"CodeWatchlistConflict", canary.CodeWatchlistConflict, rpc.CodeWatchlistConflict},
		{"CodeHoldingLocksConflict", canary.CodeHoldingLocksConflict, rpc.CodeHoldingLocksConflict},
		{"DeskOverrideTermsKind", canary.DeskOverrideTermsKind, rpc.DeskOverrideTermsKind},
		{"DeskOverrideReviewKind", canary.DeskOverrideReviewKind, rpc.DeskOverrideReviewKind},
		{"OverrideGrantedFromConsole", canary.OverrideGrantedFromConsole, rpc.OverrideGrantedFromConsole},
		{"OriginPairedDevice", canary.OriginPairedDevice, rpc.OrderOriginPairedDevice},
		{"DeskClassProtect", canary.DeskClassProtect, canaryrpc.DeskClassProtect},
		{"DeskClassReduce", canary.DeskClassReduce, canaryrpc.DeskClassReduce},
		{"DeskClassAdd", canary.DeskClassAdd, canaryrpc.DeskClassAdd},
		{"DeskOutcomeAccepted", canary.DeskOutcomeAccepted, canaryrpc.DeskOutcomeAccepted},
		{"DeskOutcomeRefused", canary.DeskOutcomeRefused, canaryrpc.DeskOutcomeRefused},
		{"DeskOutcomeUnknown", canary.DeskOutcomeUnknown, canaryrpc.DeskOutcomeUnknown},
		{"DeskOutcomeAbsent", canary.DeskOutcomeAbsent, canaryrpc.DeskOutcomeAbsent},
		{"DeskBlockerDrawdownBrake", canary.DeskBlockerDrawdownBrake, rpc.DeskBlockerDrawdownBrake},
		{"DeskBlockerEpisodeConsumed", canary.DeskBlockerEpisodeConsumed, rpc.DeskBlockerEpisodeConsumed},
		{"DeskBlockerRequestConflict", canary.DeskBlockerRequestConflict, rpc.DeskBlockerRequestConflict},
		{"DeskBlockerAuthorityChanged", canary.DeskBlockerAuthorityChanged, rpc.DeskBlockerAuthorityChanged},
		{"DeskBlockerClassMismatch", canary.DeskBlockerClassMismatch, rpc.DeskBlockerClassMismatch},
		{"DeskBlockerPriorUnknown", canary.DeskBlockerPriorUnknown, rpc.DeskBlockerPriorUnknown},
		{"DeskBlockerProposalChanged", canary.DeskBlockerProposalChanged, rpc.DeskBlockerProposalChanged},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, the wire contract says %q", c.name, c.got, c.want)
		}
	}
	if canary.DeskExecutionContractVersion != rpc.DeskExecutionContractVersion {
		t.Errorf("DeskExecutionContractVersion = %d, the wire contract says %d", canary.DeskExecutionContractVersion, rpc.DeskExecutionContractVersion)
	}
}

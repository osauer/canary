// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkrpoll

import (
	"fmt"
	"testing"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestGammaPrewarmRetainsTypedRejectionClassification(t *testing.T) {
	for _, tc := range []struct {
		code int
		want string
	}{{200, LegFailureContractMissing}, {321, LegFailureContractMissing}, {354, LegFailureEntitlement}} {
		err := fmt.Errorf("route attempts exhausted: %w", &ibkrlib.ContractDetailsRequestError{Code: tc.code})
		if got := ClassifyLegFailure(err); got != tc.want {
			t.Fatalf("code %d: %s, want %s", tc.code, got, tc.want)
		}
	}
}

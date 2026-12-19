// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/flexstmt"
)

// IBKR writes whenGenerated in New York time with no zone; the parser keeps it
// as a label. The reconciliation's statement time is an instant: the newest
// report on 2026-12-13, labelled 20261213;112349, arrived at 16:23:49Z.
func TestReconStatementAsOfIsTheGenerationInstant(t *testing.T) {
	for _, tc := range []struct{ label, want string }{
		{"20261213;112349", "2026-12-13T16:23:49Z"}, // EST
		{"20261014;023402", "2026-10-14T06:34:02Z"}, // EDT
	} {
		st, err := flexstmt.Parse([]byte(`<FlexQueryResponse><FlexStatements><FlexStatement accountId="U0" fromDate="20261209" toDate="20261209" whenGenerated="` + tc.label + `"></FlexStatement></FlexStatements></FlexQueryResponse>`))
		if err != nil {
			t.Fatal(err)
		}
		got := mergeRetainedStatements(st).statementAsOf
		if want, _ := time.Parse(time.RFC3339, tc.want); !got.Equal(want) {
			t.Fatalf("label %s: statement time %s, want %s", tc.label, got.UTC().Format(time.RFC3339), tc.want)
		}
	}
}

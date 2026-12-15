// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstmt

import (
	"errors"
	"strings"
	"testing"
)

func TestDiagnoseInvalidCandidateReportPinpointsCommonPortalMistakes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		raw      string
		parseErr error
		want     string
	}{
		{
			name:     "csv output",
			raw:      `"BOF","20260801","20260824"`,
			parseErr: errors.New("parse flex statement: EOF"),
			want:     "CSV or text instead of XML",
		},
		{
			name:     "trade confirmation query",
			raw:      `<FlexQueryResponse type="TC"><FlexStatements><FlexStatement><TradeConfirms><TradeConfirm symbol="AAPL"/></TradeConfirms></FlexStatement></FlexStatements></FlexQueryResponse>`,
			parseErr: errors.New("statement fromDate: empty date"),
			want:     "Trade Confirmation Flex Query",
		},
		{
			name:     "slash date format",
			raw:      `<FlexQueryResponse><FlexStatements><FlexStatement accountId="DU0000000" fromDate="08/01/2026" toDate="08/24/2026" whenGenerated="08/24/2026,120000"/></FlexStatements></FlexQueryResponse>`,
			parseErr: errors.New(`statement fromDate: parsing time "08/01/2026"`),
			want:     "yyyyMMdd",
		},
		{
			name:     "no flex statement",
			raw:      `<FlexQueryResponse><FlexStatements count="0"/></FlexQueryResponse>`,
			parseErr: errors.New("flex response contains no FlexStatement"),
			want:     "no account statement",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := DiagnoseInvalidCandidateReport([]byte(tc.raw), tc.parseErr)
			if !strings.Contains(got, tc.want) {
				t.Fatalf("DiagnoseInvalidCandidateReport() = %q, want substring %q", got, tc.want)
			}
			for _, forbidden := range []string{"DU0000000", "AAPL", "08/01/2026"} {
				if strings.Contains(got, forbidden) {
					t.Fatalf("diagnostic leaked raw broker value %q: %q", forbidden, got)
				}
			}
		})
	}
}

func TestOptionalSectionEvidenceNeverChangesCoreFingerprintOrFailsPreUpgradeMetadata(t *testing.T) {
	t.Parallel()

	xmlWithoutOptional := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<FlexQueryResponse><FlexStatements count="1"><FlexStatement accountId="REDACTED" fromDate="20260801" toDate="20260824" whenGenerated="20260824;120000">
<Trades/><SecuritiesInfo/><OpenPositions/><OptionEAE/><CorporateActions/><Transfers/><CashTransactions/>
<EquitySummaryInBase><EquitySummaryByReportDateInBase reportDate="20260824" total="100"/></EquitySummaryInBase>
</FlexStatement></FlexStatements></FlexQueryResponse>`)

	xmlWithOptional := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<FlexQueryResponse><FlexStatements count="1"><FlexStatement accountId="REDACTED" fromDate="20260801" toDate="20260824" whenGenerated="20260824;120000">
<Trades/><SecuritiesInfo/><OpenPositions/><OptionEAE/><CorporateActions/><Transfers/><CashTransactions/>
<EquitySummaryInBase><EquitySummaryByReportDateInBase reportDate="20260824" total="100"/></EquitySummaryInBase>
<CashReport><CashReportCurrency currency="USD" endingCash="100" endingSettledCash="100"/></CashReport>
<ConversionRates/>
<TierInterestDetails><TierInterestDetail currency="USD" valueDate="20260824" interestType="Credit" tierBreak="0" rate="4.5"/></TierInterestDetails>
</FlexStatement></FlexStatements></FlexQueryResponse>`)

	baseStmts, err := Parse(xmlWithoutOptional)
	if err != nil {
		t.Fatal(err)
	}
	optStmts, err := Parse(xmlWithOptional)
	if err != nil {
		t.Fatal(err)
	}
	if QuerySchemaFingerprint(baseStmts) != QuerySchemaFingerprint(optStmts) {
		t.Fatalf("optional sections changed core schema fingerprint: %s != %s", QuerySchemaFingerprint(baseStmts), QuerySchemaFingerprint(optStmts))
	}
	evidence := OptionalSectionEvidence(optStmts)
	if len(evidence) != len(OptionalQueryManifest()) {
		t.Fatalf("optional evidence count = %d, want %d", len(evidence), len(OptionalQueryManifest()))
	}
	byKey := map[string]string{}
	for _, row := range evidence {
		byKey[row.Key] = row.Status
	}
	if byKey["cash_report"] != QueryRequirementObserved || byKey["conversion_rates"] != QueryRequirementEmpty || byKey["interest_tiers"] != QueryRequirementObserved || byKey["slb_fees"] != QueryRequirementAbsent {
		t.Fatalf("optional section statuses = %+v", byKey)
	}

	// Simulate an older SQLite StatementRecordMetadata row containing only core coverage keys.
	legacy := []Statement{{Coverage: []SectionCoverage{{Key: "equity", Present: true, RowCount: 1}}}}
	if got := OptionalSectionEvidence(legacy); got != nil {
		t.Fatalf("legacy statement metadata returned optional evidence %+v, want nil", got)
	}
}

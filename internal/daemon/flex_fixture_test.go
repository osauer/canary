// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/osauer/canary/v5/internal/flexstmt"
)

// writeReport retains one synthetic report of one account; body is the
// statement's sections.
func writeReport(t *testing.T, name, account, whenGenerated, from, to, body string) {
	t.Helper()
	dir, err := flexStatementsDirPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	xml := `<FlexQueryResponse><FlexStatements count="1">
<FlexStatement accountId="` + account + `" fromDate="` + from + `" toDate="` + to + `" whenGenerated="` + whenGenerated + `">` + body +
		`</FlexStatement></FlexStatements></FlexQueryResponse>`
	if err := os.WriteFile(filepath.Join(dir, name), []byte(xml), 0o600); err != nil {
		t.Fatal(err)
	}
}

// privateStorePath names a daemon.db in a directory only the test can read.
func privateStorePath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "daemon.db")
}

func dividendSection(id string, amount float64, date string) string {
	return `<CashTransactions><CashTransaction transactionID="` + id + `" type="Dividends" currency="EUR" fxRateToBase="1" amount="` +
		strconv.FormatFloat(amount, 'f', -1, 64) + `" dateTime="` + date + `;120000" description="test"/></CashTransactions>`
}

// fxReport is one day's report of an account that held no other currency.
func fxReport() []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<FlexQueryResponse><FlexStatements count="1"><FlexStatement accountId="REDACTED" fromDate="20260820" toDate="20260820" whenGenerated="20260824;120000">
<Trades></Trades>
<SecuritiesInfo></SecuritiesInfo>
<OpenPositions></OpenPositions>
<OptionEAE></OptionEAE>
<CorporateActions></CorporateActions>
<Transfers></Transfers>
<CashTransactions></CashTransactions>
<EquitySummaryInBase><EquitySummaryByReportDateInBase reportDate="20260824" total="100"/></EquitySummaryInBase>
</FlexStatement></FlexStatements></FlexQueryResponse>`)
}

// parseEveryFile reads the selection without the cache: the plain parse the
// cached statements are compared with.
func parseEveryFile(ctx context.Context, selection flexEvidenceSelection) ([]flexstmt.Statement, []string, error) {
	return loadRetainedFlexStatementsWith(ctx, nil, selection, nil, func(ctx context.Context, path string) ([]flexstmt.Statement, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		return flexstmt.ParseContext(ctx, data)
	})
}

// parse shares the same pure parser with readers that have already hashed the
// files and checked them against the accepted SQLite inventory. Those callers
// still recheck inventory, query and account authority before serving evidence.
func (c *retainedFlexCache) parse(ctx context.Context, files []statementProjectionFile) ([]flexstmt.Statement, error) {
	if err := c.lock(ctx); err != nil {
		return nil, err
	}
	defer func() { <-c.gate }()
	return c.parseLocked(ctx, files)
}

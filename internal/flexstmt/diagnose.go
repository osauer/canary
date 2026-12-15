// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstmt

import (
	"strings"
)

// DiagnoseInvalidCandidateReport turns a raw broker Flex response that failed
// Parse into a specific, redacted setup-repair instruction. It inspects only
// structural markers and parser error prefixes — never echoing broker values,
// account identifiers, or free text.
func DiagnoseInvalidCandidateReport(raw []byte, parseErr error) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || !strings.HasPrefix(trimmed, "<") {
		return "IBKR returned CSV or text instead of XML. In the query's Delivery Configuration, set Format to XML, save, and run canary setup reporting again."
	}
	if strings.Contains(trimmed, "<TradeConfirms") || strings.Contains(trimmed, "<TradeConfirm ") || strings.Contains(trimmed, `type="TC"`) {
		return "IBKR returned a Trade Confirmation Flex Query. Create an Activity Flex Query under Performance & Reports -> Flex Queries -> Activity Flex Query (+), save, and run canary setup reporting again."
	}
	if parseErr != nil {
		msg := strings.ToLower(parseErr.Error())
		if strings.Contains(msg, "fromdate") || strings.Contains(msg, "todate") ||
			strings.Contains(msg, "whengenerated") || strings.Contains(msg, "date") ||
			strings.Contains(msg, "time") {
			return "IBKR returned an unsupported date or time format. Under General Configuration in the query editor, set Date Format to yyyyMMdd, Time Format to HHmmss (24-hour), and Date/Time Separator to ; (semicolon), save, and run canary setup reporting again."
		}
		if strings.Contains(msg, "contains no flexstatement") {
			return "IBKR returned a Flex response with no account statement. Under Delivery Configuration -> Accounts, select the exact single account Canary uses, save, and run canary setup reporting again."
		}
	}
	return "IBKR returned a report Canary could not validate. Confirm the query is an Activity Flex Query in XML format with yyyyMMdd dates and ; separator, then run canary setup reporting again."
}

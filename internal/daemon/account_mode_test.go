// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// The account says whether a write is paper or live, and only where none is
// named does the port. An account that contradicts the port wins.
func TestAccountDecidesTheModeBeforeThePort(t *testing.T) {
	const paper, live, unknown = rpc.AccountModePaper, rpc.AccountModeLive, rpc.AccountModeUnknown
	ports := []int{4002, 7497, 4001, 7496, 0, -1, 4003, 7495}
	byPort := []string{paper, paper, live, live, unknown, unknown, unknown, unknown}
	all := func(mode string) []string {
		out := make([]string, len(ports))
		for i := range out {
			out[i] = mode
		}
		return out
	}
	for _, c := range []struct {
		name    string
		account string
		want    []string
	}{
		{"a paper account", "DU1234567", all(paper)},
		{"a paper account in lower case", "du1234567", all(paper)},
		{"a paper account in mixed case with blanks", "  Du1234567\t", all(paper)},
		{"the paper prefix alone", "DU", all(paper)},
		{"a live account", "U1234567", all(live)},
		{"a live account in lower case", " u1234567 ", all(live)},
		{"an account that only holds the prefix further on", "XDU1234567", all(live)},
		{"an account that shares only the first letter", "DF1234567", all(live)},
		{"no account", "", byPort},
		{"blanks", " \t ", byPort},
		{"every account", "All", byPort},
		{"every account in upper case", "ALL", byPort},
		{"a list of accounts", "DU1234567,DU7654321", byPort},
		{"an account with a blank inside", "DU 1234567", byPort},
	} {
		for i, port := range ports {
			if got := accountModeForStatus(port, c.account); got != c.want[i] {
				t.Errorf("%s on port %d: %q, want %q", c.name, port, got, c.want[i])
			}
		}
	}
}

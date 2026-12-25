// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import "time"

// Seams for tests in other packages. Production code never calls them.

func (c *Composer) SetNowForTest(now func() time.Time) {
	c.now = now
}

// BrokerScopeForTest builds a BrokerScope directly from account and mode strings for tests.
func BrokerScopeForTest(account, mode string) BrokerScope {
	return BrokerScope{account: account, mode: mode}
}

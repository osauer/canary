// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondsource

import (
	"context"
	"time"
)

// Seams for tests in other packages. Production code never calls them.

// AnswerForTest replaces the sources asked; a nil one stays as it is.
func (src *Issuers) AnswerForTest(
	treasury func(context.Context, string) ([]TreasurySecurity, error),
	figi func(context.Context, string) ([]OpenFIGIRecord, error),
	ecb func(context.Context, time.Time) (*ECBList, error),
) {
	src.mu.Lock()
	defer src.mu.Unlock()
	if treasury != nil {
		src.fetchTreasury = treasury
	}
	if figi != nil {
		src.fetchFIGI = figi
	}
	if ecb != nil {
		src.fetchECB = ecb
	}
}

// USBillsForTest is a list read at fetchedAt.
func USBillsForTest(fetchedAt time.Time, bills []USBill) *USBills {
	return &USBills{record: treasuryBillUniverseRecord{FetchedAt: fetchedAt, Bills: bills}}
}

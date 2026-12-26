// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondsource

import (
	"context"
	"errors"
	"time"
)

// ErrOffline answers for every public source of a daemon that asks none, as
// a simulated one ([Issuers.Offline], [GermanBills.Offline]): the evidence is
// missing, never assumed.
var ErrOffline = errors.New("this daemon asks no public bond source")

func offlineTreasury(context.Context, string) ([]TreasurySecurity, error) { return nil, ErrOffline }
func offlineFIGI(context.Context, string) ([]OpenFIGIRecord, error)       { return nil, ErrOffline }
func offlineECB(context.Context, time.Time) (*ECBList, error)             { return nil, ErrOffline }
func offlineGermanBill(context.Context, string) (GermanBill, error) {
	return GermanBill{}, ErrOffline
}

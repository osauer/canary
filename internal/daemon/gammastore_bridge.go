// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"errors"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/gammastore"
)

const (
	gammaZeroStateKind   = gammastore.ZeroStateKind
	expiryGridStateKind  = gammastore.ExpiryGridStateKind
	gammaOIStateFilename = gammastore.OIStateFilename
	gammaOICarryMaxAge   = gammastore.OICarryMaxAge
)

type (
	gammaZeroStore         = gammastore.ZeroStore
	expiryGridStore        = gammastore.ExpiryGridStore
	gammaOpenInterestStore = gammastore.OpenInterestStore
	gammaOIRecord          = gammastore.OIRecord
)

func bsGamma(spot, strike, t, vol, r, q float64) float64 {
	return gammastore.BSGamma(spot, strike, t, vol, r, q)
}

func dealerGEX(gamma, openInt float64, multiplier int, spot float64, isCall bool) float64 {
	return gammastore.DealerGEX(gamma, openInt, multiplier, spot, isCall)
}

func absGEX(gamma, openInt float64, multiplier int, spot float64) float64 {
	return gammastore.AbsGEX(gamma, openInt, multiplier, spot)
}

func normCDF(x float64) float64 { return gammastore.NormCDF(x) }

func bsCallPrice(spot, strike, t, vol, r, q float64) float64 {
	return gammastore.BSCallPrice(spot, strike, t, vol, r, q)
}

func bsImpliedVolatility(price, spot, strike, t, r, q float64, isCall bool) float64 {
	return gammastore.BSImpliedVolatility(price, spot, strike, t, r, q, isCall)
}

func newGammaZeroStore(dir string) *gammaZeroStore { return gammastore.NewZeroStore(dir) }

func gammaZeroStoreDefaultDir() (string, error) { return gammastore.ZeroStoreDefaultDir() }

func newExpiryGridStore(dir string) *expiryGridStore { return gammastore.NewExpiryGridStore(dir) }

func newGammaOpenInterestStore(dir string) *gammaOpenInterestStore {
	return gammastore.NewOpenInterestStore(dir)
}

func gammaOIKey(underlying, tradingClass, expiryYMD string, strike float64, right string) string {
	return gammastore.OIKey(underlying, tradingClass, expiryYMD, strike, right)
}

func gammaOIRecordForLeg(underlying, tradingClass, expiryYMD string, strike float64, right string, oi int64, observedAt time.Time) gammaOIRecord {
	return gammastore.OIRecordForLeg(underlying, tradingClass, expiryYMD, strike, right, oi, observedAt)
}

func validCarriedGammaOI(rec gammaOIRecord, now time.Time) bool {
	return gammastore.ValidCarriedOI(rec, now)
}

func writeGammaAtomicJSON(dir, name string, v any) error {
	return gammastore.WriteAtomicJSON(dir, name, v)
}

// UseCoreStore attaches both the served gamma snapshot store and the skew
// diagnostics stream without relying on legacy path resolution.
func (c *gammaZeroCache) UseCoreStore(store *corestore.Store) error {
	if c == nil {
		return errors.New("gamma cache: nil cache")
	}
	if c.store == nil {
		c.store = newGammaZeroStore("")
	}
	if err := c.store.UseCoreStore(store); err != nil {
		return err
	}
	if c.skewDiag == nil {
		c.skewDiag = &gammaSkewDiagJournal{}
	}
	return c.skewDiag.UseCoreStore(store)
}

// expiryGridFallbackInfo travels from buildPickedExpirations back to
// the compute when the picked expirations came from the cache rather
// than a live fetch.
type expiryGridFallbackInfo struct {
	asOf    time.Time
	liveErr error
}

func (f *expiryGridFallbackInfo) staleDays(now time.Time) int {
	if f == nil {
		return 0
	}
	days := int((now.Sub(f.asOf) + 24*time.Hour - time.Nanosecond) / (24 * time.Hour))
	return max(days, 1)
}

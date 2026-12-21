// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammastore

import (
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

// MethodToken is the wire token stamped on persisted zero-gamma snapshots.
const MethodToken = "bs-gamma-profile-v4-local-sign-class-skew"

const gammaMethodToken = MethodToken

const classSettlementBuffer = 15 * time.Minute

func normSym(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

func newYorkLocation() *time.Location {
	return stateio.NYLocation()
}

func nySessionKey(now time.Time) string {
	return stateio.NYSessionKey(now)
}

func loadMarketState(store *corestore.Store, scopeKey, kind string) ([]byte, bool, error) {
	return stateio.LoadMarketState(store, scopeKey, kind)
}

func saveMarketState(store *corestore.Store, scopeKey, stateKind string, input corestore.ObservationInput) error {
	return stateio.SaveMarketState(store, scopeKey, stateKind, input)
}

func displayExpiry(expiryYMD string) string {
	if len(expiryYMD) == 8 {
		return expiryYMD[:4] + "-" + expiryYMD[4:6] + "-" + expiryYMD[6:8]
	}
	return expiryYMD
}

func isThirdFridayDate(yyyyMMdd string) bool {
	t, err := time.Parse("2006-01-02", yyyyMMdd)
	if err != nil || t.Weekday() != time.Friday {
		return false
	}
	d := t.Day()
	return d >= 15 && d <= 21
}

func isSPXAMMonthlyLastTradeDate(yyyyMMdd string) bool {
	t, err := time.Parse("2006-01-02", yyyyMMdd)
	if err != nil || t.Weekday() != time.Thursday {
		return false
	}
	return isThirdFridayDate(t.AddDate(0, 0, 1).Format("2006-01-02"))
}

func classSettlementInstant(tradingClass string, year int, month time.Month, day int, loc *time.Location) time.Time {
	if strings.EqualFold(strings.TrimSpace(tradingClass), "SPX") {
		sessionDate := time.Date(year, month, day, 0, 0, 0, 0, loc)
		if isSPXAMMonthlyLastTradeDate(sessionDate.Format("2006-01-02")) {
			sessionDate = sessionDate.AddDate(0, 0, 1)
			return time.Date(sessionDate.Year(), sessionDate.Month(), sessionDate.Day(), 9, 30, 0, 0, loc)
		}
		return time.Date(year, month, day, 9, 30, 0, 0, loc)
	}
	return time.Date(year, month, day, 16, 0, 0, 0, loc)
}

// Exported constants.
const (
	ZeroStateKind       = gammaZeroStateKind
	ExpiryGridStateKind = expiryGridStateKind
	OIStateFilename     = gammaOIStateFilename
	OICarryMaxAge       = gammaOICarryMaxAge
)

// Exported types.
type (
	ZeroStore         = gammaZeroStore
	ExpiryGridStore   = expiryGridStore
	OpenInterestStore = gammaOpenInterestStore
	OIRecord          = gammaOIRecord
)

// Exported Black-Scholes & GEX math.
func BSGamma(spot, strike, t, vol, r, q float64) float64 {
	return bsGamma(spot, strike, t, vol, r, q)
}

func DealerGEX(gamma, openInt float64, multiplier int, spot float64, isCall bool) float64 {
	return dealerGEX(gamma, openInt, multiplier, spot, isCall)
}

func AbsGEX(gamma, openInt float64, multiplier int, spot float64) float64 {
	return absGEX(gamma, openInt, multiplier, spot)
}

func NormCDF(x float64) float64 { return normCDF(x) }

func BSCallPrice(spot, strike, t, vol, r, q float64) float64 {
	return bsCallPrice(spot, strike, t, vol, r, q)
}

func BSVega(spot, strike, t, vol, r, q float64) float64 {
	return bsVega(spot, strike, t, vol, r, q)
}

func BSImpliedVolatility(price, spot, strike, t, r, q float64, isCall bool) float64 {
	return bsImpliedVolatility(price, spot, strike, t, r, q, isCall)
}

// Exported store constructors and helpers.
func NewZeroStore(dir string) *ZeroStore { return newGammaZeroStore(dir) }

func ZeroStoreDefaultDir() (string, error) { return gammaZeroStoreDefaultDir() }

func NewExpiryGridStore(dir string) *ExpiryGridStore { return newExpiryGridStore(dir) }

func (g *expiryGridStore) NoteFetched(sym string, classed map[string][]ibkrlib.ExpiryClassedStrikes, now time.Time) error {
	return g.noteFetched(sym, classed, now)
}

func (g *expiryGridStore) Fallback(sym string, now time.Time) (map[string][]ibkrlib.ExpiryClassedStrikes, time.Time, bool) {
	return g.fallback(sym, now)
}

func NewOpenInterestStore(dir string) *OpenInterestStore { return newGammaOpenInterestStore(dir) }

func OIKey(underlying, tradingClass, expiryYMD string, strike float64, right string) string {
	return gammaOIKey(underlying, tradingClass, expiryYMD, strike, right)
}

func OIRecordForLeg(underlying, tradingClass, expiryYMD string, strike float64, right string, oi int64, observedAt time.Time) OIRecord {
	return gammaOIRecordForLeg(underlying, tradingClass, expiryYMD, strike, right, oi, observedAt)
}

func ValidCarriedOI(rec OIRecord, now time.Time) bool {
	return validCarriedGammaOI(rec, now)
}

func WriteAtomicJSON(dir, name string, v any) error {
	return writeGammaAtomicJSON(dir, name, v)
}

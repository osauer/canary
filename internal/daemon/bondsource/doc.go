// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package bondsource reads what public sources publish about bills and
// bonds: TreasuryDirect, the German Finance Agency, the ECB's list of eligible
// assets and OpenFIGI. It keeps each answer for as long as it may serve.
//
// An answer names the issuer, the coupon and the maturity a source states, or
// says why there is none. It is never the broker's word about its own line, and
// refusing or placing an order on it is the daemon's business.
package bondsource

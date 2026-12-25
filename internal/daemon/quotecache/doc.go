// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package quotecache remembers what the broker answered about one contract for
// as long as the answer stays usable: an expiry's implied volatility, an
// option's Greeks, a previous close, daily bars and the liquidity measured from
// them. A refused read is remembered too, for a shorter time, so that it is not
// asked again on every request.
package quotecache

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package bondline knows a bill or bond as a broker's line: which line an
// identifier names, whether it is a bill or a bond, how the broker counts and
// prices it, when it trades and its last quote.
//
// The Directory keeps lines and quotes for a while, so a proposal cycle or a
// positions read does not ask the broker each time. It asks through functions
// the daemon hands it and opens no connection. Nothing here says whether a
// line may be bought.
package bondline

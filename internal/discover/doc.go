// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package discover finds an IB Gateway or TWS endpoint on the local host
// when the user hasn't pinned one in config. The probe is TCP-only with a
// short timeout — we do not exchange the IBKR handshake here. It does tell a
// port nobody listens on from one whose listener accepts the connection and
// ends it before reading a byte, because the two need different fixes. The
// actual handshake runs against the winner through the daemon's broker
// connector, whose bounded connect path reports non-responsive listeners
// explicitly.
package discover

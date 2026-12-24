// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package futu implements a clean-room Go client for the Futu OpenD TCP
// protocol, the gateway process through which Futu and moomoo accounts are
// reached. It connects to a local OpenD and does not depend on Futu's client
// libraries.
//
// The package is built in the shape of the TWS client in pkg/ibkr. At the
// bottom are the 44-byte frame ([EncodeFrame], [ReadFrame]), the typed errors
// ([Error], [ErrFrame], [ErrPaced], [ErrServerVersion]) and the pacing table
// ([DefaultLimits], [Pacer]) that keeps the client inside OpenD's documented
// per-interface frequency limits before OpenD would refuse a request. A
// connection owns one socket, the handshake, serial numbers, framing and
// message dispatch. The [Connector] on top owns its lifecycle and the
// session binding, and reads accounts, funds, positions, orders and fills,
// instruments, maximum quantities, quotes and their subscriptions, and
// recent and historical bars.
//
// Canary speaks protobuf only; a frame whose body format byte names JSON is
// refused. Encryption is not implemented: the client asks OpenD for no
// packet encryption, and an OpenD configured with an RSA key refuses the
// session. The loopback socket to a local OpenD is the trust boundary.
//
// The package's statement coverage report is published at
// https://osauer.dev/canary/coverage/pkg-futu.html.
//
// # Order writes
//
// This package reads: it has no method that writes an order, in any build,
// and it grants no trading authority. [ErrTradingDisabled] is the refusal an
// order-writing method returns in the default build; no such method exists
// yet. There is no method for OpenD's trade unlock (protocol 2005): the
// daemon that uses this client never unlocks an account, and a test fails on
// any non-test file of this package that names that protocol or an unlock
// call.
package futu

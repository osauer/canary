// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package canaryrpc declares the request and result types of the Canary
// daemon's methods that the Go client in pkg/canary exchanges: cash policy
// and cash-sweep preferences, the Desk mandate, overrides and execution,
// proposal vetoes, entry setups, financing, FX and the watchlist, and the
// types they are built from (instruments, bonds, order combinations, the
// stock-addition plan). The daemon serves and checks the same types, so a
// value means the same on both sides of the socket. pkg/canary declares an
// alias for every type its functions and methods take or return and for many
// of the types those are built from; the rest, such as [OrderDraft], are
// named only here.
//
// The types carry data and the few checks a caller can make before sending
// (DeskExecutionItem.Validate); they grant no authority. The daemon keeps
// every account, mode, policy and broker gate.
package canaryrpc

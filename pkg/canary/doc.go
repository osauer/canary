// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package canary is the Go client for a running Canary daemon.
//
// It executes the tool catalogue that canary mcp serves (Call, Tools,
// Lookup), over the daemon's Unix socket and without an MCP process in
// between, for programs that read Canary mechanically rather than through a
// model. Subscribe streams the display snapshots canary market --watch
// prints.
//
// Outside the catalogue, the client carries the methods Desk's console
// calls: cash policy and cash-sweep preferences, the watchlist and holding
// locks, surface revision streaming (SubscribeRevisions), market/add/spreads
// and lending reads, entry setups and their markouts, proposal vetoes, the
// Desk mandate and its overrides, and Desk execution. Capability to call a
// method is not authority. A write takes effect only with what the daemon asks
// of it: the owner's confirmation on a paired device, or for Desk execution
// the standing mandate the owner confirmed on a device. The daemon keeps every
// account, mode, policy and broker gate and checks them again on each call;
// this package restates none of them.
//
// A Client opens one connection per call because the daemon answers one
// request at a time per connection. Concurrent calls never queue behind each
// other, and a Client holds nothing between calls.
//
// Before v4.0.0 this package was the module root, imported as
// github.com/osauer/canary/v3. In v4 it was
// github.com/osauer/canary/v4/pkg/canary, and from v5.0.0 it is
// github.com/osauer/canary/v5/pkg/canary, with its request and result types in
// pkg/canaryrpc. The handbook's releases page,
// https://osauer.dev/canary/docs/reference/releases.html, says what changed at
// each step and has the command that rewrites a program's imports.
package canary

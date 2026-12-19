// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Canary-sim (build it with -tags trading to place orders) runs the real
// Canary daemon against the TWS simulator in pkg/ibkr/twssim, in live mode
// against a placeholder account (U1234567), inside one directory of its own:
// socket, config, log, policies, state and home. It prints the environment a
// caller sets to point the real canary CLI (or Desk) at it, then serves until
// a signal. It is not a release binary. It refuses to start when any path it
// would use lies outside its directory, when its socket is the operator's
// daemon socket, or when the broker port is one of IBKR's API ports, so it
// can never reach a live daemon, TWS or IB Gateway.
//
// Usage:
//
//	canary-sim [flags]
//	canary-sim ctl -dir DIR COMMAND [ARGS]
//	canary-sim demo [flags]
//	canary-sim exec ARGS...
//	canary-sim mcp [flags]
//
// canary-sim -h lists the flags, the subcommands and the control commands.
package main

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Canary provides terminal, MCP, app-host, and daemon entry points for the
// local trading harness. Broker-connected commands adapt typed requests to
// the long-running daemon, while setup, update, restart, stop, feedback and
// offline policy workflows skip the autospawn dial and may run locally. The
// daemon subcommand owns broker connectivity and runtime state; the MCP
// subcommand can stage an order in TWS for the user to transmit, and cannot
// send, change or cancel one.
//
// Usage:
//
//	canary <command> [flags] [args]
//
// canary help lists the commands. canary <command> --help gives a command's
// usage and actions, and canary <command> <action> --help an action's flags.
package main

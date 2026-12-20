// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build !darwin

package dial

import "context"

// The launchd agent is macOS only (agent_darwin.go). Elsewhere a daemon in
// its own session (setsid) survives the terminal that started it, but a
// starter inside a systemd unit that kills its control group takes the
// daemon with it. Starting with systemd-run --user is reasoned, not built or
// tested.

// RunningUnderDaemonAgent reports whether a supervisor started this process
// as the daemon agent. Only macOS has one.
func RunningUnderDaemonAgent() bool { return false }

// RemoveDaemonAgent removes the daemon's supervisor agent. There is none
// outside macOS, so it reports that nothing was there.
func RemoveDaemonAgent(context.Context) (bool, error) { return false, nil }

func startDaemonViaAgent(context.Context, string, string, bool) (int, bool, error) {
	return 0, false, nil
}

// QuiesceDaemonAgent unloads the daemon's supervisor agent before a restart
// starts its own daemon. There is none outside macOS.
func QuiesceDaemonAgent(context.Context, string) error { return nil }

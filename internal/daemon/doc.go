// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package daemon implements Canary's long-running runtime authority. It
// owns broker connectivity, durable and in-memory runtime state, background
// schedulers, policy execution, and the gated coordination of broker writes;
// other processes access those capabilities through typed daemon requests.
package daemon

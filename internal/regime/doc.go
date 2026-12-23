// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package regime implements pure broad-market regime evaluation: cluster
// banding, stress-witness and co-sign voting, lifecycle classification,
// severity governors, display posture, and per-cluster source health.
//
// It performs no I/O and holds no runtime state; only the daemon and pure
// evaluators call it, while adapters read the daemon-served rpc snapshot.
package regime

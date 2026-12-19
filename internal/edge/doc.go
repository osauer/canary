// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package edge is Canary Edge's pure analytical core. It accepts typed broker
// evidence and cached price series, performs no I/O, and returns a deterministic
// result suitable for replay, property tests, and daemon-owned publication.
package edge

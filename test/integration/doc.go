// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package integration runs the real daemon and CLI end to end: lifecycle,
// restart, policy files and the dual-broker path. INTEGRATION_TEST_MODE
// chooses hermetic runs (make test-integration, which never probes a live
// gateway) or a required live gateway (make test-integration-live).
package integration

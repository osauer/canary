// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Log-monitor incrementally reads Canary daemon and app logs and
// reports incidents, not line shapes. It emits bounded, redacted JSON so
// scheduled agents never ingest raw logs.
package main

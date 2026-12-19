// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package config loads and validates operator-owned TOML configuration for
// gateway identity, daemon behavior, and capability enablement.
//
// A missing file or absent gateway field leaves that dimension discoverable;
// an explicitly configured value is binding. Runtime platform preferences are
// separate daemon.db state and are not read or written by this package.
package config

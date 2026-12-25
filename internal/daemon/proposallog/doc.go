// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package proposallog is the record of what Canary proposed and what became
// of it: the current proposals and opportunities, the events on each, and the
// marks an outcome is measured by.
//
// It generates no proposal and sends no order. The engines in the daemon do,
// and write here what they did.
package proposallog

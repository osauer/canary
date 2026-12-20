// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package agentconfig holds the tests that keep the repository's agent
// configuration honest: the Claude Code settings and hook, the Codex
// project config and command rules, and the repository skills. Every
// confirm-class CLI command must be refused or deliberately classified by
// both agents' guards (confirm_guard_test.go). It has no production code.
package agentconfig

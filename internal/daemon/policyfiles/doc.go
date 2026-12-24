// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package policyfiles reads and writes the owner's four policy files, the
// Rulebook, the protection policy, the opportunity policy and the risk
// constitution, and checks them against each other.
//
// It holds each file's types and defaults (the constitution's and the
// Rulebook's types are internal/risk's), its strict parser, the commented
// template a missing file is written from, the migration an upgrade applies
// after a backup, the effective view behind canary policy show, and the
// plausibility check. The daemon and the CLI call it directly, so a file reads
// the same with and without a daemon.
//
// It knows no running daemon: which policy is in force, rereading a file while
// the daemon runs, and the records of what a start wrote belong to the
// managers and policy_files_start.go in internal/daemon.
package policyfiles

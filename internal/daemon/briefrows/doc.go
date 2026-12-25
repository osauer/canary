// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package briefrows judges the rows of the brief: from the snapshots the daemon
// read it states each row's figures and whether the reader must act on them,
// then ranks the rows by severity.
//
// It fetches nothing, and a missing input stays visible as an unavailable or
// incomplete row. briefview turns the finished rows into prose.
package briefrows

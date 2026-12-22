// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package coreupgrade moves daemon.db to the current schema without risking
// the only copy. It builds and checks a candidate beside the live database and
// records each step in a manifest, so an interrupted upgrade resumes where it
// stopped. It leaves a verified backup: of the old database, or, when
// maintenance removed rows and that one is retired, of the new database plus a
// receipt. The migrations themselves live in corestore.
package coreupgrade

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package briefview writes the brief: the narrative paragraphs, the overview
// block and the exchange calendar the brief reads its session from. The
// narrative and overview are projections of an rpc.BriefResult the daemon
// composed; the calendar is chosen from the positions. It fetches nothing.
package briefview

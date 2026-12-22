// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package markettape archives one market-tape row per completed US session and
// describes the tape: what the measured sessions show and which tags an
// intraday market read carries. A session with fewer measured legs never
// replaces a fuller one. Its thresholds are served with each reading and
// marked heuristic.
package markettape

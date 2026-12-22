// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package alertshadow turns the daemon's evidence into alert episodes. It is
// named for the shadow run it began as; it is the live producer today.
//
// A Composer maps each evaluated source (stress, regime, the rulebook,
// protection, data health and automatic notices) onto one SourceBatch of
// observations. An EpisodeRegistry decides whether an observation opens,
// continues or recovers an episode and persists that in daemon.db. The daemon
// evaluates the sources and the app delivers the alerts; this package does
// neither. A source that could not be read is reported as uncovered, never as
// quiet.
package alertshadow

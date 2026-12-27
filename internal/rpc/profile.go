// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import "time"

// MethodProfileTake writes one profile of the running daemon to a file.
const MethodProfileTake = "profile.take"

// Profile kinds: where processor time goes, sampled over some seconds, or
// what holds memory now.
const (
	ProfileCPU  = "cpu"
	ProfileHeap = "heap"
)

// Processor profile lengths, in seconds.
const (
	ProfileDefaultSeconds = 30
	ProfileMaxSeconds     = 60
)

// ProfileParams asks for one profile. Seconds applies to the processor
// profile only; zero means ProfileDefaultSeconds.
type ProfileParams struct {
	Kind    string `json:"kind"`
	Seconds int    `json:"seconds,omitempty"`
}

// ProfileResult names the file the daemon wrote. The file holds function
// names and sizes in Go's pprof format, and no account data.
type ProfileResult struct {
	Kind    string    `json:"kind"`
	Path    string    `json:"path"`
	Bytes   int64     `json:"bytes"`
	Seconds int       `json:"seconds,omitempty"`
	TakenAt time.Time `json:"taken_at"`
}

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import "time"

// WorkList is what the daemon saved and spent, beside what happened on the
// account in the same time. It is read from counters the store keeps anyway
// and exists to show work that nothing called for: saves while no order was
// sent, nothing filled and the market was closed.
type WorkList struct {
	AsOf time.Time `json:"as_of"`
	// Day and Week are the last 24 hours and the last 7 days, or as far back
	// as the daemon's readings go; Seconds says how far. Absent until an
	// earlier reading exists.
	Day  *WorkWindow `json:"day,omitempty"`
	Week *WorkWindow `json:"week,omitempty"`
	// DatabaseBytes is the store's file, LogBytes its write-ahead log and
	// UnusedBytes the part of the file that holds nothing.
	DatabaseBytes int64 `json:"database_bytes"`
	LogBytes      int64 `json:"log_bytes"`
	UnusedBytes   int64 `json:"unused_bytes"`
	// HeapBytes is the memory the daemon's own data holds now and
	// PeakMemoryBytes the most the process has held since it started; zero
	// where the system does not say.
	HeapBytes       int64 `json:"heap_bytes,omitempty"`
	PeakMemoryBytes int64 `json:"peak_memory_bytes,omitempty"`
	// DiskWrites is the operating system's report that the daemon wrote more
	// than its daily allowance, when it filed one in the last 24 hours.
	DiskWrites *DiskWriteReport `json:"disk_writes,omitempty"`
	// Types lists every stored type that changed in either window, the most
	// saved in the last 24 hours first.
	Types []WorkType `json:"types,omitempty"`
}

// WorkWindow is one window's totals. Each count carries the part that fell
// between two readings taken with the US market closed.
type WorkWindow struct {
	Since   time.Time `json:"since"`
	Seconds int64     `json:"seconds"`
	// OrdersSent, Fills and StatementFiles are what happened on the account.
	OrdersSent     WorkCount `json:"orders_sent"`
	Fills          WorkCount `json:"fills"`
	StatementFiles WorkCount `json:"statement_files"`
	// Commits is every save to the store, whatever it held.
	Commits WorkCount `json:"commits"`
	// Bytes is the payload saved. For documents it is an estimate, the saves
	// times the type's present size; the disk writes more than the payload.
	Bytes WorkCount `json:"bytes"`
	// CPUSeconds is processor time used, absent where the system does not
	// say.
	CPUSeconds *float64 `json:"cpu_seconds,omitempty"`
	// DatabaseGrowthBytes is how much the store's file grew.
	DatabaseGrowthBytes int64 `json:"database_growth_bytes"`
}

// WorkCount is a count and its part with the US market closed.
type WorkCount struct {
	Count  int64 `json:"count"`
	Closed int64 `json:"closed"`
}

// Work sources name where a WorkType is stored.
const (
	WorkSourceDocument    = "document"
	WorkSourceEvent       = "event"
	WorkSourceObservation = "observation"
	WorkSourceStatement   = "statement"
)

// WorkType is one stored type: a document type, whose documents are saved
// again and again, or a type of event, observation or statement row, which
// are only added.
type WorkType struct {
	Source string     `json:"source"`
	Name   string     `json:"name"`
	Day    WorkAmount `json:"day"`
	Week   WorkAmount `json:"week"`
}

// WorkAmount is a type's saves or new rows in one window, the part with the
// US market closed and the payload bytes (estimated for documents).
type WorkAmount struct {
	Count  int64 `json:"count"`
	Closed int64 `json:"closed"`
	Bytes  int64 `json:"bytes"`
}

// DiskWriteReport is the operating system's own notice that the daemon wrote
// more to disk than the system allows a program in 24 hours. macOS files one;
// the allowance is the system's, not Canary's.
type DiskWriteReport struct {
	// At is when the measured period ended.
	At time.Time `json:"at"`
	// Megabytes were written within Seconds, which is how fast the allowance
	// was used up: a full day's allowance in an hour is a different fault
	// from one that takes 23 hours.
	Megabytes float64 `json:"megabytes"`
	Seconds   int64   `json:"seconds"`
	// DayBytes is the payload Canary counted for its own saves in the last 24
	// hours and TopSource the stored type that took most of it; both are
	// absent until the work list has a day to show.
	DayBytes  int64  `json:"day_bytes,omitempty"`
	TopSource string `json:"top_source,omitempty"`
}

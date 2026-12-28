// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package worklist

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"runtime/metrics"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	// Every is how often the daemon records a reading.
	Every = time.Hour
	// keepFor holds the 7-day window's oldest reading with a day to spare.
	keepFor = 8 * 24 * time.Hour
	// rewriteAfter is how many expired lines the file may carry before it is
	// written anew: about once a day.
	rewriteAfter = 24

	readingVersion = 1
	heapMetric     = "/memory/classes/heap/objects:bytes"
)

// Activity names the stored types that count as something happening on the
// account.
type Activity struct {
	OrdersSentEvent string
	FillObservation string
}

// reading is the store's counters at one moment. Documents hold each type's
// documents, saves so far and present bytes; Rows hold rows and bytes added
// since the log began, by source and type.
type reading struct {
	Version        int                  `json:"v"`
	At             time.Time            `json:"at"`
	Build          string               `json:"build,omitempty"`
	Store          string               `json:"store"`
	MarketOpen     bool                 `json:"market_open"`
	Commits        int64                `json:"commits"`
	CPUSeconds     float64              `json:"cpu_seconds"`
	StatementFiles int64                `json:"statement_files"`
	DatabaseBytes  int64                `json:"database_bytes"`
	Cursor         corestore.WorkCursor `json:"cursor"`
	Documents      map[string][3]int64  `json:"documents"`
	Rows           map[string][2]int64  `json:"rows"`
}

// Log keeps the readings and turns them into the work list.
type Log struct {
	path     string
	counts   func(context.Context, *corestore.WorkCursor) (corestore.WorkCounts, error)
	usage    func() (cpuSeconds float64, peakBytes int64, ok bool)
	activity Activity

	mu       sync.Mutex
	readings []reading
	// cpuAtLast is the process's processor time at the last recorded reading;
	// zero until this process has recorded one.
	cpuAtLast float64
	// expired counts the lines in the file that are no longer kept.
	expired int
	// reportDir and reportCommand say where the system files its disk-write
	// reports and for which program; diskReport is the one the last reading
	// found (diskreport.go).
	reportDir, reportCommand string
	diskReport               *rpc.DiskWriteReport
}

// Open returns the log kept at path, with the readings it still holds that
// are no older than eight days at now. A file that cannot be read starts an
// empty log: the windows are shorter, nothing else is lost.
func Open(path string, store *corestore.Store, activity Activity, now time.Time) *Log {
	return open(path, store.WorkCounts, processUsage, activity, now)
}

func open(path string, counts func(context.Context, *corestore.WorkCursor) (corestore.WorkCounts, error), usage func() (float64, int64, bool), activity Activity, now time.Time) *Log {
	l := &Log{path: path, counts: counts, usage: usage, activity: activity}
	l.load(now)
	return l
}

func (l *Log) load(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	raw, err := os.ReadFile(l.path)
	if err != nil {
		return
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(nil, 4<<20)
	lines := 0
	for scanner.Scan() {
		lines++
		var r reading
		if json.Unmarshal(scanner.Bytes(), &r) != nil || r.Version != readingVersion || r.At.IsZero() || r.At.After(now) {
			continue
		}
		l.keep(r, now)
	}
	l.expired = lines - len(l.readings)
}

// keep appends r, forgetting what it cannot be compared with: readings of
// another database, or ones after which the counters or the clock went back,
// and readings older than the log keeps.
func (l *Log) keep(r reading, now time.Time) {
	if n := len(l.readings); n > 0 {
		if last := l.readings[n-1]; last.Store != r.Store || r.Commits < last.Commits || r.At.Before(last.At) {
			l.readings = nil
		}
	}
	l.readings = append(l.readings, r)
	first := 0
	for first < len(l.readings)-1 && now.Sub(l.readings[first].At) > keepFor {
		first++
	}
	l.readings = l.readings[first:]
}

// Take reads the store's counters at now and returns the work list. With
// record it also keeps the reading, which is what later lists subtract from;
// the daemon records one an hour and answers a request without recording.
func (l *Log) Take(ctx context.Context, now time.Time, build string, marketOpen, record bool) (rpc.WorkList, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var cursor *corestore.WorkCursor
	var last reading
	if n := len(l.readings); n > 0 {
		last = l.readings[n-1]
		cursor = &last.Cursor
	}
	counts, err := l.counts(ctx, cursor)
	if err != nil {
		return rpc.WorkList{}, err
	}
	if cursor != nil && (counts.Store != last.Store || counts.Commits < last.Commits || now.Before(last.At)) {
		// Another database, or a clock set back: what is kept cannot be
		// subtracted from, so start again from the store's newest rows.
		l.expired += len(l.readings)
		l.readings, last = nil, reading{}
		if counts, err = l.counts(ctx, nil); err != nil {
			return rpc.WorkList{}, err
		}
	}
	cpu, peak, usageOK := l.usage()
	current := reading{
		Version: readingVersion, At: now.UTC(), Build: build, Store: counts.Store, MarketOpen: marketOpen,
		Commits: counts.Commits, CPUSeconds: last.CPUSeconds + max(0, cpu-l.cpuAtLast),
		StatementFiles: counts.StatementFiles, DatabaseBytes: counts.DatabaseBytes, Cursor: counts.Cursor,
		Documents: make(map[string][3]int64, len(counts.Documents)), Rows: make(map[string][2]int64, len(last.Rows)),
	}
	for _, d := range counts.Documents {
		current.Documents[d.Kind] = [3]int64{d.Documents, d.Saves, d.Bytes}
	}
	maps.Copy(current.Rows, last.Rows)
	for source, rows := range map[string][]corestore.RowWork{rpc.WorkSourceEvent: counts.Events, rpc.WorkSourceObservation: counts.Observations, rpc.WorkSourceStatement: counts.Statements} {
		for _, row := range rows {
			key := source + "/" + row.Type
			sum := current.Rows[key]
			current.Rows[key] = [2]int64{sum[0] + row.Rows, sum[1] + row.Bytes}
		}
	}
	list := l.list(current, usageOK)
	list.LogBytes, list.UnusedBytes = counts.LogBytes, counts.UnusedBytes
	list.PeakMemoryBytes = peak
	sample := []metrics.Sample{{Name: heapMetric}}
	if metrics.Read(sample); sample[0].Value.Kind() == metrics.KindUint64 {
		list.HeapBytes = int64(sample[0].Value.Uint64())
	}
	l.noteDiskReport(&list, now)
	if !record {
		return list, nil
	}
	before := len(l.readings)
	l.keep(current, now)
	l.cpuAtLast = cpu
	l.expired += before + 1 - len(l.readings)
	return list, l.persist(current)
}

// persist adds the reading to the file, or writes the file anew once enough
// of its lines have expired.
func (l *Log) persist(current reading) error {
	if _, err := os.Stat(l.path); l.expired >= rewriteAfter || errors.Is(err, fs.ErrNotExist) {
		var buf bytes.Buffer
		for _, r := range l.readings {
			line, err := json.Marshal(r)
			if err != nil {
				return err
			}
			buf.Write(line)
			buf.WriteByte('\n')
		}
		if err := stateio.WritePrivateStateAtomic(l.path, buf.Bytes()); err != nil {
			return err
		}
		l.expired = 0
		return nil
	}
	line, err := json.Marshal(current)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

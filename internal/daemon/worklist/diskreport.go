// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package worklist

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// macOS files a report when a program writes more to disk in 24 hours than
// the system allows it, and tells nobody: the report is a file in a log
// folder. The work list reads that folder, so the notice reaches the reader
// of canary status. The allowance is the system's, so no limit is chosen here.

// diskReportWindow is how long a report counts: the period the system's
// allowance is measured over.
const diskReportWindow = 24 * time.Hour

// DefaultDiskReportDir is where the operating system files its disk-write
// reports; empty where it files none.
func DefaultDiskReportDir() string {
	if runtime.GOOS == "darwin" {
		return "/Library/Logs/DiagnosticReports"
	}
	return ""
}

var diskReportWrites = regexp.MustCompile(`^([0-9.]+) MB .*? over ([0-9]+) seconds`)

// latestDiskWriteReport returns the newest disk-write report the system filed
// for command since the given time, or nil. A file that cannot be read, or
// that reports something else, is passed over.
func latestDiskWriteReport(dir, command string, since time.Time) *rpc.DiskWriteReport {
	if dir == "" || command == "" {
		return nil
	}
	paths, err := filepath.Glob(filepath.Join(dir, command+"_*.diag"))
	if err != nil {
		return nil
	}
	var newest *rpc.DiskWriteReport
	for _, path := range paths {
		if report := readDiskWriteReport(path, command); report != nil && !report.At.Before(since) && (newest == nil || report.At.After(newest.At)) {
			newest = report
		}
	}
	return newest
}

// readDiskWriteReport reads the head of one report: whose it is, what it is
// about, when the measured period ended and how much was written in it.
func readDiskWriteReport(path, command string) *rpc.DiskWriteReport {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	fields := map[string]string{}
	scanner := bufio.NewScanner(f)
	for lines := 0; lines < 40 && scanner.Scan(); lines++ {
		if key, value, ok := strings.Cut(scanner.Text(), ":"); ok {
			fields[key] = strings.TrimSpace(value)
		}
	}
	if fields["Command"] != command || fields["Event"] != "disk writes" {
		return nil
	}
	at, err := time.Parse("2006-01-02 15:04:05.000 -0700", fields["End time"])
	if err != nil {
		return nil
	}
	m := diskReportWrites.FindStringSubmatch(fields["Writes"])
	if m == nil {
		return nil
	}
	megabytes, errMB := strconv.ParseFloat(m[1], 64)
	seconds, errSeconds := strconv.ParseInt(m[2], 10, 64)
	if errMB != nil || errSeconds != nil {
		return nil
	}
	return &rpc.DiskWriteReport{At: at.UTC(), Megabytes: megabytes, Seconds: seconds}
}

// WatchDiskReports makes the log look in dir for the system's disk-write
// reports about command at every reading.
func (l *Log) WatchDiskReports(dir, command string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reportDir, l.reportCommand = dir, command
}

// DiskWrites is the system's disk-write report of the last 24 hours as the
// last reading found it, or nil. It reads no file.
func (l *Log) DiskWrites(now time.Time) *rpc.DiskWriteReport {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.diskReport == nil || now.Sub(l.diskReport.At) > diskReportWindow {
		return nil
	}
	report := *l.diskReport
	return &report
}

// noteDiskReport looks for a report at a reading and sets beside it what the
// list knows: the payload Canary saved in its day window and the stored type
// that took most of it. The caller holds l.mu.
func (l *Log) noteDiskReport(list *rpc.WorkList, now time.Time) {
	report := latestDiskWriteReport(l.reportDir, l.reportCommand, now.Add(-diskReportWindow))
	if report != nil && list.Day != nil {
		report.DayBytes = list.Day.Bytes.Count
		var most int64
		for _, t := range list.Types {
			if t.Day.Bytes > most {
				most, report.TopSource = t.Day.Bytes, t.Name
			}
		}
	}
	l.diskReport = report
	list.DiskWrites = report
}

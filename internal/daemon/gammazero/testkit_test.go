// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammazero

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// gammaCaptureLog records each line with its level, in the daemon log's form.
type gammaCaptureLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *gammaCaptureLog) Infof(f string, a ...any)  { l.add("INFO", f, a) }
func (l *gammaCaptureLog) Warnf(f string, a ...any)  { l.add("WARN", f, a) }
func (l *gammaCaptureLog) Debugf(f string, a ...any) { l.add("DEBUG", f, a) }
func (l *gammaCaptureLog) add(level, f string, a []any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, "level="+level+" "+fmt.Sprintf(f, a...))
}
func (l *gammaCaptureLog) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// testDeps stands in for a daemon without a gateway: nothing is held, no
// outage is open and log receives every line.
func testDeps(t *testing.T, log *gammaCaptureLog) Deps {
	return Deps{
		Lifetime:  t.Context,
		Now:       time.Now,
		Connector: func(string) *ibkrlib.Connector { return nil },
		HoldUnderlying: func(context.Context, string) (func(), error) {
			return func() {}, nil
		},
		PrevClose:  func(string, time.Time) float64 { return 0 },
		OutageOwns: func(string) bool { return false },
		Published:  func(string) {},
		Infof:      log.Infof,
		Warnf:      log.Warnf,
		Debugf:     log.Debugf,
	}
}

func privateTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

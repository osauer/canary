// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// The work comparison runs the previous build and the candidate side by side
// on the simulator, each on a store of its own, through one scripted day: a
// busy stretch with the market open (prices move, a waiting order's status
// comes in again and again, a client reads the account and opens charts) and
// a quiet stretch with the market closed and nothing to do but keep those
// charts current. Then it reads what each build saved, per stored type, from
// its stopped store, and what its process used.
//
// The counters are the store's own (the commit number, each document's
// revision, the rows of the append-only tables), so a build that knows
// nothing of this comparison is measured like any other. Only the split of
// the quiet stretch by type comes from the daemon's work list, because the
// stopped store no longer says when a save happened.
//
// What moved between the two builds is a report. The candidate's quiet
// stretch is also held to a limit per stored type (limits.go), and what it
// writes to disk over the whole script to a budget (diskbudget.go). Those fail
// the run: waste both builds share shows in no comparison.
//
// What it does not show: work on an interval longer than the run (a daily
// chart is read again after an hour), anything the simulator switches off (the public calendar and macro sources), and a
// store that has grown for months.

// syna is the simulated book's stock the script trades and moves.
const (
	synaConID = "900001"
	synaPrice = 50.0
)

// chartRequests are the charts a client opens in the busy stretch; the daemon
// then keeps each current for a day. The Hong Kong stock is one the daemon's
// US calendar does not cover, so its five-minute chart is read again every
// five minutes with its market shut, and no read brings a new bar. The future
// trades around the clock on weekdays: its next read brings a bar that has
// to wait for its save.
func chartRequests(now time.Time) ([]rpc.MarketHistoryParams, error) {
	stock := rpc.ContractParams{Symbol: chartSymbol, SecType: "STK", Exchange: "SEHK", Currency: "HKD"}
	book := twssim.FuturesBook(now)
	conID, ok := book.FutureConID("MES", 0)
	month, listed := book.Contract(conID)
	if !ok || !listed {
		return nil, errors.New("the simulator lists no future to chart")
	}
	future := rpc.ContractParams{ConID: conID, Symbol: month.Symbol, SecType: month.SecType, Exchange: month.Exchange, Currency: month.Currency, Expiry: month.Expiry}
	return []rpc.MarketHistoryParams{
		{Contract: stock, Range: "1D"},
		{Contract: stock, Range: "1Y"},
		{Contract: future, Range: "1D"},
	}, nil
}

// chartSymbol is the Hong Kong stock of [chartRequests].
const chartSymbol = "SYNH"

// workMeters is what one build saved and used over the script.
type workMeters struct {
	label       string
	commits     [2]int64 // after the start and the busy stretch, and at the end
	types       map[string][2]int64
	quiet       map[string]int64 // saves and rows of the quiet stretch; nil from a build without a work list
	chartReads  int              // how often the daemon read chartSymbol's five-minute bars in the quiet stretch
	databaseKB  int64
	cpu         time.Duration
	peakMemoryK int64
	// disk is the bytes macOS charged to the process as written: after the
	// start and the busy stretch, at the end of the quiet one, and when the
	// process had ended. Only the last is judged (diskbudget.go); diskErr says
	// why there is none.
	disk    [3]int64
	diskErr error
}

// workRuns is how often each build goes through the script. A stored type
// counts as moved only when all of one build's runs lie outside all of the
// other's, by more than either build varies with itself; with three runs
// each, two builds that do the same thing are told apart by chance in at
// most one comparison in ten.
const workRuns = 3

// workBusy and workQuiet are how long the script's two stretches last. The
// limits on the quiet one are counts over exactly this script.
//
// The quiet one holds the five-minute regime snapshot, about four minutes
// after the start, and the next read of a followed intraday chart, five to
// seven minutes after the chart was asked for: it is due after five, the
// worker takes a series up every half minute or every other one, and until a
// minute has passed it gets the answer of its last turn. Asked for as the
// busy stretch begins, the chart is read half a minute before the quiet one
// ends at the latest.
const (
	workBusy  = 3 * time.Minute
	workQuiet = 4*time.Minute + 30*time.Second
)

// workSessions are the sessions the script starts with, set before the daemon
// is. A market left out would follow the official calendar, and what the
// daemon reads at its start, before the script's first command, would follow
// the hour of the run: with the options market really open, the daemon left
// Cboe's VIX3M close to be read, and saved, in the quiet stretch. Hong Kong
// is shut, as it is in New York's day, so its chart gets no new bar.
const workSessions = "us_equity open, us_options open, hk_hkex closed, de_xetra closed, uk_lse closed"

// workLead is more than the script needs before its busy stretch begins.
const workLead = 3 * time.Minute

// untilNewDay is how long to wait so that no run of the script crosses
// midnight UTC: zero, or the time to it. The daemon counts days in UTC where
// it saves once a day (the day's first account reading, the mark of a filled
// proposal, a daily series turned a day older), and in a run across midnight
// those saves would fall into the quiet stretch.
func untilNewDay(now time.Time, run time.Duration) time.Duration {
	if wait := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour).Sub(now); wait <= run {
		return wait
	}
	return 0
}

// workProcesses are the comparison's daemons; a gate cut short kills them.
var workProcesses [2 * workRuns]atomic.Pointer[os.Process]

func runWork(previous, candidate string, busy, quiet time.Duration, raw string, keep bool) error {
	// A file that cannot be read fails here, not after the runs.
	limits, err := parseQuietLimits(quietLimitsFile)
	if err != nil {
		return err
	}
	budget, err := parseDiskBudget(diskBudgetFile)
	if err != nil {
		return err
	}
	previous, err = previousRevision(previous, candidate)
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp("/tmp", "wc-")
	if err != nil {
		return err
	}
	scratch.Store(&root)
	if !keep {
		defer os.RemoveAll(root)
	}
	candLabel := "the working tree"
	if candidate != "" {
		candLabel = candidate
	}
	bins := [2]string{}
	for i, rev := range []string{previous, candidate} {
		if bins[i], err = build(rev, filepath.Join(root, []string{"prev", "cand"}[i]), true); err != nil {
			return fmt.Errorf("build %s: %w", cmp.Or(rev, candLabel), err)
		}
	}
	fmt.Printf("work-compare: previous %s, candidate %s, %d runs each side by side, %s busy and %s quiet\n", previous, candLabel, workRuns, busy, quiet)
	if wait := untilNewDay(time.Now(), workLead+busy+quiet); wait > 0 {
		fmt.Printf("work-compare: waiting %s, so that the date in UTC does not change during the runs\n", wait.Round(time.Second))
		time.Sleep(wait + time.Second)
	}
	var meters [2][workRuns]workMeters
	var errs [2 * workRuns]error
	var wg sync.WaitGroup
	for i := range meters {
		for run := range workRuns {
			slot := i*workRuns + run
			meters[i][run].label = []string{previous, candLabel}[i]
			wg.Go(func() {
				errs[slot] = workRun(bins[i], filepath.Join(root, fmt.Sprintf("%s%d", []string{"p", "c"}[i], run)), busy, quiet, &workProcesses[slot], &meters[i][run])
			})
		}
	}
	wg.Wait()
	if err := errors.Join(errs[:]...); err != nil {
		return err
	}
	printWork(meters[0][:], meters[1][:])
	if err := writeRawWork(raw, meters); err != nil {
		return err
	}
	if busy != workBusy || quiet != workQuiet {
		fmt.Printf("work-compare: the limits of quiet-limits.txt and disk-budget.txt count for %s busy and %s quiet; this run is not judged\n", workBusy, workQuiet)
		return nil
	}
	found, diskErr := judgeDisk(budget, meters[1][:], diskWritesCounted)
	if diskErr == nil {
		fmt.Println("work-compare:", found)
	}
	return errors.Join(checkQuiet(limits, meters[0][:], meters[1][:]), diskErr)
}

// writeRawWork keeps every run's counts in a file, for a reader who wants to
// judge the marking rule on the runs themselves.
func writeRawWork(path string, meters [2][workRuns]workMeters) error {
	if path == "" {
		return nil
	}
	type run struct {
		Build   string           `json:"build"`
		Commits [2]int64         `json:"commits"`
		Types   map[string]int64 `json:"types"`
		Quiet   map[string]int64 `json:"quiet,omitempty"`
		Charts  int              `json:"quiet_chart_reads"`
		Disk    [3]int64         `json:"disk_written_bytes"`
	}
	var runs []run
	for _, build := range meters {
		for _, m := range build {
			r := run{Build: m.label, Commits: m.commits, Types: map[string]int64{}, Quiet: m.quiet, Charts: m.chartReads, Disk: m.disk}
			for name, v := range m.types {
				r.Types[name] = v[0]
			}
			runs = append(runs, r)
		}
	}
	out, err := json.MarshalIndent(runs, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o600)
}

// workRun drives one build through the script and reads its meters.
func workRun(bin, stack string, busy, quiet time.Duration, slot *atomic.Pointer[os.Process], out *workMeters) error {
	var stderr bytes.Buffer
	cmd := exec.Command(bin, "-dir", stack, "-session", workSessions)
	var stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// The stack runs in a home of its own, like the CLI it is driven with.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + filepath.Join(stack, "operator")}
	if err := cmd.Start(); err != nil {
		return err
	}
	slot.Store(cmd.Process)
	defer slot.Store(nil)
	exited := make(chan struct{})
	var waitErr error
	go func() {
		// Before the process is reaped, or its counter is gone.
		out.disk[2], out.diskErr = diskWritesAtExit(cmd.Process.Pid)
		waitErr = cmd.Wait()
		close(exited)
	}()
	stop := func() error {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
			return waitErr
		case <-time.After(stopTimeout):
			_ = cmd.Process.Kill()
			<-exited
			return fmt.Errorf("killed, because it did not stop within %s", stopTimeout)
		}
	}
	fail := func(err error) error {
		_ = stop()
		return fmt.Errorf("%s: %w (%s)", out.label, err, lastLine(stderr.String()))
	}
	socket := filepath.Join(stack, "ibkr.sock")
	if err := awaitServing(socket, exited); err != nil {
		return fail(err)
	}
	ctl := func(args ...string) error {
		if msg, err := exec.Command(bin, append([]string{"ctl", "-dir", stack}, args...)...).CombinedOutput(); err != nil {
			return fmt.Errorf("ctl %s: %v: %s", strings.Join(args, " "), err, bytes.TrimSpace(msg))
		}
		return nil
	}
	head := filepath.Join(stack, filepath.FromSlash(storePath)+".head")
	var err error

	// Busy: the market is open. One order fills at once and one waits below
	// the market; a hand order from TWS waits beside it. The price moves
	// every 5 seconds, the broker repeats the waiting orders' status every
	// 15 and a client reads the account.
	cli := workCLI{bin: filepath.Join(filepath.Dir(bin), "canary"), env: stackEnv(stdout.String())}
	if err := errors.Join(cli.buy("51"), cli.buy("45"), ctl("outside-order", synaConID, "BUY", "10", "44")); err != nil {
		return fail(err)
	}
	// Once, as the stretch begins, so that the next read falls into the quiet
	// one (workBusy).
	if err := openCharts(socket); err != nil {
		return fail(err)
	}
	for tick, end := 0, time.Now().Add(busy); time.Now().Before(end); tick++ {
		if err := ctl("quote", "SYNA", strconv.FormatFloat(synaPrice+float64(tick%7)*0.05, 'f', 2, 64)); err != nil {
			return fail(err)
		}
		if tick%3 == 0 {
			if err := errors.Join(ctl("churn", "1"), clientReads(socket)); err != nil {
				return fail(err)
			}
		}
		select {
		case <-exited:
			return fmt.Errorf("%s: the daemon exited during the busy stretch (%v): %s", out.label, waitErr, lastLine(stderr.String()))
		case <-time.After(5 * time.Second):
		}
	}
	if out.commits[0], err = commitNumber(head); err != nil {
		return fail(err)
	}
	before, err := workSoFar(socket)
	if err != nil {
		return fail(err)
	}
	// A reading that fails here fails at the end too, where it counts.
	out.disk[0], _, _ = diskWrites(cmd.Process.Pid)

	// Quiet: the markets are closed, the price stands still and nobody asks.
	if err := errors.Join(ctl("session", "us_equity", "closed"), ctl("session", "us_options", "closed"), ctl("feed", "SYNA", "corrected-frozen")); err != nil {
		return fail(err)
	}
	quietFrom := time.Now()
	select {
	case <-exited:
		return fmt.Errorf("%s: the daemon exited during the quiet stretch (%v): %s", out.label, waitErr, lastLine(stderr.String()))
	case <-time.After(quiet):
	}
	if out.commits[1], err = commitNumber(head); err != nil {
		return fail(err)
	}
	after, err := workSoFar(socket)
	if err != nil {
		return fail(err)
	}
	out.quiet = quietWork(before, after)
	quietTo := time.Now()
	out.disk[1], _, _ = diskWrites(cmd.Process.Pid)
	// A daemon that did not stop in order left its log where it was, so what
	// it wrote is less than the script's work, and is not judged.
	if err := stop(); err != nil {
		out.diskErr = fmt.Errorf("a daemon did not stop in order: %w (%s)", err, lastLine(stderr.String()))
	}
	frames, err := os.Open(filepath.Join(stack, "twssim-frames.jsonl"))
	if err != nil {
		return err
	}
	defer frames.Close()
	if out.chartReads, err = countChartReads(frames, quietFrom, quietTo); err != nil {
		return err
	}
	if state := cmd.ProcessState; state != nil {
		out.cpu = state.UserTime() + state.SystemTime()
		if ru, ok := state.SysUsage().(*syscall.Rusage); ok {
			out.peakMemoryK = int64(ru.Maxrss)
			if ru.Maxrss > 1<<24 { // bytes on macOS, kilobytes elsewhere
				out.peakMemoryK = int64(ru.Maxrss) / 1024
			}
		}
	}
	return readStoredWork(filepath.Join(stack, filepath.FromSlash(storePath)), out)
}

// awaitServing waits until the daemon answers a status request.
func awaitServing(socket string, exited <-chan struct{}) error {
	var last error
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		select {
		case <-exited:
			return errors.New("the daemon exited before it served")
		default:
		}
		if last = clientReads(socket); last == nil {
			return nil
		}
	}
	return fmt.Errorf("the daemon did not serve within two minutes: %w", last)
}

// clientReads is what a client asks while the desk is watched: the status,
// the account and the positions.
func clientReads(socket string) error {
	conn, err := dial.Connect(socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var health rpc.HealthResult
	if err := rpc.Call(ctx, conn, api.StatusHealth, rpc.HealthParams{}, &health); err != nil {
		return err
	}
	if !health.Connected {
		return errors.New("the daemon is not connected to the simulator yet")
	}
	var account rpc.AccountResult
	var positions rpc.PositionsResult
	return errors.Join(rpc.Call(ctx, conn, api.AccountSummary, rpc.AccountSummaryParams{}, &account), rpc.Call(ctx, conn, api.PositionsList, rpc.PositionsListParams{}, &positions))
}

// openCharts asks for each of chartRequests as a client that shows a chart
// does.
func openCharts(socket string) error {
	conn, err := dial.Connect(socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	charts, err := chartRequests(time.Now())
	if err != nil {
		return err
	}
	for _, chart := range charts {
		var history rpc.MarketHistoryResult
		if err := rpc.Call(ctx, conn, api.MarketHistory, chart, &history); err != nil {
			return fmt.Errorf("chart %s %s: %w", chart.Contract.Symbol, chart.Range, err)
		}
	}
	return nil
}

// countChartReads counts the requests for chartSymbol's five-minute bars
// among the frames the simulator recorded from one time to another.
func countChartReads(frames io.Reader, from, to time.Time) (int, error) {
	reads := 0
	for dec := json.NewDecoder(frames); ; {
		var frame struct {
			At     time.Time
			Name   string
			Fields []string
		}
		if err := dec.Decode(&frame); errors.Is(err, io.EOF) {
			return reads, nil
		} else if err != nil {
			return 0, fmt.Errorf("read the simulator's frames: %w", err)
		}
		if frame.Name == "reqHistoricalData" && !frame.At.Before(from) && !frame.At.After(to) &&
			slices.Contains(frame.Fields, chartSymbol) && slices.Contains(frame.Fields, "5 mins") {
			reads++
		}
	}
}

// workSoFar asks the daemon's own work list what it has saved per stored type
// since its first reading, taken at the start. It answers nil for a build
// that keeps no list. The store cannot be read from outside while the daemon
// runs, and the stopped store no longer says in which stretch a save fell.
func workSoFar(socket string) (map[string]int64, error) {
	conn, err := dial.Connect(socket)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var health rpc.HealthResult
	if err := rpc.Call(ctx, conn, api.StatusHealth, rpc.HealthParams{Work: true}, &health); err != nil {
		return nil, fmt.Errorf("read the work list: %w", err)
	}
	if health.Work == nil || health.Work.Day == nil {
		return nil, nil
	}
	saved := map[string]int64{}
	for _, t := range health.Work.Types {
		saved[workTypeName(t)] = t.Day.Count
	}
	return saved, nil
}

// workTypeName names a type as readStoredWork does.
func workTypeName(t rpc.WorkType) string {
	switch t.Source {
	case rpc.WorkSourceDocument:
		return t.Name
	case rpc.WorkSourceObservation:
		return t.Name + " (record)"
	}
	return t.Name + " (" + t.Source + ")"
}

// quietWork is what was saved between two readings of the work list, the
// types that saved nothing left out; nil when either reading is missing.
func quietWork(before, after map[string]int64) map[string]int64 {
	if before == nil || after == nil {
		return nil
	}
	saved := map[string]int64{}
	for name, n := range after {
		if n > before[name] {
			saved[name] = n - before[name]
		}
	}
	return saved
}

// commitNumber reads the store's commit counter from the watermark file the
// daemon keeps beside it; the store itself is locked while the daemon runs.
// Newer builds keep two records in the file and write them in turn, so the
// higher number counts.
func commitNumber(head string) (int64, error) {
	raw, err := os.ReadFile(head)
	if err != nil {
		return 0, fmt.Errorf("read the commit counter: %w", err)
	}
	type record struct {
		Head struct{ HeadGeneration int64 } `json:"head"`
	}
	var file struct {
		record
		Second record `json:"second"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return 0, fmt.Errorf("read the commit counter: %w", err)
	}
	return max(file.Head.HeadGeneration, file.Second.Head.HeadGeneration), nil
}

// readStoredWork counts what a stopped store holds per type: a document
// type's saves (the sum of its revisions) and bytes, and the rows and bytes
// of each event and observation type.
func readStoredWork(path string, out *workMeters) error {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return err
	}
	defer db.Close()
	out.types = map[string][2]int64{}
	for _, q := range []string{
		`SELECT kind, sum(revision), sum(length(document_json)) FROM state_documents GROUP BY kind`,
		`SELECT event_type || ' (event)', count(*), sum(length(payload_json)) FROM event_log GROUP BY event_type`,
		`SELECT kind || ' (record)', count(*), sum(length(payload)) FROM observations GROUP BY kind`,
	} {
		rows, err := db.Query(q)
		if err != nil {
			return fmt.Errorf("%s: read the stored work: %w", out.label, err)
		}
		for rows.Next() {
			var name string
			var n, bytes int64
			if err := rows.Scan(&name, &n, &bytes); err != nil {
				rows.Close()
				return err
			}
			out.types[name] = [2]int64{n, bytes}
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	if info, err := os.Stat(path); err == nil {
		out.databaseKB = info.Size() / 1024
	}
	return nil
}

// printWork sets the two builds' meters side by side, each as the range its
// runs gave, and lists every stored type that moved, the largest move first.
// Processor time, memory and the writes macOS counts are printed and never
// marked: they vary with the machine, and the last has a budget of its own.
func printWork(prev, cand []workMeters) {
	span := func(runs []workMeters, of func(workMeters) int64) (lo, hi int64) {
		lo, hi = of(runs[0]), of(runs[0])
		for _, r := range runs[1:] {
			lo, hi = min(lo, of(r)), max(hi, of(r))
		}
		return lo, hi
	}
	show := func(lo, hi int64) string {
		if lo == hi {
			return strconv.FormatInt(lo, 10)
		}
		return fmt.Sprintf("%d-%d", lo, hi)
	}
	// moved reports how far apart the two builds' ranges lie, when the gap is
	// wider than either range; zero otherwise.
	moved := func(of func(workMeters) int64) (gap int64, text string) {
		pl, ph := span(prev, of)
		cl, ch := span(cand, of)
		text = fmt.Sprintf("%12s %12s", show(pl, ph), show(cl, ch))
		switch widest := max(ph-pl, ch-cl); {
		case cl > ph && cl-ph > widest:
			return cl - ph, text + "  MORE"
		case ch < pl && pl-ch > widest:
			return pl - ch, text + "  less"
		}
		return 0, text
	}
	fmt.Printf("work-compare:   %-44s %12s %12s\n", "", "previous", "candidate")
	for _, m := range []struct {
		name string
		of   func(workMeters) int64
	}{
		{"saves, start and busy stretch", func(m workMeters) int64 { return m.commits[0] }},
		{"saves, quiet stretch", func(m workMeters) int64 { return m.commits[1] - m.commits[0] }},
		{"database, KB", func(m workMeters) int64 { return m.databaseKB }},
	} {
		_, text := moved(m.of)
		fmt.Printf("work-compare:   %-44s %s\n", m.name, text)
	}
	type meter struct {
		name string
		of   func(workMeters) int64
	}
	unmarked := []meter{
		{"processor time, ms (not marked)", func(m workMeters) int64 { return m.cpu.Milliseconds() }},
		{"peak memory, MB (not marked)", func(m workMeters) int64 { return m.peakMemoryK / 1024 }},
	}
	if diskWritesCounted {
		unmarked = append(unmarked,
			meter{"disk writes, start and busy, KB (not marked)", func(m workMeters) int64 { return m.disk[0] / 1000 }},
			meter{"disk writes, quiet, KB (not marked)", func(m workMeters) int64 { return (m.disk[1] - m.disk[0]) / 1000 }},
			meter{"disk writes, with the stop, KB (not marked)", func(m workMeters) int64 { return m.disk[2] / 1000 }})
	}
	for _, m := range unmarked {
		pl, ph := span(prev, m.of)
		cl, ch := span(cand, m.of)
		fmt.Printf("work-compare:   %-44s %12s %12s\n", m.name, show(pl, ph), show(cl, ch))
	}
	names := map[string]bool{}
	for _, runs := range [][]workMeters{prev, cand} {
		for _, r := range runs {
			for name := range r.types {
				names[name] = true
			}
		}
	}
	type line struct {
		gap  int64
		text string
	}
	var lines []line
	for name := range names {
		if gap, text := moved(func(m workMeters) int64 { return m.types[name][0] }); gap > 0 {
			lines = append(lines, line{gap, fmt.Sprintf("work-compare:   %-44s %s", name, text)})
		}
	}
	slices.SortFunc(lines, func(a, b line) int { return cmp.Or(cmp.Compare(b.gap, a.gap), cmp.Compare(a.text, b.text)) })
	fmt.Printf("work-compare: %d of %d stored types moved in saves or rows:\n", len(lines), len(names))
	for _, l := range lines {
		fmt.Println(l.text)
	}
}

// previousRevision is the previous release: the nearest tag before the
// candidate, as the store gate reads it.
func previousRevision(previous, candidate string) (string, error) {
	if previous != "" {
		return previous, nil
	}
	from := cmp.Or(candidate, "HEAD")
	if exec.Command("git", "describe", "--tags", "--exact-match", "--match", "v[0-9]*", from).Run() == nil {
		from += "^"
	}
	out, err := exec.Command("git", "describe", "--tags", "--abbrev=0", "--match", "v[0-9]*", from).Output()
	if err != nil {
		return "", fmt.Errorf("find the previous release tag: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// workCLI is a build's own command-line client, run in the stack's
// environment and no other, as a script or an assistant runs it.
type workCLI struct {
	bin string
	env []string
}

// stackEnv reads the environment the simulator prints for its stack.
func stackEnv(printed string) []string {
	env := []string{"PATH=/usr/bin:/bin"}
	for line := range strings.SplitSeq(printed, "\n") {
		if rest, ok := strings.CutPrefix(line, "export "); ok {
			if key, value, ok := strings.Cut(rest, "="); ok {
				if unquoted, err := strconv.Unquote(value); err == nil {
					env = append(env, key+"="+unquoted)
				}
			}
		}
	}
	return env
}

// buy reviews a buy of ten SYNA at limit and sends it to the simulated
// broker. The review is asked again until the daemon can size it: the
// account arrives after the start.
func (c workCLI) buy(limit string) error {
	run := func(args ...string) ([]byte, error) {
		cmd := exec.Command(c.bin, args...)
		cmd.Env = c.env
		out, err := cmd.Output()
		if err != nil {
			return out, fmt.Errorf("%s: %v: %s", strings.Join(args, " "), err, bytes.TrimSpace(out))
		}
		return out, nil
	}
	var preview struct {
		PreviewToken   string `json:"preview_token"`
		SubmitEligible bool   `json:"submit_eligible"`
	}
	var last error
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		out, err := run("order", "preview", "buy", "SYNA", "10", "--limit", limit, "--json")
		if last = err; err == nil {
			if last = json.Unmarshal(out, &preview); last == nil && preview.SubmitEligible && preview.PreviewToken != "" {
				_, err := run("order", "place", "--preview-token", preview.PreviewToken, "--json")
				return err
			}
			last = errors.New("the review cannot be sent yet")
		}
	}
	return fmt.Errorf("no order sent at %s: %w", limit, last)
}

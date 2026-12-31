// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Store-compat is the store-compatibility gate: a daemon must start on
// the store the previous build wrote, and the previous build must start on
// the store the candidate wrote, or an install cannot be rolled back.
//
// It builds canary-sim (the real daemon against the TWS simulator, in one
// directory of its own, no gateway and no public site) from the previous
// build (the nearest v* tag, or -previous) and from the candidate (the
// working tree, or -candidate), and runs four phases on one state
// directory:
//
//  1. the previous build writes the store and publishes the regime;
//  2. the candidate starts on it, serves the regime and runs until it has
//     published a snapshot of its own, which the gate reads off the stopped
//     store as an advanced revision of regime_snapshot.current.v1;
//  3. the previous build starts on the store the candidate wrote and serves
//     the regime again;
//  4. the candidate starts once more on what the previous build left, the
//     watermark beside the store included.
//
// A schema bump has no phase 3 or 4 on the upgraded store: the previous build
// refuses a newer schema, so the upgrade is one-way. The gate proves the way
// back that is left instead: the previous build refuses cleanly, and it
// starts and serves on the backup the upgrade took. An upgrade that removed
// rows keeps no such backup; it must leave a checked copy of the new store and
// a receipt. The fixture's store holds nothing an upgrade removes, so that
// second case is proven by the check's own test and never seen here. What an
// upgrade removes from a fuller store is therefore read from the migrations:
// one that removes rows does not run without saying what leaves
// (corestore.RowRemovals), and the gate prints that for the changelog.
//
// A phase fails with the daemon's own error line. The candidate's run takes
// the regime cache's five-minute freshness; a candidate that only started
// has written nothing a rollback would meet, so the gate fails rather than
// pass on it.
//
// Why it exists: a build that changed how a regime projection is derived
// from the persisted snapshot refused every start on the live store (start:
// attach regime snapshot authority: reconcile regime snapshot projections:
// regime streak projection content mismatch), behind green unit tests; the
// fixed build wrote a snapshot field the previous build's reader refused, so
// it could not be rolled back.
//
// What it does not prove: the store is the simulator fixture's, not the
// operator's. A document only the live daemon writes is outside it.
//
// Usage:
//
//	go run ./internal/cmd/store-compat [-previous REV] [-candidate REV] [-keep]
//
// With -work it runs no store check. It reports what the two builds save and
// use over one scripted day instead (work.go), and fails when the candidate
// saves more than quiet-limits.txt allows while nothing happens (limits.go) or
// writes more to disk than disk-budget.txt allows (diskbudget.go):
//
//	go run ./internal/cmd/store-compat -work [-previous REV] [-candidate REV] [-busy 3m] [-quiet 4m30s] [-raw FILE]
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"

	_ "modernc.org/sqlite" // reads the stopped daemon's store
)

const (
	// phaseTimeout covers the regime cache's five-minute freshness: a daemon
	// started on a fresh stored snapshot publishes its own once it lapses.
	phaseTimeout = 8 * time.Minute
	stopTimeout  = 30 * time.Second
	// gateTimeout bounds the whole gate, the two builds included.
	gateTimeout = 25 * time.Minute
	// storePath is the daemon's store inside a canary-sim stack.
	storePath = "state/ibkr/daemon.db"
	// simulatorPkg is the simulator's package, laid over a revision's tree.
	simulatorPkg = "pkg/ibkr/twssim"
	// simulatedCalendar is the calendar's simulated sessions, which only
	// canary-sim installs; laid over a revision's tree with the simulator.
	simulatedCalendar = "internal/marketcal/simulated.go"
	// stackProgram is canary-sim itself, laid over a revision's tree too:
	// only the daemon it runs is the revision's own.
	stackProgram = "cmd/canary-sim"
)

func main() {
	previous := flag.String("previous", "", "the previous build's revision (default: the nearest v* tag of HEAD; before an install, the running build's commit)")
	candidate := flag.String("candidate", "", "the candidate's revision (default: the working tree)")
	keep := flag.Bool("keep", false, "keep the scratch directory")
	work := flag.Bool("work", false, "compare what the two builds save and use over one scripted day, each on a store of its own, and run no store check")
	busy := flag.Duration("busy", workBusy, "with -work: how long the market is open and busy; the limits are judged at the default only")
	quiet := flag.Duration("quiet", workQuiet, "with -work: how long the market is closed and quiet; the limits are judged at the default only")
	raw := flag.String("raw", "", "with -work: also write every run's counts to this file as JSON")
	flag.Parse()
	// A gate that is cut short leaves no daemon running and no scratch
	// directory behind.
	abandon := func(why string) {
		if p := running.Load(); p != nil {
			_ = p.Kill()
		}
		for i := range workProcesses {
			if p := workProcesses[i].Load(); p != nil {
				_ = p.Kill()
			}
		}
		if root := scratch.Load(); root != nil && !*keep {
			_ = os.RemoveAll(*root)
		}
		fmt.Fprintln(os.Stderr, "store-compat: FAIL:", why)
		os.Exit(1)
	}
	time.AfterFunc(gateTimeout, func() { abandon(fmt.Sprintf("the gate ran past %s", gateTimeout)) })
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() { abandon(fmt.Sprintf("stopped by %s", <-signals)) }()
	if *work {
		if err := runWork(*previous, *candidate, *busy, *quiet, *raw, *keep); err != nil {
			fmt.Fprintln(os.Stderr, "work-compare: FAIL:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(*previous, *candidate, *keep); err != nil {
		fmt.Fprintln(os.Stderr, "store-compat: FAIL:", err)
		os.Exit(1)
	}
}

// running is the daemon a phase has started and scratch the gate's
// directory; a gate cut short kills the one and removes the other.
var (
	running atomic.Pointer[os.Process]
	scratch atomic.Pointer[string]
)

func run(previous, candidate string, keep bool) error {
	if previous == "" {
		// The previous release is the nearest tag before the candidate: at a
		// commit that carries a tag itself, the one before it, or the gate
		// would run a build against itself.
		from := "HEAD"
		if candidate != "" {
			from = candidate
		}
		if exec.Command("git", "describe", "--tags", "--exact-match", "--match", "v[0-9]*", from).Run() == nil {
			from += "^"
		}
		out, err := exec.Command("git", "describe", "--tags", "--abbrev=0", "--match", "v[0-9]*", from).Output()
		if err != nil {
			return fmt.Errorf("find the previous release tag: %w", err)
		}
		previous = strings.TrimSpace(string(out))
	}
	same, err := sameCommit(previous, candidate)
	if err != nil {
		return err
	}
	if same {
		return fmt.Errorf("previous %s and candidate %s are one commit: the gate would run a build against itself", previous, candidate)
	}
	// /tmp, not TMPDIR: a Unix socket path is limited to about 100 bytes.
	root, err := os.MkdirTemp("/tmp", "sc-")
	if err != nil {
		return err
	}
	scratch.Store(&root)
	if !keep {
		defer os.RemoveAll(root)
	}
	prevBin, err := build(previous, filepath.Join(root, "prev"), false)
	if err != nil {
		return fmt.Errorf("build %s: %w", previous, err)
	}
	candLabel := "the working tree"
	if candidate != "" {
		candLabel = candidate
	}
	candBin, err := build(candidate, filepath.Join(root, "cand"), false)
	if err != nil {
		return fmt.Errorf("build %s: %w", candLabel, err)
	}
	stack := filepath.Join(root, "s")
	book := filepath.Join(root, "book.json")
	if err := os.WriteFile(book, []byte(fixtureBook), 0o600); err != nil {
		return err
	}
	fmt.Printf("store-compat: previous %s, candidate %s\n", previous, candLabel)

	_, err = phase(prevBin, stack, book, "previous writes the store", true, true)
	if err != nil {
		return fmt.Errorf("previous writes the store (%s): %w", previous, err)
	}
	written, err := snapshotRevision(stack)
	if err != nil {
		return fmt.Errorf("previous writes the store (%s): %w", previous, err)
	}
	prevSchema, err := schemaVersion(stack)
	if err != nil {
		return fmt.Errorf("previous schema version (%s): %w", previous, err)
	}
	if _, err := phase(candBin, stack, book, "candidate starts on it", true, false); err != nil {
		return fmt.Errorf("candidate (%s) on the store %s wrote: %w", candLabel, previous, err)
	}
	rewritten, err := snapshotRevision(stack)
	if err != nil {
		return fmt.Errorf("candidate (%s): %w", candLabel, err)
	}
	if rewritten <= written {
		return fmt.Errorf("candidate (%s) served a regime of its own but the stored snapshot stayed at revision %d: it wrote nothing for the rollback to meet", candLabel, written)
	}
	candSchema, err := schemaVersion(stack)
	if err != nil {
		return fmt.Errorf("candidate schema version (%s): %w", candLabel, err)
	}
	fmt.Printf("store-compat: the candidate took the stored regime snapshot from revision %d to %d (schema v%d -> v%d)\n", written, rewritten, prevSchema, candSchema)
	if candSchema > prevSchema {
		start := func(name string) error {
			_, err := phase(prevBin, stack, book, name, false, false)
			return err
		}
		removals, err := corestore.RowRemovals(prevSchema, candSchema)
		if err != nil {
			return fmt.Errorf("run this check from the candidate's own tree: %w", err)
		}
		proven, err := verifyOneWaySchemaUpgrade(start, filepath.Join(stack, filepath.FromSlash(storePath)), previous, candLabel, prevSchema, candSchema, removals)
		if err != nil {
			return err
		}
		fmt.Print(removalNotice(previous, removals))
		fmt.Printf("store-compat: OK, ONE-WAY: schema v%d -> v%d has %s\n", prevSchema, candSchema, proven)
		return nil
	}
	head := filepath.Join(stack, filepath.FromSlash(storePath)+".head")
	left, err := commitNumber(head)
	if err != nil {
		return err
	}
	if _, err := phase(prevBin, stack, book, "previous starts on the candidate's store (rollback)", false, false); err != nil {
		return fmt.Errorf("rollback: %s on the store %s wrote: %w", previous, candLabel, err)
	}
	handed, err := commitNumber(head)
	if err != nil {
		return err
	}
	fmt.Printf("store-compat: the watermark went from commit %d, by the candidate, to %d, by the previous build\n", left, handed)
	if handed < left {
		return fmt.Errorf("the previous build (%s) took the watermark back", previous)
	}
	if _, err := phase(candBin, stack, book, "candidate starts again after the rollback", false, false); err != nil {
		return fmt.Errorf("candidate (%s) on the store %s left after the rollback: %w", candLabel, previous, err)
	}
	fmt.Println("store-compat: OK")
	return nil
}

func schemaVersion(stack string) (int, error) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(stack, filepath.FromSlash(storePath))+"?mode=ro")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return 0, fmt.Errorf("read store schema version: %w", err)
	}
	return version, nil
}

// verifyOneWaySchemaUpgrade proves what is left of a rollback after a schema
// bump and returns it in words. start runs the previous build on the stack and
// reports whether it served.
//
// The previous build must refuse the upgraded store cleanly instead of
// misreading it. Then the upgrade's own backup takes the store's place, with
// everything else in the stack left as it is, and the previous build must
// serve on it. When the upgrade removed rows it retired that backup, so there
// is nothing to start and only what it must leave instead is checked; a
// migration must have declared the removal. removals is what the migrations in
// between declare, whether or not this store held such rows.
//
// Canary has no restore command. The daemon refuses a store older than the
// head recorded beside it, so whoever goes back also sets that record to the
// backup's head, as restoreBackup does, and gives up every write since the
// upgrade. The proof is that the backup is enough for that, not that a user is
// led through it.
func verifyOneWaySchemaUpgrade(start func(name string) error, dbPath, previous, candLabel string, prevSchema, candSchema int, removals []corestore.RowRemoval) (string, error) {
	if err := start("previous refuses the upgraded store"); err == nil {
		return "", fmt.Errorf("%s opened the schema v%d store %s wrote: it must refuse a schema it does not know", previous, candSchema, candLabel)
	} else if !strings.Contains(err.Error(), "future schema version") {
		return "", fmt.Errorf("%s failed on the schema v%d store with an error other than the schema refusal: %w", previous, candSchema, err)
	}
	evidence, err := verifyUpgradeEvidence(dbPath, prevSchema, candSchema)
	if err != nil {
		return "", fmt.Errorf("candidate (%s) upgraded schema v%d -> v%d: %w", candLabel, prevSchema, candSchema, err)
	}
	if evidence.backup == "" {
		if len(removals) == 0 {
			return "", fmt.Errorf("the upgrade from schema v%d to v%d removed rows, and no migration in between declares a removal", prevSchema, candSchema)
		}
		return fmt.Sprintf("no in-place rollback and no way back to %s, because the upgrade deleted the old store's backup and left %s; removed: %s", previous, evidence.left, removed(removals)), nil
	}
	if err := restoreBackup(evidence.backup, dbPath); err != nil {
		return "", fmt.Errorf("put the upgrade's backup in the store's place: %w", err)
	}
	if err := start("previous starts on the upgrade's backup"); err != nil {
		return "", fmt.Errorf("%s does not run on the backup that the upgrade from schema v%d to v%d took, so users would have no way back: %w", previous, prevSchema, candSchema, err)
	}
	where := ""
	if deletesBackup(removals) {
		where = " of a store that held no such rows"
	}
	return fmt.Sprintf("no in-place rollback; %s serves on the upgrade's backup%s; removed: %s", previous, where, removed(removals)), nil
}

func removed(removals []corestore.RowRemoval) string {
	if len(removals) == 0 {
		return "nothing"
	}
	what := make([]string, len(removals))
	for i, removal := range removals {
		what[i] = removal.Removes
	}
	return strings.Join(what, "; ")
}

func deletesBackup(removals []corestore.RowRemoval) bool {
	return slices.ContainsFunc(removals, func(r corestore.RowRemoval) bool { return r.DeletesBackup })
}

// removalNotice is what the author of a release must tell its users, or
// nothing when the upgrade removes no rows.
func removalNotice(previous string, removals []corestore.RowRemoval) string {
	if len(removals) == 0 {
		return ""
	}
	var notice strings.Builder
	notice.WriteString("store-compat: this upgrade removes stored rows; the changelog must say so and quote what leaves:\n")
	for _, removal := range removals {
		fmt.Fprintf(&notice, "store-compat:   schema v%d: %s\n", removal.Version, removal.Removes)
	}
	if deletesBackup(removals) {
		fmt.Fprintf(&notice, "store-compat: a store that holds such rows loses its old backup too, so its user has no way back to them or to %s\n", previous)
	} else {
		notice.WriteString("store-compat: the old rows stay in the backup the upgrade took and nowhere else\n")
	}
	return notice.String()
}

// snapshotRevision reads the stored regime snapshot's revision from the
// stack's store. The daemon holds the store while it runs, so this is read
// between phases.
func snapshotRevision(stack string) (int64, error) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(stack, filepath.FromSlash(storePath))+"?mode=ro")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var revision int64
	if err := db.QueryRow(`SELECT revision FROM state_documents WHERE kind='regime_snapshot.current.v1'`).Scan(&revision); err != nil {
		return 0, fmt.Errorf("read the stored regime snapshot's revision: %w", err)
	}
	return revision, nil
}

// sameCommit reports whether two revisions name one commit; the working
// tree (an empty candidate) is no commit.
func sameCommit(previous, candidate string) (bool, error) {
	if candidate == "" {
		return false, nil
	}
	out, err := exec.Command("git", "rev-parse", previous+"^{commit}", candidate+"^{commit}").Output()
	if err != nil {
		return false, fmt.Errorf("resolve %s and %s: %w", previous, candidate, err)
	}
	revs := strings.Fields(string(out))
	return len(revs) == 2 && revs[0] == revs[1], nil
}

// build compiles canary-sim at rev (the working tree when empty) into dir.
// With trading it also builds the command-line client beside it, both with
// the trading tag, as the work comparison's script needs. When rev is a
// committed revision, compiled binaries are cached by <rev-sha>-<overlay-hash>
// under the repository's common git directory so store-compat and work-compare
// share a single build instead of compiling the previous release repeatedly.
func build(rev, dir string, trading bool) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "canary-sim")
	var cacheDir string
	if rev != "" {
		if cd, err := prevBuildCacheDir(rev, trading); err == nil {
			cacheDir = cd
			if cached := filepath.Join(cacheDir, "canary-sim"); fileExists(cached) && (!trading || fileExists(filepath.Join(cacheDir, "canary"))) {
				if err := copyExecutable(cached, bin); err == nil {
					if !trading || copyExecutable(filepath.Join(cacheDir, "canary"), filepath.Join(dir, "canary")) == nil {
						return bin, nil
					}
				}
			}
		}
	}
	src := "."
	if rev != "" {
		src = filepath.Join(dir, "src")
		if err := os.MkdirAll(src, 0o700); err != nil {
			return "", err
		}
		archive := exec.Command("sh", "-c", `git archive "$1" | tar -x -C "$2"`, "sh", rev, src)
		if out, err := archive.CombinedOutput(); err != nil {
			return "", fmt.Errorf("git archive: %v: %s", err, out)
		}
		// The simulator is the gate's instrument, not the build under test:
		// every build runs against the working tree's, so a revision whose
		// simulator served stale bars at some hours still writes a store
		// with every streak. Only the daemon is the revision's own.
		sim := filepath.Join(src, filepath.FromSlash(simulatorPkg))
		if err := os.RemoveAll(sim); err != nil {
			return "", err
		}
		overlay := exec.Command("cp", "-R", filepath.FromSlash(simulatorPkg), sim)
		if out, err := overlay.CombinedOutput(); err != nil {
			return "", fmt.Errorf("overlay the simulator: %v: %s", err, out)
		}
		// The simulated calendar is the gate's instrument too. v3.47.0's
		// answered every earlier day with the open session's window, so the
		// last real close never read as settled and a build that judges the
		// HYG/SPY row on settled closes stored no streak, at any hour.
		calendar := exec.Command("cp", filepath.FromSlash(simulatedCalendar), filepath.Join(src, filepath.FromSlash(simulatedCalendar)))
		if out, err := calendar.CombinedOutput(); err != nil {
			return "", fmt.Errorf("overlay the simulated calendar: %v: %s", err, out)
		}
		// So is the stack's own program, which takes the session it starts with.
		program := filepath.Join(src, filepath.FromSlash(stackProgram))
		if err := os.RemoveAll(program); err != nil {
			return "", err
		}
		if out, err := exec.Command("cp", "-R", filepath.FromSlash(stackProgram), program).CombinedOutput(); err != nil {
			return "", fmt.Errorf("overlay canary-sim: %v: %s", err, out)
		}
		// Across a module major (v3 to v4) the overlaid files import this
		// tree's module path; the revision's packages answer to its own.
		if err := retargetImports(src, []string{sim, program, filepath.Join(src, filepath.FromSlash(simulatedCalendar))}); err != nil {
			return "", err
		}
	}
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "./cmd/canary-sim")
	if trading {
		cmd = exec.Command("go", "build", "-buildvcs=false", "-tags", "trading", "-o", dir+string(filepath.Separator), "./cmd/canary-sim", "./cmd/canary")
	}
	cmd.Dir = src
	if out, err := cmd.CombinedOutput(); err != nil {
		if rev != "" {
			return "", fmt.Errorf("go build (this tree's pkg/ibkr/twssim, simulated calendar and cmd/canary-sim laid over %s; an API that %s's daemon does not compile against fails here): %v: %s", rev, rev, err, out)
		}
		return "", fmt.Errorf("go build: %v: %s", err, out)
	}
	if cacheDir != "" {
		if err := os.MkdirAll(cacheDir, 0o700); err == nil {
			_ = copyExecutable(bin, filepath.Join(cacheDir, "canary-sim"))
			if trading {
				_ = copyExecutable(filepath.Join(dir, "canary"), filepath.Join(cacheDir, "canary"))
			}
		}
	}
	return bin, nil
}

func prevBuildCacheDir(rev string, trading bool) (string, error) {
	shaOut, err := exec.Command("git", "rev-parse", rev+"^{commit}").Output()
	if err != nil {
		return "", err
	}
	commonOut, err := exec.Command("git", "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, root := range []string{simulatorPkg, stackProgram, simulatedCalendar} {
		_ = filepath.WalkDir(filepath.FromSlash(root), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			_, _ = h.Write([]byte(p))
			if raw, rerr := os.ReadFile(p); rerr == nil {
				_, _ = h.Write(raw)
			}
			return nil
		})
	}
	mode := "default"
	if trading {
		mode = "trading"
	}
	key := fmt.Sprintf("%s-%s-%s", strings.TrimSpace(string(shaOut))[:12], hex.EncodeToString(h.Sum(nil))[:12], mode)
	return filepath.Join(strings.TrimSpace(string(commonOut)), "store-compat-cache", key), nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func copyExecutable(src, dst string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	tmp := dst + fmt.Sprintf(".tmp.%d", os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o700); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// retargetImports rewrites this tree's module path to the revision tree's
// own in the overlaid Go files under paths, when the two differ.
func retargetImports(src string, paths []string) error {
	ours, err := modulePath("go.mod")
	if err != nil {
		return err
	}
	theirs, err := modulePath(filepath.Join(src, "go.mod"))
	if err != nil {
		return err
	}
	if ours == theirs {
		return nil
	}
	quoted := regexp.MustCompile(`"` + regexp.QuoteMeta(ours) + `(/[^"]*)?"`)
	for _, root := range paths {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out := quoted.ReplaceAllFunc(data, func(m []byte) []byte {
				return []byte(`"` + theirs + string(m[len(ours)+1:]))
			})
			return os.WriteFile(path, out, 0o600)
		})
		if err != nil {
			return fmt.Errorf("retarget the overlay's imports to %s: %w", theirs, err)
		}
	}
	return nil
}

// modulePath reads the module line of a go.mod file.
func modulePath(goMod string) (string, error) {
	data, err := os.ReadFile(goMod)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.TrimSpace(rest), nil
		}
	}
	return "", fmt.Errorf("%s names no module", goMod)
}

// reading is what a phase's daemon served for the HYG/SPY row.
type reading struct {
	at       time.Time
	row      string
	since    string
	band     string
	sessions int
}

// phase starts bin on the stack, waits until it serves a regime snapshot
// (one it computed itself when publish is set, so the next phase reads what
// this build wrote; one whose HYG/SPY row carries a streak when streak is
// set, so the store holds a projection for the next build to reconcile) and
// stops it.
func phase(bin, stack, book, name string, publish, streak bool) (reading, error) {
	var stderr bytes.Buffer
	// The US session is open in every phase, whatever the hour: outside it
	// the daemon reads HYG's price as its last close, and a build that
	// measures the row on the close and one that measures it on the price
	// would store the same streak and hide their difference. It is open
	// from the start: a decision line names its session from the calendar,
	// and a daemon that reconciled its store before the session opened read
	// another session than it wrote under on a day the exchange is shut.
	cmd := exec.Command(bin, "-dir", stack, "-book", book, "-session", "us_equity open")
	if publish {
		cmd.Env = append(os.Environ(), "CANARY_SIM_REGIME_FRESH_FOR=3s")
	}
	cmd.Stdout, cmd.Stderr = new(bytes.Buffer), &stderr
	if err := cmd.Start(); err != nil {
		return reading{}, err
	}
	running.Store(cmd.Process)
	defer running.Store(nil)
	// exited is closed when the process is gone; waitErr is then its exit.
	exited := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(exited) }()
	since := time.Time{}
	if publish {
		since = time.Now().UTC()
	}
	got, err := awaitRegime(filepath.Join(stack, "ibkr.sock"), since, streak, exited, func() error { return waitErr }, &stderr)
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(stopTimeout):
		_ = cmd.Process.Kill()
		<-exited
	}
	if err != nil {
		return reading{}, err
	}
	fmt.Printf("store-compat: %s: serving; regime as of %s, HYG/SPY %s since %s (%d sessions)\n",
		name, got.at.Format(time.RFC3339), got.band, got.since, got.sessions)
	return got, nil
}

func awaitRegime(socket string, started time.Time, streak bool, exited <-chan struct{}, exitErr func() error, stderr *bytes.Buffer) (reading, error) {
	deadline := time.Now().Add(phaseTimeout)
	lastNote := time.Now()
	var last error
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return reading{}, fmt.Errorf("the daemon exited (%v): %s", exitErr(), lastLine(stderr.String()))
		default:
		}
		r, err := regime(socket)
		switch {
		case err != nil:
			last = err
		case r.at.Before(started):
			last = errors.New("serving only the stored snapshot so far")
		case streak && r.since == "":
			last = fmt.Errorf("the fixture's HYG/SPY row carries no streak yet (%s)", r.row)
		default:
			return r, nil
		}
		if time.Since(lastNote) > 30*time.Second {
			lastNote = time.Now()
			fmt.Printf("store-compat:   waiting: %v\n", last)
		}
		time.Sleep(2 * time.Second)
	}
	return reading{}, fmt.Errorf("no regime snapshot of its own within %s: %v", phaseTimeout, last)
}

func regime(socket string) (reading, error) {
	conn, err := dial.Connect(socket)
	if err != nil {
		return reading{}, err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var snap rpc.RegimeSnapshotResult
	if err := rpc.Call(ctx, conn, api.RegimeSnapshot, rpc.RegimeSnapshotParams{}, &snap); err != nil {
		return reading{}, err
	}
	hyg := snap.HYGSPYDivergence
	r := reading{at: snap.AsOf, row: fmt.Sprintf("status %q band %q error %q missing %v", hyg.Status, hyg.Band, hyg.ErrorMessage, hyg.FieldsMissing)}
	if s := hyg.Streak; s != nil {
		r.since, r.band, r.sessions = s.Since, string(s.Band), s.Sessions
	}
	return r, nil
}

// fixtureBook is the simulated account (the placeholder U1234567, invented
// figures): HYG's daily bars fall into its last close, so it sits more than
// 1% under its 50-day average while SPY sits at its high and the HYG/SPY row
// is red, the state whose streak and latch the store keeps. Its price stands
// off that close, as on any trading day: a build that measures the row on the
// close and one that measures it on the price then store different streaks,
// which a fixture with both equal would hide.
const fixtureBook = `{
  "account": "U1234567",
  "base_currency": "USD",
  "cash": {"USD": 250000},
  "positions": [
    {"con_id": 43652089, "symbol": "HYG", "sec_type": "STK", "currency": "USD", "exchange": "SMART",
     "primary_exchange": "ARCA", "quantity": 0, "avg_cost": 0, "last": 79.7, "prior_close": 80, "daily_drift": -0.0005}
  ]
}`

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

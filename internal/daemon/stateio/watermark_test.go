// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stateio

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

func watermarkHead(generation int64) corestore.AuthorityHead {
	return corestore.AuthorityHead{AuthorityEpoch: "0123456789abcdef0123456789abcdef", HeadGeneration: generation, LastEventSeq: generation / 2, SignerGeneration: 1}
}

func writeWatermarks(t *testing.T, path string, generations ...int64) {
	t.Helper()
	for _, generation := range generations {
		if err := WriteAuthorityWatermark(path, watermarkHead(generation)); err != nil {
			t.Fatal(err)
		}
	}
}

func wantWatermark(t *testing.T, path string, generation int64) {
	t.Helper()
	got, err := LoadAuthorityWatermark(path)
	if err != nil || got == nil || *got != watermarkHead(generation) {
		t.Fatalf("read %+v, %v; want generation %d", got, err, generation)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func putFile(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// oneRecordHead reads the file as a build that knows one record does: the
// whole file is one JSON value and its head field is what counts.
func oneRecordHead(raw []byte) (corestore.AuthorityHead, error) {
	var file struct {
		Version int                     `json:"version"`
		Head    corestore.AuthorityHead `json:"head"`
	}
	err := json.Unmarshal(raw, &file)
	if err == nil && file.Version != 1 {
		err = fmt.Errorf("version %d", file.Version)
	}
	return file.Head, err
}

func oneRecordFile(generation int64) []byte {
	raw, _ := json.Marshal(map[string]any{"version": 1, "head": watermarkHead(generation)})
	return append(raw, '\n')
}

// macOS limits how much file data a process may dirty in a day. An ordinary
// commit overwrites the watermark in place: no other file appears, even for a
// moment, and the file stays the one it was.
func TestACommitChangesOnlyTheWatermarksBytes(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	head := filepath.Join(dir, "daemon.db.head")
	store, err := corestore.Open(t.Context(), corestore.Options{
		Path:           filepath.Join(dir, "daemon.db"),
		CommitObserver: func(h corestore.AuthorityHead) error { return WriteAuthorityWatermark(head, h) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var revision int64
	commit := func() {
		t.Helper()
		doc, err := store.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{
			ScopeKey: "x", Kind: "probe", ExpectedRevision: revision, JSON: fmt.Appendf(nil, `{"n":%d}`, revision),
		})
		if err != nil {
			t.Fatal(err)
		}
		revision = doc.Revision
	}
	stat := func(path string) os.FileInfo {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	commit()
	file, folder := stat(head), stat(dir)
	for range 5 {
		commit()
		want, err := store.AuthorityHead(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if got, err := LoadAuthorityWatermark(head); err != nil || *got != want {
			t.Fatalf("the watermark reads %+v, %v after the commit of %+v", got, err, want)
		}
	}
	if now := stat(head); !os.SameFile(file, now) || now.Size() != file.Size() || now.Mode() != file.Mode() {
		t.Errorf("a commit replaced or resized the watermark: %d bytes, now %d, same file %t", file.Size(), now.Size(), os.SameFile(file, now))
	}
	if now := stat(dir); !now.ModTime().Equal(folder.ModTime()) {
		t.Error("a commit created, renamed or removed a file beside the database")
	}
}

// Whatever a write leaves in the slot it was changing, the other slot answers,
// and a reader sees the commit before or the new one, never another number.
func TestATornWatermarkWriteReadsAsTheCommitBeforeOrTheNewOne(t *testing.T) {
	// A number that grows by a digit shifts what follows, so a record made of
	// both can parse and name a third number.
	for _, generations := range [][]int64{{98, 99, 100}, {97, 98, 99, 100}} {
		path := filepath.Join(t.TempDir(), "daemon.db.head")
		last := len(generations) - 1
		writeWatermarks(t, path, generations[:last]...)
		before := readFile(t, path)
		writeWatermarks(t, path, generations[last])
		after := readFile(t, path)
		at := 0
		if bytes.Equal(before[:watermarkSlotBytes], after[:watermarkSlotBytes]) {
			at = watermarkSlotOffset
		}
		old, fresh := before[at:at+watermarkSlotBytes], after[at:at+watermarkSlotBytes]
		if bytes.Equal(old, fresh) || !bytes.Equal(before[watermarkSlotOffset-at:][:watermarkSlotBytes], after[watermarkSlotOffset-at:][:watermarkSlotBytes]) {
			t.Fatal("setup: a write must change one slot")
		}
		seen := map[int64]int{}
		for cut := range watermarkSlotBytes + 1 {
			for name, slot := range map[string][]byte{
				"the start is new":          append(bytes.Clone(fresh[:cut]), old[cut:]...),
				"the end is new":            append(bytes.Clone(old[:cut]), fresh[cut:]...),
				"the rest is zero":          append(bytes.Clone(fresh[:cut]), make([]byte, watermarkSlotBytes-cut)...),
				"the rest is another block": append(bytes.Clone(fresh[:cut]), bytes.Repeat([]byte{0xa5}, watermarkSlotBytes-cut)...),
			} {
				torn := bytes.Clone(before)
				copy(torn[at:], slot)
				got, err := decodeAuthorityWatermark(torn)
				if err != nil || *got != watermarkHead(generations[last-1]) && *got != watermarkHead(generations[last]) {
					t.Fatalf("%s after byte %d: read %+v, %v", name, cut, got, err)
				}
				if *got == watermarkHead(generations[last]) && !bytes.Equal(slot, fresh) {
					t.Fatalf("%s after byte %d: a record that is not whole counted", name, cut)
				}
				seen[got.HeadGeneration]++
			}
		}
		t.Logf("slot at %d, %d to %d: %v", at, generations[last-1], generations[last], seen)

		// The next commit replaces a file with an unreadable slot.
		torn := bytes.Clone(before)
		copy(torn[at:], make([]byte, watermarkSlotBytes))
		putFile(t, path, torn)
		writeWatermarks(t, path, generations[last])
		wantWatermark(t, path, generations[last])
		if got, err := oneRecordHead(readFile(t, path)); err != nil || got != watermarkHead(generations[last]) {
			t.Fatalf("an older build reads %+v, %v from the repaired file", got, err)
		}
	}
}

// Without a whole record there is no floor to hold the database to.
func TestAWatermarkWithoutAWholeRecordIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.db.head")
	writeWatermarks(t, path, 7, 8)
	sound := readFile(t, path)
	refuse := func(name string, raw []byte) {
		t.Helper()
		if got, err := decodeAuthorityWatermark(raw); err == nil {
			t.Errorf("%s: read %+v", name, got)
		}
	}
	both := bytes.Clone(sound)
	both[20] ^= 1
	both[watermarkSlotOffset+40] ^= 1
	refuse("both records damaged", both)
	for size := range len(sound) {
		refuse(fmt.Sprintf("cut to %d bytes", size), sound[:size])
	}
	// Written out again by another tool, the first record may be the older one.
	var compact bytes.Buffer
	if err := json.Compact(&compact, sound); err != nil {
		t.Fatal(err)
	}
	refuse("reformatted", compact.Bytes())
	other := watermarkHead(9)
	other.AuthorityEpoch = "another"
	foreign, err := encodeWatermarkSlot(1, other)
	if err != nil {
		t.Fatal(err)
	}
	refuse("records of two databases", append(bytes.Clone(sound[:watermarkSlotOffset]), foreign...))
}

// A build that knows one record reads the file, at most one commit behind,
// and what it writes is taken over.
func TestTheWatermarkGoesBackAndForthWithAOneRecordBuild(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.db.head")
	putFile(t, path, oneRecordFile(41))
	wantWatermark(t, path, 41)
	for generation := int64(42); generation < 50; generation++ {
		writeWatermarks(t, path, generation)
		wantWatermark(t, path, generation)
		got, err := oneRecordHead(readFile(t, path))
		if err != nil || got != watermarkHead(generation) && got != watermarkHead(generation-1) {
			t.Fatalf("a one-record build reads %+v, %v at generation %d", got, err, generation)
		}
	}
	putFile(t, path, oneRecordFile(80))
	wantWatermark(t, path, 80)
	writeWatermarks(t, path, 81, 82)
	wantWatermark(t, path, 82)
}

// Only a file that is the store's own is changed in place.
func TestAnUnusualWatermarkFileIsReplaced(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, path string){
		"open to others": func(t *testing.T, path string) {
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"read-only": func(t *testing.T, path string) {
			if err := os.Chmod(path, 0o400); err != nil {
				t.Fatal(err)
			}
		},
		"a link to a file": func(t *testing.T, path string) {
			if err := errors.Join(os.Rename(path, path+".kept"), os.Symlink(path+".kept", path)); err != nil {
				t.Fatal(err)
			}
		},
		"a second name": func(t *testing.T, path string) {
			if err := os.Link(path, path+".kept"); err != nil {
				t.Fatal(err)
			}
		},
		"another length": func(t *testing.T, path string) { putFile(t, path, append(readFile(t, path), '\n')) },
		"text between":   func(t *testing.T, path string) { raw := readFile(t, path); raw[4096] = 'x'; putFile(t, path, raw) },
		"missing": func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.db.head")
			writeWatermarks(t, path, 5, 6)
			kept := readFile(t, path)
			change(t, path)
			writeWatermarks(t, path, 7)
			wantWatermark(t, path, 7)
			info, err := os.Lstat(path)
			if err != nil || info.Mode() != 0o600 || info.Size() != watermarkFileBytes {
				t.Fatalf("the file is %v, %v", info, err)
			}
			if got, err := os.ReadFile(path + ".kept"); err == nil && !bytes.Equal(got, kept) {
				t.Fatal("the other file was written to")
			}
		})
	}
	t.Run("an epoch too long for a slot", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "daemon.db.head")
		for generation := range int64(3) {
			head := watermarkHead(generation)
			head.AuthorityEpoch = strings.Repeat("e", watermarkSlotBytes)
			if err := WriteAuthorityWatermark(path, head); err != nil {
				t.Fatal(err)
			}
			if got, err := LoadAuthorityWatermark(path); err != nil || *got != head {
				t.Fatalf("read %+v, %v", got, err)
			}
		}
	})
}

// A failed sync proves nothing about the disk, and the system may then report
// the bytes as written. The commit counts as unsaved until new bytes are synced.
func TestAFailedSyncIsNotProvenByASecondOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.db.head")
	writeWatermarks(t, path, 5, 6)
	failed := errors.New("no sync")
	if ok, err := writeWatermarkInPlace(path, watermarkHead(7), func(*os.File) error { return failed }); ok || !errors.Is(err, failed) {
		t.Fatalf("a failed sync returned %t, %v", ok, err)
	}
	wantWatermark(t, path, 6)
	if ok, err := writeWatermarkInPlace(path, watermarkHead(7), (*os.File).Sync); ok || err != nil {
		t.Fatalf("the repeat trusted the file in place: %t, %v", ok, err)
	}
	writeWatermarks(t, path, 7)
	wantWatermark(t, path, 7)
}

const watermarkWriterEnv = "CANARY_TEST_WATERMARK_WRITER"

// TestWatermarkWriterProcess is the process the next test kills. It writes one
// commit after another and says so after each.
func TestWatermarkWriterProcess(t *testing.T) {
	path := os.Getenv(watermarkWriterEnv)
	if path == "" {
		t.Skip("runs only as the writer of TestAKilledWriterLosesNoReportedCommit")
	}
	head, err := LoadAuthorityWatermark(path)
	if err != nil {
		t.Fatal(err)
	}
	for generation := head.HeadGeneration + 1; ; generation++ {
		if err := WriteAuthorityWatermark(path, watermarkHead(generation)); err != nil {
			t.Fatal(err)
		}
		fmt.Printf("wrote %d\n", generation)
	}
}

// A writer killed at any moment leaves a file that names the last commit it
// reported or the one it was writing.
func TestAKilledWriterLosesNoReportedCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.db.head")
	writeWatermarks(t, path, 1)
	file, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	last, reads := int64(1), map[string]int{}
	for round := range 40 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWatermarkWriterProcess$")
		cmd.Env = append(os.Environ(), watermarkWriterEnv+"="+path)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewScanner(out)
		started := false
		for lines.Scan() {
			text, ok := strings.CutPrefix(lines.Text(), "wrote ")
			if !ok {
				t.Errorf("the writer said %q", lines.Text())
				continue
			}
			if last, err = strconv.ParseInt(text, 10, 64); err != nil {
				t.Fatal(err)
			}
			if !started {
				started = true
				time.AfterFunc(time.Duration(round*397)*time.Microsecond, func() { _ = cmd.Process.Kill() })
			}
		}
		_ = cmd.Wait()
		if !started {
			t.Fatal("the writer wrote nothing")
		}
		got, err := LoadAuthorityWatermark(path)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		switch *got {
		case watermarkHead(last):
			reads["the last reported commit"]++
		case watermarkHead(last + 1):
			reads["the commit being written"]++
		default:
			t.Fatalf("round %d: read %+v after commit %d was reported", round, got, last)
		}
		if old, err := oneRecordHead(readFile(t, path)); err != nil || old.HeadGeneration < last-1 {
			t.Fatalf("round %d: a one-record build reads %+v, %v after commit %d", round, old, err, last)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Errorf("the writers left %d files, %v", len(entries), err)
	}
	if now, err := os.Stat(path); err != nil || !os.SameFile(file, now) {
		t.Errorf("a writer replaced the file: %v", err)
	}
	t.Logf("%d commits, 40 kills; the reader then saw %v", last, reads)
}

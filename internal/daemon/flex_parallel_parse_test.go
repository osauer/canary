// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A start reads every retained report. It once held the bytes of all of them
// at the same time before parsing the first.
func TestStatementFilesAreLoadedWhenTheyAreParsed(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{}
	const reports = 12
	for i := range reports {
		writeYearToDateReport(t, fmt.Sprintf("flex-%02d.xml", i), i, 2, "10")
	}
	cache := &s.flex.retainedFlex
	read := func() []statementProjectionFile {
		t.Helper()
		files, err := readStatementProjectionFiles(t.Context(), s.flexEvidenceSelection())
		if err != nil || len(files) != reports {
			t.Fatalf("%d files, %v", len(files), err)
		}
		return files
	}
	files := read()
	for _, file := range files {
		if file.data != nil {
			t.Fatalf("%s is held in memory before its turn to be parsed", file.name)
		}
	}
	statements, err := cache.parse(t.Context(), files)
	if err != nil || len(statements) != reports {
		t.Fatalf("%d statements, %v", len(statements), err)
	}
	// Parsing several at a time keeps the files' own order.
	for i, file := range files {
		if len(file.statements) != 1 || !statements[i].WhenGenerated.Equal(file.statements[0].WhenGenerated) || i > 0 && !statements[i-1].WhenGenerated.After(statements[i].WhenGenerated) {
			t.Fatalf("statement %d is not the one of %s", i, file.name)
		}
	}

	// A file replaced after it was fingerprinted is refused, not taken for the
	// one that was accepted.
	s.flex.retainedFlex = retainedFlexCache{}
	files = read()
	writeYearToDateReport(t, "flex-05.xml", 5, 2, "99")
	if _, err := cache.parse(t.Context(), files); err == nil || !strings.Contains(err.Error(), `"flex-05.xml" changed while reading`) {
		t.Fatalf("a replaced file: %v", err)
	}

	// Of several broken files the first in order is reported, every time.
	dir, err := flexStatementsDirPath()
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"flex-03.xml": "broken", "flex-08.xml": "broken", "flex-09.xml": "<FlexStatementResponse/>"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for range 20 {
		s.flex.retainedFlex = retainedFlexCache{}
		files = read()
		_, err := cache.parse(t.Context(), files)
		if err == nil || !strings.Contains(err.Error(), "flex service envelope") {
			t.Fatalf("broken files: %v, want the error of flex-09.xml", err)
		}
		if _, kept := cache.rows["flex-09.xml"]; kept || len(cache.rows) == reports {
			t.Fatalf("a broken file is in the cache of %d", len(cache.rows))
		}
		if _, newest := cache.rows["flex-11.xml"]; !newest {
			t.Fatal("a file parsed before the broken one was not kept")
		}
	}
}

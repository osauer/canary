// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"os"
	"strings"
	"testing"
	"time"
)

// Recurring reads take an untouched report's digest from its last full read;
// ingestion reads the bytes again. A planted digest shows which of the two
// happened.
func TestUntouchedReportIsHashedOnceBetweenRefreshes(t *testing.T) {
	cache, core, path := acceptedFlexFixture(t)
	if len(cache.prints) != 0 {
		t.Fatal("a report written moments ago must be hashed until it settles")
	}
	settled := func() time.Time { return time.Now().Add(time.Minute) }
	refresh := func() {
		t.Helper()
		if err := cache.Refresh(t.Context(), core, Selection{}, settled); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	accept := func() error {
		accepted, err := cache.Accepted(t.Context(), core, Selection{})
		if err == nil {
			accepted.Close()
		}
		return err
	}
	if err := accept(); err != nil {
		t.Fatal(err)
	}
	known, ok := cache.prints["flex-a.xml"]
	if !ok {
		t.Fatal("a settled report's ingestion read was not kept")
	}
	planted := known
	planted.digest[0]++
	cache.prints["flex-a.xml"] = planted
	if err := accept(); err == nil {
		t.Fatal("an untouched report was hashed again")
	}
	refresh()
	if cache.prints["flex-a.xml"].digest != known.digest {
		t.Fatal("ingestion trusted the earlier read")
	}

	// Same name, size and modification time, other bytes: refused at once.
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(raw), "U1234567", "U7654321", 1)
	if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := accept(); err == nil {
		t.Fatal("a same-size, same-time restatement passed as accepted evidence")
	}
	statements, problems, err := cache.Load(t.Context(), nil, Selection{})
	if err != nil || len(problems) != 0 || len(statements) != 1 || statements[0].AccountID != "U7654321" {
		t.Fatalf("restated report not read: %v %v %v", statements, problems, err)
	}
	if len(cache.prints) != 0 {
		t.Fatal("a changed report kept its earlier fingerprint")
	}
}

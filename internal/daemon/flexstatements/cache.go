// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/osauer/canary/v5/internal/flexstmt"
)

// Only pure parsing is reused: reconciliation still evaluates current policy,
// capital events, account scope and time on every read. The cache belongs to
// this daemon and retains at most the currently selected file set; changing
// query generation or removing a file drops its parsed view on the next read.
type Cache struct {
	once sync.Once
	gate chan struct{}
	rows map[string]cacheEntry
	// shared is nil until the next parse once a file has been dropped, so rows
	// that only the dropped file stated are released with it.
	shared *sharedRows
	// setAside is what the last Refresh left out, read without the gate.
	setAside atomic.Pointer[[]string]
}

// SetAside names the retained reports the last Refresh left out of the store's
// view because they do not parse, as one a power loss cut short. What they
// stated is missing from every figure read from the view. The parser's words
// stay here: they can quote broker values.
func (c *Cache) SetAside() []string {
	if list := c.setAside.Load(); list != nil {
		return *list
	}
	return nil
}

type cacheEntry struct {
	digest     [sha256.Size]byte
	statements []flexstmt.Statement
}

// Load returns the retained statements of selection and names each file that
// no longer parses. checkpoint, when set, may stop the read between files.
// The returned outer slice is caller-owned. Nested statement evidence is
// immutable and shared; all consumers filter, merge or project it without
// editing the parsed records.
func (c *Cache) Load(ctx context.Context, checkpoint func(string) error, selection Selection) ([]flexstmt.Statement, []string, error) {
	if err := c.lock(ctx); err != nil {
		return nil, nil, err
	}
	defer func() { <-c.gate }()
	// Hash unchanged files with one reusable buffer, without allocating their
	// complete XML or trusting names, size, modification time or broker dates.
	buffer := make([]byte, 32*1024)
	return loadStatements(ctx, checkpoint, selection, c.retainFiles, func(ctx context.Context, path string) ([]flexstmt.Statement, error) {
		entry, err := c.read(ctx, path, buffer)
		if err != nil {
			return nil, err
		}
		return entry.statements, nil
	})
}

// Keep completed files even when a later parse is cancelled. Keying by the
// selected filename bounds retained progress to one verified version per file.
// The content digest, never the filename alone, determines whether it is reused.
func (c *Cache) retainFiles(names []string) {
	if c.rows == nil {
		c.rows = make(map[string]cacheEntry, len(names))
	}
	selected := make(map[string]bool, len(names))
	for _, name := range names {
		selected[name] = true
	}
	for name := range c.rows {
		if !selected[name] {
			c.drop(name)
		}
	}
}

func (c *Cache) drop(name string) {
	if _, ok := c.rows[name]; ok {
		delete(c.rows, name)
		c.shared = nil
	}
}

func (c *Cache) retain(name string, digest [sha256.Size]byte, statements []flexstmt.Statement) cacheEntry {
	if c.shared == nil {
		c.shared = newSharedRows()
		for _, entry := range c.rows {
			c.shared.share(entry.statements)
		}
	}
	c.shared.share(statements)
	entry := cacheEntry{digest: digest, statements: statements}
	c.rows[name] = entry
	return entry
}

func (c *Cache) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.once.Do(func() { c.gate = make(chan struct{}, 1) })
	select {
	case c.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Cache) parseLocked(ctx context.Context, files []reportFile) ([]flexstmt.Statement, error) {
	names := make([]string, len(files))
	for i, file := range files {
		names[i] = file.name
	}
	c.retainFiles(names)
	var missing []reportFile
	for _, file := range files {
		if entry, ok := c.rows[file.name]; !ok || entry.digest != file.digest {
			c.drop(file.name)
			missing = append(missing, file)
		}
	}
	if err := c.parseMissing(ctx, missing); err != nil {
		return nil, err
	}
	var out []flexstmt.Statement
	for i, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		files[i].statements = c.rows[file.name].statements
		out = append(out, files[i].statements...)
	}
	return out, nil
}

// damagedReportError is a report that was read whole and does not parse. No
// other failure says anything about the report itself.
type damagedReportError struct {
	name string
	err  error
}

func (e *damagedReportError) Error() string { return fmt.Sprintf("statement %q: %v", e.name, e.err) }
func (e *damagedReportError) Unwrap() error { return e.err }

// parseMissing parses and retains files, several at a time: the daemon serves
// nothing until its start has read every report. It keeps what it parsed when
// one fails, and returns the error of the first file that did.
func (c *Cache) parseMissing(ctx context.Context, files []reportFile) error {
	type parsed struct {
		index      int
		statements []flexstmt.Statement
		err        error
	}
	results := make(chan parsed)
	var next atomic.Int64
	var failed atomic.Bool
	var workers sync.WaitGroup
	for range min(flexstmt.MaxParallelParses, len(files)) {
		workers.Go(func() {
			// Files are taken in order, so every file before one that failed
			// has been taken too, and its own failure is not missed.
			for !failed.Load() {
				i := int(next.Add(1)) - 1
				if i >= len(files) {
					return
				}
				data, err := files[i].load()
				var statements []flexstmt.Statement
				if err == nil {
					if statements, err = flexstmt.ParseContext(ctx, data); err != nil && ctx.Err() == nil {
						err = &damagedReportError{name: files[i].name, err: err}
					}
				}
				if err != nil {
					failed.Store(true)
				}
				results <- parsed{i, statements, err}
			}
		})
	}
	go func() {
		workers.Wait()
		close(results)
	}()
	first := parsed{index: len(files)}
	for result := range results {
		switch {
		case result.err == nil:
			c.retain(files[result.index].name, files[result.index].digest, result.statements)
		case result.index < first.index:
			first = result
		}
	}
	return first.err
}

func (c *Cache) read(ctx context.Context, path string, buffer []byte) (cacheEntry, error) {
	var empty cacheEntry
	info, err := os.Lstat(path)
	if err != nil {
		return empty, err
	}
	if !info.Mode().IsRegular() {
		return empty, fmt.Errorf("statement source is not a regular non-symlink file")
	}
	f, err := os.Open(path)
	if err != nil {
		return empty, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return empty, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return empty, fmt.Errorf("statement source identity changed while opening")
	}
	hash := sha256.New()
	for {
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		n, err := f.Read(buffer)
		_, _ = hash.Write(buffer[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return empty, err
		}
	}
	var digest [sha256.Size]byte
	hash.Sum(digest[:0])
	name := filepath.Base(path)
	if entry, ok := c.rows[name]; ok && entry.digest == digest {
		return entry, ctx.Err()
	}
	c.drop(name)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return empty, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return empty, err
	}
	if sha256.Sum256(data) != digest {
		return empty, fmt.Errorf("statement source changed while reading")
	}
	statements, err := flexstmt.ParseContext(ctx, data)
	if err != nil {
		return empty, err
	}
	return c.retain(name, digest, statements), nil
}

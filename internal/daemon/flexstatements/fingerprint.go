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
	"time"
)

// printSettle is how long a file must have been left alone before a read
// of it may stand for later ones. A file system stamps changes in ticks, up to
// two seconds long on some, so a second write in the tick of the first could
// leave the stamp as it was.
const printSettle = 2 * time.Second

// filePrint is the digest ingestion read from a file and the file's metadata then.
type filePrint struct {
	info    os.FileInfo
	changed time.Time
	digest  [sha256.Size]byte
}

// describes reports whether nothing has written to the file since that
// read. The change time decides: the kernel moves it on every write and
// rename, and no program can set it back as it can the modification time.
func (p filePrint) describes(info os.FileInfo) bool {
	changed, ok := changeTime(info)
	return ok && os.SameFile(p.info, info) && p.changed.Equal(changed) &&
		p.info.Size() == info.Size() && p.info.ModTime().Equal(info.ModTime())
}

// fingerprint identifies the regular, non-symlink file at path by the SHA-256
// of its bytes. Several readers a minute ask for every retained report, so
// the last ingestion's read stands while the file is untouched since (filePrint);
// any other file is read in full. Ingestion passes the time it started as
// ingestAt: it reads every byte, which bounds how long damage below the file
// system could go unseen, and what it read stands for later calls. Every other
// caller passes the zero time. The caller holds c's lock.
func (c *Cache) fingerprint(ctx context.Context, path string, ingestAt time.Time, buffer []byte) (reportFile, error) {
	var empty reportFile
	name := filepath.Base(path)
	info, err := os.Lstat(path)
	if err != nil {
		return empty, fmt.Errorf("inspect statement %q: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return empty, fmt.Errorf("statement source %q is not a regular non-symlink file", name)
	}
	if known, ok := c.prints[name]; ok && ingestAt.IsZero() && known.describes(info) {
		return reportFile{name: name, size: info.Size(), digest: known.digest, path: path}, nil
	}
	delete(c.prints, name)
	f, err := os.Open(path)
	if err != nil {
		return empty, fmt.Errorf("open statement %q: %w", name, err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return empty, fmt.Errorf("inspect opened statement %q: %w", name, err)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return empty, fmt.Errorf("inspect opened statement %q: source identity changed while opening", name)
	}
	size, digest, err := hashFile(ctx, f, buffer)
	if err != nil {
		return empty, fmt.Errorf("read statement %q: %w", name, err)
	}
	afterRead, err := f.Stat()
	if err != nil {
		return empty, fmt.Errorf("read statement %q: %w", name, err)
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(afterRead, current) ||
		size != opened.Size() || afterRead.Size() != opened.Size() || !afterRead.ModTime().Equal(opened.ModTime()) {
		return empty, fmt.Errorf("statement %q changed while reading", name)
	}
	changed, ok := changeTime(opened)
	latest := filePrint{info: opened, changed: changed, digest: digest}
	if ok && !ingestAt.IsZero() && latest.describes(current) && ingestAt.Sub(changed) > printSettle {
		if c.prints == nil {
			c.prints = make(map[string]filePrint)
		}
		c.prints[name] = latest
	}
	return reportFile{name: name, size: size, digest: digest, path: path}, nil
}

// hashFile hashes f to its end and keeps none of it: a file the cache has
// parsed is not needed again, and parsing loads any other when its turn comes.
func hashFile(ctx context.Context, f *os.File, buffer []byte) (int64, [sha256.Size]byte, error) {
	h := sha256.New()
	var size int64
	var digest [sha256.Size]byte
	for {
		if err := ctx.Err(); err != nil {
			return 0, digest, err
		}
		n, err := f.Read(buffer)
		size += int64(n)
		_, _ = h.Write(buffer[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, digest, err
		}
	}
	h.Sum(digest[:0])
	return size, digest, nil
}

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stateio

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// The authority watermark file names the newest commit the database must hold.
// It has two slots, each one record with its own checksum, and a write
// overwrites the slot that is not the newest, in place. The other slot stays
// whole whatever happens to the write, so a write cut short by a power loss
// costs neither the start nor a commit that was reported as saved.
//
// Both slots together are one JSON value whose head field is the first slot.
// Builds that know one record read that field, which is then at most one
// commit behind, and they replace the whole file when they write. A record of
// theirs, in a file of any other length, is read as it is.
//
// The slots lie a memory page apart (16 KiB on Apple silicon, larger than the
// 4 KiB block file systems use), so no block that a write touches holds both.
const (
	authorityWatermarkVersion = 1
	watermarkSlotBytes        = 512
	watermarkSlotOffset       = 16 << 10
	watermarkFileBytes        = watermarkSlotOffset + watermarkSlotBytes
	watermarkSecondPrefix     = `,"second":`
)

type authorityWatermarkFile struct {
	Version int                     `json:"version"`
	Head    corestore.AuthorityHead `json:"head"`
	Sum     string                  `json:"sum,omitempty"`
}

func validWatermarkHead(head corestore.AuthorityHead) bool {
	return strings.TrimSpace(head.AuthorityEpoch) != "" && head.HeadGeneration >= 0 && head.LastEventSeq >= 0 && head.SignerGeneration >= 1
}

// encodeWatermarkSlot returns head as the bytes of one slot, or nil when the
// record is too long for one.
func encodeWatermarkSlot(slot int, head corestore.AuthorityHead) ([]byte, error) {
	record := authorityWatermarkFile{Version: authorityWatermarkVersion, Head: head}
	raw, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	record.Sum = hex.EncodeToString(sum[:])
	if raw, err = json.Marshal(record); err != nil {
		return nil, err
	}
	// The first slot leaves the value open and the second closes it.
	text := raw[:len(raw)-1]
	if slot == 1 {
		text = fmt.Appendf(nil, "%s%s}", watermarkSecondPrefix, raw)
	}
	if len(text) >= watermarkSlotBytes {
		return nil, nil
	}
	out := bytes.Repeat([]byte{' '}, watermarkSlotBytes)
	copy(out, text)
	out[watermarkSlotBytes-1] = '\n'
	return out, nil
}

// decodeWatermarkSlot returns the head of a slot that holds exactly what
// encodeWatermarkSlot writes for it, checksum included, or nil.
func decodeWatermarkSlot(slot int, raw []byte) *corestore.AuthorityHead {
	text := bytes.TrimRight(raw, " \n")
	if slot == 0 {
		text = append(bytes.Clone(text), '}')
	} else {
		text = bytes.TrimSuffix(bytes.TrimPrefix(text, []byte(watermarkSecondPrefix)), []byte{'}'})
	}
	var record authorityWatermarkFile
	if err := json.Unmarshal(text, &record); err != nil || !validWatermarkHead(record.Head) {
		return nil
	}
	if want, err := encodeWatermarkSlot(slot, record.Head); err != nil || !bytes.Equal(want, raw) {
		return nil
	}
	return &record.Head
}

// decodeWatermarkSlots reads both slots of a file of watermarkFileBytes. An
// unreadable slot is nil.
func decodeWatermarkSlots(raw []byte) (slots [2]*corestore.AuthorityHead, newest int) {
	slots[0] = decodeWatermarkSlot(0, raw[:watermarkSlotBytes])
	slots[1] = decodeWatermarkSlot(1, raw[watermarkSlotOffset:])
	if slots[0] == nil || slots[1] != nil && slots[1].HeadGeneration > slots[0].HeadGeneration {
		newest = 1
	}
	return slots, newest
}

// LoadAuthorityWatermark reads the newest commit the watermark file names. It
// returns nil without an error when there is no file. With one of the two
// slots unreadable the other one counts, which is at most one commit older;
// with both unreadable it is an error, and the daemon does not start.
func LoadAuthorityWatermark(path string) (*corestore.AuthorityHead, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("authority watermark path is empty")
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect authority watermark: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("authority watermark must be a regular private file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read authority watermark: %w", err)
	}
	return decodeAuthorityWatermark(raw)
}

// AuthorityWatermarkDamaged reports whether one of the two records of the file
// at path is unreadable, so that the other one answers for both.
func AuthorityWatermarkDamaged(path string) bool {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) != watermarkFileBytes {
		return false
	}
	slots, _ := decodeWatermarkSlots(raw)
	return (slots[0] == nil) != (slots[1] == nil)
}

func decodeAuthorityWatermark(raw []byte) (*corestore.AuthorityHead, error) {
	if len(raw) == watermarkFileBytes {
		slots, newest := decodeWatermarkSlots(raw)
		switch {
		case slots[newest] == nil:
			return nil, fmt.Errorf("both records of the authority watermark are unreadable")
		case slots[1-newest] != nil && slots[1-newest].AuthorityEpoch != slots[newest].AuthorityEpoch:
			return nil, fmt.Errorf("the two records of the authority watermark belong to different databases")
		}
		return slots[newest], nil
	}
	var file authorityWatermarkFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("decode authority watermark: %w", err)
	}
	// A record with a checksum belongs to a file of two; its length changed.
	if file.Version != authorityWatermarkVersion || !validWatermarkHead(file.Head) || file.Sum != "" {
		return nil, fmt.Errorf("authority watermark is invalid")
	}
	return &file.Head, nil
}

// WriteAuthorityWatermark returns once head is on the disk as the newest
// commit the file names. The commit after the newest one goes into the older
// slot of a sound file, in place: one sync and no other file. The newest head
// again writes nothing and syncs the file and its directory. Anything else
// replaces the file and names head in both slots: a first file, a file of
// another form, mode or kind, an unreadable slot, or a head that is older or of
// another database.
func WriteAuthorityWatermark(path string, head corestore.AuthorityHead) error {
	if !validWatermarkHead(head) {
		return fmt.Errorf("refuse invalid authority watermark")
	}
	sync := (*os.File).Sync
	if corestore.TestFastSyncEnabled() {
		sync = func(*os.File) error { return nil }
	}
	written, err := writeWatermarkInPlace(path, head, sync)
	if err == nil && !written {
		err = replaceAuthorityWatermark(path, head)
	}
	if err != nil {
		return fmt.Errorf("write authority watermark: %w", err)
	}
	return nil
}

// writeWatermarkInPlace writes head into the older slot of the file at path. It
// reports false, with nothing written, when the file is not one it may change
// in place. The file is opened for each write: a handle kept open would go on
// writing to a file that had been removed or replaced.
func writeWatermarkInPlace(path string, head corestore.AuthorityHead, sync func(*os.File) error) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false, nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() != watermarkFileBytes {
		return false, nil
	}
	// A second name for the file, as in a backup made of links, must keep its
	// content.
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
		return false, nil
	}
	raw := make([]byte, watermarkFileBytes)
	if _, err := f.ReadAt(raw, 0); err != nil {
		return false, nil
	}
	slots, newest := decodeWatermarkSlots(raw)
	if slots[0] == nil || slots[1] == nil || slots[0].AuthorityEpoch != slots[1].AuthorityEpoch ||
		len(bytes.Trim(raw[watermarkSlotBytes:watermarkSlotOffset], " ")) != 0 {
		return false, nil
	}
	if head == *slots[newest] {
		// The name may be as new as the bytes, after a failed directory sync.
		if err := sync(f); err != nil {
			return false, fmt.Errorf("sync: %w", err)
		}
		return true, syncDirectoryOf(path, sync)
	}
	if head.AuthorityEpoch != slots[newest].AuthorityEpoch || head.HeadGeneration <= slots[newest].HeadGeneration {
		return false, nil
	}
	older := 1 - newest
	encoded, err := encodeWatermarkSlot(older, head)
	if err != nil || encoded == nil {
		return false, err
	}
	at := int64(older) * watermarkSlotOffset
	_, err = f.WriteAt(encoded, at)
	if err == nil {
		err = sync(f)
	}
	if err != nil {
		// Linux can call a page clean after a sync that failed, so the bytes
		// would read back as written and a second sync would prove nothing.
		// An empty slot makes the next write replace the file.
		_, blankErr := f.WriteAt(bytes.Repeat([]byte{' '}, watermarkSlotBytes), at)
		return false, errors.Join(err, blankErr)
	}
	return true, nil
}

func syncDirectoryOf(path string, sync func(*os.File) error) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	defer dir.Close()
	if err := sync(dir); err != nil {
		return fmt.Errorf("sync directory: %w", err)
	}
	return nil
}

// replaceAuthorityWatermark puts a new file with head in both slots in path's
// place. An authority epoch too long for a slot leaves the one plain record.
func replaceAuthorityWatermark(path string, head corestore.AuthorityHead) error {
	first, err := encodeWatermarkSlot(0, head)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	second, err := encodeWatermarkSlot(1, head)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	encoded := bytes.Repeat([]byte{' '}, watermarkFileBytes)
	if first != nil && second != nil {
		copy(encoded, first)
		copy(encoded[watermarkSlotOffset:], second)
	} else {
		raw, err := json.Marshal(authorityWatermarkFile{Version: authorityWatermarkVersion, Head: head})
		if err != nil {
			return fmt.Errorf("encode: %w", err)
		}
		encoded = append(raw, '\n')
	}
	if corestore.TestFastSyncEnabled() {
		return WritePrivateStateAtomic(path, encoded)
	}
	if err := writeSyncedPrivateStateAtomic(path, encoded); err != nil {
		return err
	}
	return syncDirectoryOf(path, (*os.File).Sync)
}

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
)

// statementRowReport is one statement of one file, as the source of rows.
type statementRowReport struct {
	generated  time.Time
	fileKey    string
	fileDigest [sha256.Size]byte
}

// statementRowContent is one distinct content of a row. record is stamped
// with the earliest report that stated it.
type statementRowContent struct{ record corestore.StatementRecord }

// statementRowSighting is one report stating one content. A year of daily
// year-to-date reports has about a million, so it holds no copy of the row.
type statementRowSighting struct {
	report  *statementRowReport
	content *statementRowContent
}

type statementRowHistory struct {
	contents  []*statementRowContent
	sightings []statementRowSighting
}

// sharedStatementRow identifies a row that several files share in the parsed
// cache. Two accounts can state the same row, and each keeps its own record.
type sharedStatementRow struct {
	account string
	row     any
}

type knownStatementRow struct {
	history *statementRowHistory
	content *statementRowContent
}

// statementRowVersions collects the rows of every retained report: each
// distinct content once, and which reports stated it.
type statementRowVersions struct {
	histories map[string]*statementRowHistory
	contents  []*statementRowContent
	known     map[sharedStatementRow]knownStatementRow
}

func newStatementRowVersions() *statementRowVersions {
	return &statementRowVersions{histories: map[string]*statementRowHistory{}, known: map[sharedStatementRow]knownStatementRow{}}
}

// addShared adds a row the parsed cache may share between files. A row
// without a date of its own takes its statement's, so it is not reused.
func (v *statementRowVersions) addShared(report *statementRowReport, kind, account, recordKey string, effectiveAt, statementTo time.Time, row any) error {
	if effectiveAt.IsZero() {
		return v.add(report, kind, account, recordKey, statementTo, row)
	}
	key := sharedStatementRow{account: account, row: row}
	if known, ok := v.known[key]; ok {
		known.history.sight(report, known.content)
		return nil
	}
	if err := v.add(report, kind, account, recordKey, effectiveAt, row); err != nil {
		return err
	}
	history := v.histories[statementRowKey(kind, statementProjectionRecordKey(account, recordKey))]
	v.known[key] = knownStatementRow{history: history, content: history.sightings[len(history.sightings)-1].content}
	return nil
}

func (v *statementRowVersions) add(report *statementRowReport, kind, account, recordKey string, effectiveAt time.Time, row any) error {
	raw, err := json.Marshal(row)
	if err != nil {
		return fmt.Errorf("encode %s statement record: %w", kind, err)
	}
	projectionKey := statementProjectionRecordKey(account, recordKey)
	key := statementRowKey(kind, projectionKey)
	history := v.histories[key]
	if history == nil {
		history = &statementRowHistory{}
		v.histories[key] = history
	}
	for _, content := range history.contents {
		if content.record.EffectiveAt.Equal(effectiveAt) && bytes.Equal(content.record.RawJSON, raw) {
			history.sight(report, content)
			return nil
		}
	}
	content := &statementRowContent{record: report.stamp(corestore.StatementRecord{
		Kind: kind, RecordKey: projectionKey, AccountKey: account, EffectiveAt: effectiveAt.UTC(), RawJSON: raw,
	})}
	history.contents = append(history.contents, content)
	v.contents = append(v.contents, content)
	history.sight(report, content)
	return nil
}

func (h *statementRowHistory) sight(report *statementRowReport, content *statementRowContent) {
	h.sightings = append(h.sightings, statementRowSighting{report: report, content: content})
	first := content.record
	if c := report.generated.Compare(first.GeneratedAt); c < 0 || c == 0 && report.fileKey < first.StatementFileKey {
		content.record = report.stamp(first)
	}
}

func (r *statementRowReport) stamp(record corestore.StatementRecord) corestore.StatementRecord {
	record.StatementFileKey, record.StatementFileSHA256, record.GeneratedAt = r.fileKey, r.fileDigest, r.generated
	return record
}

func statementRowKey(kind, projectionKey string) string { return kind + "\x00" + projectionKey }

// versions returns each distinct content once, from its earliest report: the
// copy the store's version tables keep.
func (v *statementRowVersions) versions() []corestore.StatementRecord {
	out := make([]corestore.StatementRecord, 0, len(v.contents))
	for _, content := range v.contents {
		out = append(out, content.record)
	}
	return out
}

// current returns each row's current record (statementCurrentSource).
func (v *statementRowVersions) current() []corestore.StatementRecord {
	out := make([]corestore.StatementRecord, 0, len(v.histories))
	for _, key := range slices.Sorted(maps.Keys(v.histories)) {
		source := statementCurrentSource(v.histories[key].sightings,
			func(a, b statementRowSighting) bool {
				return a.report.generated.After(b.report.generated) || (a.report.generated.Equal(b.report.generated) &&
					strings.Compare(hexDigest(a.report.fileDigest), hexDigest(b.report.fileDigest)) > 0)
			},
			func(a, b statementRowSighting) bool {
				// Metadata is the per-report receipt: Edge acquisition,
				// reporting and financing read its generation as the proof of
				// a fresh report, so it always follows the newest file.
				return a.content.record.Kind != corestore.StatementRecordMetadata && a.content == b.content
			})
		out = append(out, source.report.stamp(source.content.record))
	}
	return out
}

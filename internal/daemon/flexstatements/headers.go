// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/flexstmt"
)

// Headers rebuilds what the stored metadata records say of their reports: the
// range, the generation and the sections each carried.
func Headers(records []corestore.StatementRecord) ([]flexstmt.Statement, error) {
	statements := make([]flexstmt.Statement, 0, len(records))
	for _, record := range records {
		if record.Kind != corestore.StatementRecordMetadata {
			return nil, fmt.Errorf("reporting projection returned an unexpected record kind")
		}
		// Reporting health consumes schema coverage, not position or financing
		// arrays. Those retain their full typed decoding in their own readers.
		var item struct {
			Version          int                        `json:"version"`
			QueryFingerprint string                     `json:"query_fingerprint,omitempty"`
			FromDate         time.Time                  `json:"from_date"`
			ToDate           time.Time                  `json:"to_date"`
			ManifestVersion  string                     `json:"manifest_version"`
			Coverage         []flexstmt.SectionCoverage `json:"coverage"`
			OptionalCoverage []flexstmt.SectionCoverage `json:"optional_coverage,omitempty"`
		}
		if err := json.Unmarshal(record.RawJSON, &item); err != nil || item.Version != ProjectionVersion ||
			item.FromDate.IsZero() || item.ToDate.IsZero() || item.FromDate.After(item.ToDate) ||
			item.QueryFingerprint != "" && !ValidQueryFingerprint(item.QueryFingerprint) {
			return nil, fmt.Errorf("decode reporting statement metadata projection")
		}
		statements = append(statements, flexstmt.Statement{
			AccountID: record.AccountKey, FromDate: item.FromDate.UTC(), ToDate: item.ToDate.UTC(),
			WhenGenerated: record.GeneratedAt.UTC(), ManifestVersion: item.ManifestVersion,
			Coverage:         append([]flexstmt.SectionCoverage(nil), item.Coverage...),
			OptionalCoverage: append([]flexstmt.SectionCoverage(nil), item.OptionalCoverage...),
		})
	}
	return statements, nil
}

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/publichttp"
	"github.com/osauer/canary/v5/internal/rpc"
)

const nasdaqAnnouncementLead = "Earnings announcement* for "

// nasdaqAnnouncementPrefix is the only accepted Nasdaq announcement lead. It
// deliberately binds the provider's fixed wording to the exact symbol used in
// the request so arbitrary text ending in a date can never become evidence.
func nasdaqAnnouncementPrefix(providerSymbol string) string {
	return nasdaqAnnouncementLead + providerSymbol + ":"
}

type earningsProviderError struct {
	status  string
	failure *rpc.SourceFailure
	detail  error
}

func (e *earningsProviderError) Error() string {
	if e == nil || e.detail == nil {
		return "earnings provider outcome"
	}
	return e.detail.Error()
}

func (e *earningsProviderError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.detail
}

func providerOutcomeError(status, code, stage string, retryable bool, detail error) error {
	var failure *rpc.SourceFailure
	if code != "" {
		failure = &rpc.SourceFailure{Code: code, Stage: stage, Retryable: retryable}
	}
	return &earningsProviderError{status: status, failure: failure, detail: detail}
}

func (c *Cache) fetchNasdaqProvider(ctx context.Context, sym string) (ProviderFetchResult, error) {
	entry, err := c.fetchOne(ctx, sym)
	if err == nil {
		return ProviderFetchResult{Status: rpc.EarningsStatusDate, Entry: entry}, nil
	}
	if providerErr, ok := errors.AsType[*earningsProviderError](err); ok {
		return ProviderFetchResult{Status: providerErr.status, Failure: providerErr.failure}, err
	}
	return TransportFailureResult(rpc.SourceFailureTransportFailed, rpc.SourceFailureStageNasdaqRequest, true, c.clock()), err
}

// TransportFailureResult is the result of a fetch that got no usable answer.
func TransportFailureResult(code, stage string, retryable bool, at time.Time) ProviderFetchResult {
	return ProviderFetchResult{
		Status:  rpc.EarningsStatusTransportFailure,
		Failure: &rpc.SourceFailure{Code: code, Stage: stage, FailedAt: at, Retryable: retryable},
	}
}

// fetchOne preserves the original focused fetch seam while returning typed
// provider errors that fetchNasdaqProvider can safely project into
// persistence.
func (c *Cache) fetchOne(ctx context.Context, sym string) (Entry, error) {
	providerSymbol := nasdaqSymbol(sym)
	if providerSymbol == "" {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusUnsupportedSecurity, "", "", false, errors.New("symbol unsupported by Nasdaq earnings provider"))
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	c.mu.Lock()
	fetchURL := c.fetchURL
	c.mu.Unlock()
	url := fmt.Sprintf(fetchURL, providerSymbol)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusTransportFailure, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqRequest, false, err)
	}
	publichttp.SetUserAgent(req)
	for k, v := range map[string]string{
		"Accept":          "application/json, text/plain, */*",
		"Accept-Language": "en-US,en;q=0.9",
	} {
		req.Header.Set(k, v)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusTransportFailure, nasdaqLostRequestCode(err), rpc.SourceFailureStageNasdaqRequest, true, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return Entry{}, providerOutcomeError(rpc.EarningsStatusTransportFailure, rpc.SourceFailureProtocolRejected, rpc.SourceFailureStageNasdaqRequest, retryable, fmt.Errorf("status %d", resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusTransportFailure, nasdaqLostRequestCode(err), rpc.SourceFailureStageNasdaqRequest, true, err)
	}
	return parseNasdaqEarnings(body, providerSymbol, c.clock())
}

// nasdaqLostRequestCode types a request that got no complete HTTP answer. A
// reset the publisher sent is its refusal, as an HTTP refusal is. Every such
// failure is retryable whatever its code, so the code never moves the retry.
func nasdaqLostRequestCode(err error) string {
	switch transportCause(err) {
	case causeStreamReset:
		return rpc.SourceFailureProtocolRejected
	case causeTimeout:
		return rpc.SourceFailureTimeout
	}
	return rpc.SourceFailureTransportFailed
}

// parseNasdaqEarnings accepts only the observed authority envelope and typed
// announcement grammar for the exact provider symbol requested. Both a strict
// future date and a no-date publication require data.status to be absent and
// top-level status.rCode=200; they differ only in whether a date follows the
// exactly one trailing ASCII space after the symbol-bound prefix. Missing,
// null, empty, elapsed, or any other announcement is a format change.
// Top-level status is also authoritative for the explicit data:null
// unsupported envelope.
func parseNasdaqEarnings(body []byte, providerSymbol string, now time.Time) (Entry, error) {
	if !json.Valid(body) {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqDecode, false, errors.New("nasdaq payload is not valid JSON"))
	}
	top, err := decodeExactAuthorityObject(body, "data", "status")
	if err != nil {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq payload has invalid authority fields"))
	}
	dataRaw, hasData := top["data"]
	if !hasData {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq payload has no explicit data field"))
	}
	if jsonRawIsNull(dataRaw) {
		statusRaw, hasStatus := top["status"]
		if rCode, ok := nasdaqStatusCode(statusRaw); hasStatus && ok && rCode == http.StatusBadRequest {
			return Entry{}, providerOutcomeError(rpc.EarningsStatusUnsupportedSecurity, "", "", false, errors.New("nasdaq reports unsupported security"))
		}
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq null data has no supported typed status"))
	}
	data, err := decodeExactAuthorityObject(dataRaw, "announcement", "status")
	if err != nil {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq payload has invalid data object"))
	}
	announcementRaw, hasAnnouncement := data["announcement"]
	if !hasAnnouncement || jsonRawIsNull(announcementRaw) {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq announcement is absent"))
	}
	var announcement string
	if err := json.Unmarshal(announcementRaw, &announcement); err != nil {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq announcement has invalid type"))
	}
	if announcement == "" {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq announcement is empty"))
	}
	if !validNasdaqProviderSymbol(providerSymbol) {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq announcement format changed"))
	}
	if _, hasDataStatus := data["status"]; hasDataStatus {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq payload has conflicting status authority"))
	}
	topStatusRaw, hasTopStatus := top["status"]
	rCode, ok := nasdaqStatusCode(topStatusRaw)
	if !hasTopStatus || !ok || rCode != http.StatusOK {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq payload status is inconsistent with data"))
	}
	prefix, matched := matchNasdaqAnnouncementPrefix(announcement, providerSymbol)
	if !matched {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq announcement format changed"))
	}
	if announcement == prefix+" " {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusNoDatePublished, "", "", false, errors.New("nasdaq published no earnings date"))
	}
	dateText, ok := strings.CutPrefix(announcement, prefix+" ")
	if !ok || dateText == "" {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq announcement format changed"))
	}
	t, ok := parseNasdaqAnnouncementDate(dateText)
	if !ok {
		return Entry{}, providerOutcomeError(rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageNasdaqSchema, false, errors.New("nasdaq announcement date is invalid"))
	}
	if t.Format(time.DateOnly) < calendarDate(now) {
		// The vendor still carries last quarter's date. That is the ordinary gap
		// between a report and the next date being published — the same fact the
		// Resolution ladder already reads as date_elapsed on a cached entry, not
		// a grammar break. Calling it a format change cost the name a 24-hour
		// non-retryable lockout and degraded the whole earnings source with it.
		return Entry{}, providerOutcomeError(rpc.EarningsStatusNoDatePublished, "", "", false, errors.New("nasdaq announcement date has elapsed"))
	}
	return Entry{Date: t.Format(time.DateOnly), ObservedAt: now}, nil
}

// matchNasdaqAnnouncementPrefix returns the symbol-bound prefix the
// announcement actually carries. Nasdaq answers a dotted class-share request
// but echoes some issuers with a slash: `BRK.B` comes back as `BRK/B` while
// `BF.B` and `LEN.B` keep the dot, so it is per-issuer and cannot be decided
// from the symbol's shape. The slash is accepted only where the requested
// symbol had a dot, position for position, which leaves the announcement
// bound to the security that was asked for: every other byte must still match,
// so a different class, a missing separator, or an unrelated symbol is a
// refusal exactly as before.
func matchNasdaqAnnouncementPrefix(announcement, providerSymbol string) (string, bool) {
	spellings := []string{providerSymbol}
	if slashed := strings.ReplaceAll(providerSymbol, ".", "/"); slashed != providerSymbol {
		spellings = append(spellings, slashed)
	}
	for _, spelling := range spellings {
		prefix := nasdaqAnnouncementPrefix(spelling)
		if strings.HasPrefix(announcement, prefix+" ") {
			return prefix, true
		}
	}
	return "", false
}

// parseNasdaqAnnouncementDate reads the two spellings the endpoint publishes:
// a scheduled date carries a zero-padded day, a Zacks-estimated one does not.
// Each spelling must round-trip its own layout exactly, so anything else stays
// a refusal rather than a guess.
func parseNasdaqAnnouncementDate(dateText string) (time.Time, bool) {
	for _, layout := range []string{"Jan 2, 2006", "Jan 02, 2006"} {
		if t, err := time.Parse(layout, dateText); err == nil && t.Format(layout) == dateText {
			return t, true
		}
	}
	return time.Time{}, false
}

func nasdaqStatusCode(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 || jsonRawIsNull(raw) {
		return 0, false
	}
	status, err := decodeExactAuthorityObject(raw, "rCode")
	if err != nil {
		return 0, false
	}
	rawCode, ok := status["rCode"]
	if !ok || jsonRawIsNull(rawCode) {
		return 0, false
	}
	var rCode int
	if err := json.Unmarshal(rawCode, &rCode); err != nil {
		return 0, false
	}
	return rCode, true
}

// decodeExactAuthorityObject reads only the named authority fields while
// tolerating unrelated provider prose. Authority names are exact ASCII
// contracts: duplicate or case-folded aliases are equivocation and fail.
func decodeExactAuthorityObject(raw []byte, authorityKeys ...string) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') {
		return nil, errors.New("authority value is not an object")
	}
	authority := make(map[string]struct{}, len(authorityKeys))
	for _, key := range authorityKeys {
		authority[key] = struct{}{}
	}
	fields := make(map[string]json.RawMessage, len(authorityKeys))
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, errors.New("authority object key is invalid")
		}
		key, ok := token.(string)
		if !ok {
			return nil, errors.New("authority object key is invalid")
		}
		matched := ""
		for expected := range authority {
			if key == expected {
				matched = expected
				break
			}
			if strings.EqualFold(key, expected) {
				return nil, errors.New("authority object key has invalid case")
			}
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, errors.New("authority object value is invalid")
		}
		if matched == "" {
			continue
		}
		if _, duplicate := fields[matched]; duplicate {
			return nil, errors.New("authority object key is duplicated")
		}
		fields[matched] = append(json.RawMessage(nil), value...)
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return nil, errors.New("authority object is incomplete")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("authority object has trailing JSON")
	}
	return fields, nil
}

func jsonRawIsNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// rejectDuplicateJSONKeys closes the duplicate-key gap left by encoding/json's
// last-value-wins behavior. Errors never echo object keys because persisted
// maps may be keyed by private held symbols.
func rejectDuplicateJSONKeys(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := scanUniqueJSONValue(decoder); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("earnings authority has trailing JSON")
	}
	return nil
}

func scanUniqueJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return errors.New("earnings authority is not valid JSON")
	}
	delim, isDelim := token.(json.Delim)
	if !isDelim {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		seenKeys := make([]string, 0)
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return errors.New("earnings authority object key is invalid")
			}
			key, ok := keyToken.(string)
			if !ok {
				return errors.New("earnings authority object key is invalid")
			}
			if _, duplicate := seen[key]; duplicate {
				return errors.New("earnings authority has a duplicate object key")
			}
			for _, prior := range seenKeys {
				if strings.EqualFold(prior, key) {
					return errors.New("earnings authority has an ambiguous object key")
				}
			}
			seen[key] = struct{}{}
			seenKeys = append(seenKeys, key)
			if err := scanUniqueJSONValue(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim('}') {
			return errors.New("earnings authority object is incomplete")
		}
		return nil
	case '[':
		for decoder.More() {
			if err := scanUniqueJSONValue(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim(']') {
			return errors.New("earnings authority array is incomplete")
		}
		return nil
	default:
		return errors.New("earnings authority has an unexpected delimiter")
	}
}

// calendarDate is now's date in New York, where earnings dates are kept.

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketevents

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// borrowFeeFTPSource is the IBKR short-stock FTP distribution: endpoints in
// preference order, the published anonymous login, the file and the time
// budgets of one attempt.
type borrowFeeFTPSource struct {
	endpoints       []string
	user, pass      string
	path            string
	dial            func(ctx context.Context, network, addr string) (net.Conn, error)
	controlTimeout  time.Duration
	transferTimeout time.Duration
}

// ibkrBorrowFeeFTP is the production source. ftp3 is the host IBKR documents
// for the file; ftp2 is an IBKR-operated mirror that serves the same files to
// the same published login. Tests replace the dialer and budgets.
var ibkrBorrowFeeFTP = borrowFeeFTPSource{
	endpoints:       []string{"ftp3.interactivebrokers.com", "ftp2.interactivebrokers.com"},
	user:            "shortstock",
	path:            "usa.txt",
	dial:            (&net.Dialer{Timeout: ftpDialTimeout}).DialContext,
	controlTimeout:  ftpControlTimeout,
	transferTimeout: ftpTransferTimeout,
}

// fetch tries each endpoint once, starting with the one that served
// lastSourceURL, and records the serving endpoint as the entry's source URL.
// When every endpoint fails it returns the failure that progressed furthest,
// so an always-dark endpoint cannot mask how a reachable one failed.
func (s borrowFeeFTPSource) fetch(ctx context.Context, lastSourceURL string) (BorrowFeeEntry, error) {
	var failure error
	for _, host := range s.endpointOrder(lastSourceURL) {
		entry, err := s.fetchEndpoint(ctx, host)
		if err == nil {
			return entry, nil
		}
		if ctx.Err() != nil {
			return BorrowFeeEntry{}, ctx.Err()
		}
		if failure == nil || borrowFeeFailureProgress(err) >= borrowFeeFailureProgress(failure) {
			failure = err
		}
	}
	if failure == nil {
		failure = NewBorrowFeeFetchError(rpc.SourceFailureTransportFailed, rpc.SourceFailureStageFTPControlConnect, true)
	}
	return BorrowFeeEntry{}, failure
}

func (s borrowFeeFTPSource) endpointOrder(lastSourceURL string) []string {
	order := slices.Clone(s.endpoints)
	u, err := url.Parse(lastSourceURL)
	if err != nil {
		return order
	}
	if i := slices.Index(order, u.Hostname()); i > 0 {
		preferred := order[i]
		order = slices.Insert(slices.Delete(order, i, i+1), 0, preferred)
	}
	return order
}

// fetchEndpoint reconnects once when the greeting or login times out, which
// IBKR's mirror does intermittently, before the caller fails over.
func (s borrowFeeFTPSource) fetchEndpoint(ctx context.Context, host string) (BorrowFeeEntry, error) {
	addr := net.JoinHostPort(host, "21")
	body, err := s.retrieve(ctx, addr)
	if borrowFeeFTPReconnects(err) && ctx.Err() == nil {
		body, err = s.retrieve(ctx, addr)
	}
	var entry BorrowFeeEntry
	if err == nil {
		entry, err = parseIBKRBorrowFeeDownload(body, "ftp://"+host+"/"+s.path)
	}
	if sourceErr, ok := errors.AsType[*borrowFeeFetchError](err); ok {
		sourceErr.endpoint = host
	}
	return entry, err
}

func borrowFeeFTPReconnects(err error) bool {
	sourceErr, ok := errors.AsType[*borrowFeeFetchError](err)
	return ok && sourceErr.code == rpc.SourceFailureTimeout &&
		(sourceErr.stage == rpc.SourceFailureStageFTPGreeting || sourceErr.stage == rpc.SourceFailureStageFTPAuthenticate)
}

// borrowFeeFailureProgress ranks a fetch failure by how far the session got.
func borrowFeeFailureProgress(err error) int {
	sourceErr, ok := errors.AsType[*borrowFeeFetchError](err)
	if !ok {
		return -1
	}
	return slices.Index([]string{
		rpc.SourceFailureStageFTPControlConnect, rpc.SourceFailureStageFTPGreeting,
		rpc.SourceFailureStageFTPAuthenticate, rpc.SourceFailureStageFTPPassiveNegotiate,
		rpc.SourceFailureStageFTPPassiveConnect, rpc.SourceFailureStageFTPRetrieve,
		rpc.SourceFailureStageBorrowParse,
	}, sourceErr.stage)
}

func parseIBKRBorrowFeeDownload(body, endpoint string) (BorrowFeeEntry, error) {
	entry, err := parseIBKRBorrowFees(body)
	if err != nil {
		return BorrowFeeEntry{}, err
	}
	entry.SourceURL = strings.TrimSpace(endpoint)
	if entry.SourceURL == "" {
		return BorrowFeeEntry{}, NewBorrowFeeFetchError(rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageBorrowParse, true)
	}
	return entry, nil
}

// parseIBKRBorrowFees parses IBKR's pipe-delimited short-stock file. The format
// has no quoting, so a quote inside a security name is literal text. The
// #BOF/#SYM envelope is strict and a published #EOF row count must equal the
// data lines; a malformed data row is skipped and counted instead of rejecting
// the file.
func parseIBKRBorrowFees(body string) (BorrowFeeEntry, error) {
	invalid := NewBorrowFeeFetchError(rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageBorrowParse, true)
	entry := BorrowFeeEntry{Symbols: map[string]BorrowFeeRecord{}}
	seenBOF, seenHeader, seenEOF := false, false, false
	dataRows := 0
	for line := range strings.Lines(body) {
		line = strings.TrimRight(line, "\r\n")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if seenEOF {
			return BorrowFeeEntry{}, invalid
		}
		fields := strings.Split(line, "|")
		switch tag := strings.TrimSpace(fields[0]); {
		case tag == "#BOF":
			if seenBOF || len(fields) < 3 {
				return BorrowFeeEntry{}, invalid
			}
			entry.AsOf = parseIBKRBorrowFeeAsOf(fields[1], fields[2])
			if entry.AsOf.IsZero() {
				return BorrowFeeEntry{}, invalid
			}
			seenBOF = true
			continue
		case tag == "#SYM":
			if seenHeader || !validIBKRBorrowFeeHeader(fields) {
				return BorrowFeeEntry{}, invalid
			}
			seenHeader = true
			continue
		case tag == "#EOF":
			if len(fields) > 1 && strings.TrimSpace(fields[1]) != "" {
				count, err := strconv.Atoi(strings.TrimSpace(fields[1]))
				if err != nil || count != dataRows {
					return BorrowFeeEntry{}, invalid
				}
			}
			seenEOF = true
			continue
		case strings.HasPrefix(tag, "#"):
			continue
		}
		if !seenBOF || !seenHeader {
			return BorrowFeeEntry{}, invalid
		}
		dataRows++
		record, ok := parseIBKRBorrowFeeRow(fields)
		if !ok {
			entry.SkippedRows++
			continue
		}
		entry.Symbols[record.Symbol] = record
	}
	if !seenBOF || !seenHeader || entry.AsOf.IsZero() || len(entry.Symbols) == 0 {
		return BorrowFeeEntry{}, invalid
	}
	return entry, nil
}

func parseIBKRBorrowFeeRow(fields []string) (BorrowFeeRecord, bool) {
	if len(fields) < 8 {
		return BorrowFeeRecord{}, false
	}
	record := BorrowFeeRecord{
		Symbol:   wording.Code(fields[0]),
		Currency: strings.TrimSpace(fields[1]),
		Name:     strings.TrimSpace(fields[2]),
		ConID:    strings.TrimSpace(fields[3]),
		ISIN:     strings.TrimSpace(fields[4]),
	}
	var rebateOK, feeOK, availableOK bool
	record.RebateRate, record.RebateRateUnpublished, rebateOK = parseIBKRBorrowFeeRate(fields[5])
	record.FeeRate, record.FeeRateUnpublished, feeOK = parseIBKRBorrowFeeRate(fields[6])
	record.Available, record.AvailableLowerBound, availableOK = parseIBKRBorrowAvailable(fields[7])
	return record, record.Symbol != "" && rebateOK && feeOK && availableOK
}

// parseIBKRBorrowFeeRate reads a percentage rate; "NA" is a published absence.
func parseIBKRBorrowFeeRate(raw string) (rate float64, unpublished, ok bool) {
	if strings.EqualFold(strings.TrimSpace(raw), "NA") {
		return 0, true, true
	}
	rate, ok = parseFloatField(raw)
	return rate, false, ok
}

// parseIBKRBorrowAvailable reads a share count; ">N" publishes only a lower bound.
func parseIBKRBorrowAvailable(raw string) (available int64, lowerBound, ok bool) {
	raw, lowerBound = strings.CutPrefix(strings.TrimSpace(raw), ">")
	available, ok = parseIntField(raw)
	return available, lowerBound, ok && available >= 0
}

func validIBKRBorrowFeeHeader(rec []string) bool {
	want := []string{"#SYM", "CUR", "NAME", "CON", "ISIN", "REBATERATE", "FEERATE", "AVAILABLE"}
	if len(rec) < len(want) {
		return false
	}
	for i, field := range want {
		if strings.ToUpper(strings.TrimSpace(rec[i])) != field {
			return false
		}
	}
	return true
}

type borrowFeeFetchError struct {
	code      string
	stage     string
	retryable bool
	// endpoint names the failing host for the operator log only; the typed
	// failure never carries it.
	endpoint string
}

func NewBorrowFeeFetchError(code, stage string, retryable bool) error {
	return &borrowFeeFetchError{code: code, stage: stage, retryable: retryable}
}

func (e *borrowFeeFetchError) Error() string {
	if e == nil {
		return "failed at ftp_control_connect (transport_failed)"
	}
	return fmt.Sprintf("failed at %s (%s)", e.stage, e.code)
}

func borrowFeeTransportFetchError(stage string, err error) error {
	code := rpc.SourceFailureTransportFailed
	var dnsErr *net.DNSError
	switch {
	case errors.As(err, &dnsErr):
		code = rpc.SourceFailureDNSFailed
	case errors.Is(err, context.DeadlineExceeded):
		code = rpc.SourceFailureTimeout
	case errors.Is(err, syscall.ECONNREFUSED):
		code = rpc.SourceFailureConnectionRefused
	default:
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			code = rpc.SourceFailureTimeout
		}
	}
	return NewBorrowFeeFetchError(code, stage, true)
}

func borrowFeeFTPResponseFetchError(stage string, err error) error {
	var netErr net.Error
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &netErr) {
		return borrowFeeTransportFetchError(stage, err)
	}
	return NewBorrowFeeFetchError(rpc.SourceFailureProtocolRejected, stage, true)
}

func parseIBKRBorrowFeeAsOf(rawDate, rawTime string) time.Time {
	raw := strings.TrimSpace(rawDate) + " " + strings.TrimSpace(rawTime)
	ny := marketcal.NewYork()
	if t, err := time.ParseInLocation("2006.01.02 15:04:05", raw, ny); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

// retrieve downloads s.path over one FTP session at addr. Every control
// command and reply has its own deadline and the passive transfer has a
// separate budget; ctx bounds both, and cancellation closes the sockets.
func (s borrowFeeFTPSource) retrieve(ctx context.Context, addr string) (string, error) {
	control, err := s.dial(ctx, "tcp", addr)
	if err != nil {
		return "", borrowFeeTransportFetchError(rpc.SourceFailureStageFTPControlConnect, err)
	}
	defer control.Close()
	stopControl := context.AfterFunc(ctx, func() { _ = control.Close() })
	defer stopControl()
	reader := bufio.NewReader(control)
	// exchange sends cmd, if any, and reads its reply within one control deadline.
	exchange := func(stage, cmd string) (int, string, error) {
		_ = control.SetDeadline(ftpDeadline(ctx, s.controlTimeout))
		if cmd != "" {
			if err := writeFTPCommand(control, cmd); err != nil {
				return 0, "", borrowFeeTransportFetchError(stage, err)
			}
		}
		code, line, err := readFTPResponse(reader)
		if err != nil {
			return 0, "", borrowFeeFTPResponseFetchError(stage, err)
		}
		return code, line, nil
	}
	rejected := func(stage string) error {
		return NewBorrowFeeFetchError(rpc.SourceFailureProtocolRejected, stage, true)
	}

	if code, _, err := exchange(rpc.SourceFailureStageFTPGreeting, ""); err != nil {
		return "", err
	} else if code != 220 {
		return "", rejected(rpc.SourceFailureStageFTPGreeting)
	}
	code, _, err := exchange(rpc.SourceFailureStageFTPAuthenticate, "USER "+s.user)
	if err != nil {
		return "", err
	}
	if code == 331 {
		if code, _, err = exchange(rpc.SourceFailureStageFTPAuthenticate, "PASS "+s.pass); err != nil {
			return "", err
		}
	}
	if code != 230 {
		return "", NewBorrowFeeFetchError(rpc.SourceFailureAuthenticationRejected, rpc.SourceFailureStageFTPAuthenticate, true)
	}
	if code, _, err := exchange(rpc.SourceFailureStageFTPPassiveNegotiate, "TYPE I"); err != nil {
		return "", err
	} else if code != 200 {
		return "", rejected(rpc.SourceFailureStageFTPPassiveNegotiate)
	}
	code, line, err := exchange(rpc.SourceFailureStageFTPPassiveNegotiate, "PASV")
	if err != nil {
		return "", err
	}
	if code != 227 {
		return "", rejected(rpc.SourceFailureStageFTPPassiveNegotiate)
	}
	dataAddr, err := ftpPassiveAddr(line)
	if err != nil {
		return "", rejected(rpc.SourceFailureStageFTPPassiveNegotiate)
	}
	data, err := s.dial(ctx, "tcp", dataAddr)
	if err != nil {
		return "", borrowFeeTransportFetchError(rpc.SourceFailureStageFTPPassiveConnect, err)
	}
	defer data.Close()
	stopData := context.AfterFunc(ctx, func() { _ = data.Close() })
	defer stopData()
	if code, _, err := exchange(rpc.SourceFailureStageFTPRetrieve, "RETR "+s.path); err != nil {
		return "", err
	} else if code != 125 && code != 150 {
		return "", rejected(rpc.SourceFailureStageFTPRetrieve)
	}
	_ = data.SetDeadline(ftpDeadline(ctx, s.transferTimeout))
	const maxBorrowFeeBytes = 16 << 20
	body, readErr := io.ReadAll(io.LimitReader(data, maxBorrowFeeBytes+1))
	closeErr := data.Close()
	if readErr != nil {
		return "", borrowFeeTransportFetchError(rpc.SourceFailureStageFTPRetrieve, readErr)
	}
	if len(body) > maxBorrowFeeBytes {
		return "", NewBorrowFeeFetchError(rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageFTPRetrieve, true)
	}
	if closeErr != nil {
		return "", borrowFeeTransportFetchError(rpc.SourceFailureStageFTPRetrieve, closeErr)
	}
	if code, _, err := exchange(rpc.SourceFailureStageFTPRetrieve, ""); err != nil {
		return "", err
	} else if code != 226 {
		return "", rejected(rpc.SourceFailureStageFTPRetrieve)
	}
	_ = writeFTPCommand(control, "QUIT")
	return string(body), nil
}

// ftpDeadline is budget from now, capped by ctx's deadline.
func ftpDeadline(ctx context.Context, budget time.Duration) time.Time {
	deadline := time.Now().Add(budget)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		return dl
	}
	return deadline
}

func readFTPResponse(reader *bufio.Reader) (int, string, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return 0, "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if len(line) < 3 {
		return 0, line, fmt.Errorf("short FTP response")
	}
	code, err := strconv.Atoi(line[:3])
	if err != nil {
		return 0, line, err
	}
	if len(line) > 3 && line[3] == '-' {
		prefix := line[:3] + " "
		for {
			next, err := reader.ReadString('\n')
			if err != nil {
				return code, line, err
			}
			next = strings.TrimRight(next, "\r\n")
			line += "\n" + next
			if strings.HasPrefix(next, prefix) {
				break
			}
		}
	}
	return code, line, nil
}

func writeFTPCommand(conn net.Conn, cmd string) error {
	_, err := fmt.Fprintf(conn, "%s\r\n", cmd)
	return err
}

func ftpPassiveAddr(line string) (string, error) {
	match := regexp.MustCompile(`\((\d+),(\d+),(\d+),(\d+),(\d+),(\d+)\)`).FindStringSubmatch(line)
	if len(match) != 7 {
		return "", fmt.Errorf("parse PASV address from %q", line)
	}
	parts := make([]byte, 6)
	for i := 1; i < len(match); i++ {
		v, err := strconv.ParseUint(match[i], 10, 8)
		if err != nil {
			return "", fmt.Errorf("parse PASV address from %q: part %d out of byte range: %w", line, i, err)
		}
		parts[i-1] = byte(v)
	}
	host := net.IPv4(parts[0], parts[1], parts[2], parts[3]).String()
	port := int(parts[4])*256 + int(parts[5])
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

func parseFloatField(raw string) (float64, bool) {
	raw = strings.TrimSpace(strings.TrimSuffix(raw, "%"))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	return v, err == nil && !math.IsNaN(v) && !math.IsInf(v, 0)
}

func parseIntField(raw string) (int64, bool) {
	raw = strings.TrimSpace(strings.ReplaceAll(raw, ",", ""))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	return v, err == nil
}

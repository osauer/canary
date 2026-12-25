// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	sendRequestURL  = "https://ndcdyn.interactivebrokers.com/AccountManagement/FlexWebService/SendRequest"
	getStatementURL = "https://ndcdyn.interactivebrokers.com/AccountManagement/FlexWebService/GetStatement"
	userAgent       = "canary-flex-reconciliation/1"
	pollInterval    = 10 * time.Second
	// PollAttempts is how often a report under generation is asked for.
	PollAttempts = 30
	httpTimeout  = 30 * time.Second
	// Timeout bounds one whole request.
	// One SendRequest plus every documented GetStatement attempt may each
	// consume the HTTP timeout. Keep the outer budget larger than that exact
	// contract instead of silently cutting the poll loop short.
	Timeout = (PollAttempts+1)*httpTimeout + (PollAttempts-1)*pollInterval + time.Minute
)

type serviceEnvelope struct {
	XMLName       xml.Name `xml:"FlexStatementResponse"`
	Status        string   `xml:"Status"`
	ReferenceCode string   `xml:"ReferenceCode"`
	URL           string   `xml:"Url"`
	ErrorCode     string   `xml:"ErrorCode"`
	ErrorMessage  string   `xml:"ErrorMessage"`
}

// fetchReport performs only the broker protocol and
// returns one complete report in memory. The lane is held around it.
func fetchReport(ctx context.Context, from, to time.Time, pollAttempts int, queryID, tokenPath string) ([]byte, error) {
	tokenBytes, err := os.ReadFile(stateio.ExpandUserPath(tokenPath))
	if err != nil {
		return nil, &Failure{Reason: rpc.ReconReportReasonTokenMissing, Detail: "Flex token is unavailable"}
	}
	token := strings.TrimSpace(string(tokenBytes))
	if token == "" {
		return nil, &Failure{Reason: rpc.ReconReportReasonTokenMissing, Detail: "Flex token is unavailable"}
	}
	client := &http.Client{Timeout: httpTimeout}

	env, err := serviceCall(ctx, client, sendRequestURL, url.Values{
		"t": {token}, "q": {queryID}, "v": {"3"},
		"fd": {from.Format("20060102")}, "td": {to.Format("20060102")},
	})
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(env.Status, "Success") || strings.TrimSpace(env.ReferenceCode) == "" {
		return nil, envelopeFailure(env.ErrorCode)
	}

	var raw []byte
	for attempt := range pollAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, &Failure{Reason: rpc.ReconReportReasonNetworkUnavailable, Retryable: true, Detail: "Flex report check timed out"}
			case <-time.After(pollInterval):
			}
		}
		// The response URL is legacy and untrusted. Always use the fixed IBKR
		// endpoint rather than following a broker-authored arbitrary host.
		body, err := rawCall(ctx, client, getStatementURL, url.Values{"t": {token}, "q": {env.ReferenceCode}, "v": {"3"}})
		if err != nil {
			return nil, err
		}
		if strings.Contains(string(body), "<FlexStatementResponse") {
			var progress serviceEnvelope
			if xml.Unmarshal(body, &progress) == nil && progress.ErrorCode == "1019" {
				continue // statement generation in progress
			}
			var code string
			if xml.Unmarshal(body, &progress) == nil {
				code = progress.ErrorCode
			}
			return nil, envelopeFailure(code)
		}
		raw = body
		break
	}
	if raw == nil {
		return nil, &Failure{Reason: rpc.ReconReportReasonReportNotReady, Retryable: true, Detail: "Flex report is still being generated"}
	}
	return raw, nil
}

// serviceCall performs one envelope-returning call. IBKR requires query
// parameters on a GET; rawCall refuses redirects and errors never include
// the request URL or parameters.
func serviceCall(ctx context.Context, client *http.Client, endpoint string, params url.Values) (*serviceEnvelope, error) {
	body, err := rawCall(ctx, client, endpoint, params)
	if err != nil {
		return nil, err
	}
	var env serviceEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		return nil, &Failure{Reason: rpc.ReconReportReasonResponseInvalid, Retryable: true, Detail: "IBKR returned an unrecognized Flex response"}
	}
	return &env, nil
}

func rawCall(ctx context.Context, client *http.Client, endpoint string, params url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return nil, &Failure{Reason: rpc.ReconReportReasonResponseInvalid, Retryable: true, Detail: "Flex request could not be built"}
	}
	req.Header.Set("User-Agent", userAgent)
	if client == nil {
		client = &http.Client{}
	}
	redirectSafe := *client
	redirectSafe.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := redirectSafe.Do(req)
	if err != nil {
		return nil, &Failure{Reason: rpc.ReconReportReasonNetworkUnavailable, Retryable: true, Detail: "IBKR Flex service could not be reached"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		reason := rpc.ReconReportReasonNetworkUnavailable
		if resp.StatusCode == http.StatusTooManyRequests {
			reason = rpc.ReconReportReasonRateLimited
		}
		return nil, &Failure{Reason: reason, Retryable: true, Detail: fmt.Sprintf("IBKR Flex service returned HTTP %d", resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, &Failure{Reason: rpc.ReconReportReasonNetworkUnavailable, Retryable: true, Detail: "IBKR Flex response could not be read"}
	}
	return body, nil
}

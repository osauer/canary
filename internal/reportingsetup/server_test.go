// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reportingsetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/flexstmt"
	"github.com/osauer/canary/v4/internal/rpc"
)

func TestLoopbackSetupServerRejectsUnauthenticatedAndCrossOriginRequests(t *testing.T) {
	srv, err := Start(Options{
		Callbacks: Callbacks{
			Validate: func(context.Context, string, []byte) (*rpc.ReportingValidationResult, string, func(), error) {
				t.Fatal("validate called on rejected request")
				return nil, "", nil, nil
			},
			Activate: func(context.Context, string, string) (Activation, error) {
				t.Fatal("activate called on rejected request")
				return Activation{}, nil
			},
		},
		IdleTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Page without nonce must be rejected.
	resp, err := http.Get("http://" + srv.Addr() + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unauthenticated GET / status = %d, want 403", resp.StatusCode)
	}

	// Wrong Host (DNS rebinding) must be rejected.
	req, _ := http.NewRequest(http.MethodGet, srv.LaunchURL(), nil)
	req.Host = "evil.example.com"
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong-host GET status = %d, want 403", resp.StatusCode)
	}

	// Establish valid session cookie.
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	resp, err = client.Get(srv.LaunchURL())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Connect your IBKR statements") {
		t.Fatalf("authenticated GET status = %d", resp.StatusCode)
	}
	// IBKR's "Configure Query with AI" input has a hard 200-character limit.
	const marker = `<div class="prompt-box" id="aiPrompt">`
	_, after, ok := strings.Cut(string(body), marker)
	if !ok {
		t.Fatal("missing aiPrompt element in page.html")
	}
	prompt, _, ok := strings.Cut(after, "</div>")
	if !ok || len(prompt) == 0 || len(prompt) > 200 {
		t.Fatalf("aiPrompt length = %d, must be 1..200 characters for IBKR Configure with AI", len(prompt))
	}
	if strings.Contains(string(body), ".hint strong { display: block") {
		t.Fatal("regression: .hint strong display:block breaks inline bold text in Card 2")
	}

	// Cross-origin POST must be rejected even with session cookie.
	postReq, _ := http.NewRequest(http.MethodPost, "http://"+srv.Addr()+"/api/connect", strings.NewReader(`{"query_id":"123","token":"secret"}`))
	postReq.Header.Set("Origin", "https://evil.example.com")
	postReq.Header.Set("X-Canary-Setup", "1")
	resp, err = client.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST status = %d, want 403", resp.StatusCode)
	}
}

func TestLoopbackSetupServerConnectsAndAutoAcceptsQuietAccount(t *testing.T) {
	cleaned := false
	activatedQuery := ""
	srv, err := Start(Options{
		Callbacks: Callbacks{
			Validate: func(_ context.Context, queryID string, token []byte) (*rpc.ReportingValidationResult, string, func(), error) {
				if queryID != "123456" || string(token) != "synthetic-token" {
					t.Errorf("unexpected credentials: query=%q", queryID)
				}
				return &rpc.ReportingValidationResult{
					SchemaVersion:    rpc.ReportingSchemaVersion,
					Outcome:          rpc.ReportingValidationUnproved,
					Reason:           rpc.ReportingReasonAbsentSectionsUnproved,
					ManifestVersion:  flexstmt.ManifestVersion,
					ReadyForRotation: true,
					Requirements: []rpc.ReportingSectionRequirement{
						{Key: "equity", Label: "Net Asset Value (NAV) Summary in Base", Status: flexstmt.QueryRequirementObserved, Fields: []string{"total"}},
						{Key: "transfers", Label: "Transfers", Status: flexstmt.QueryRequirementAbsent, Fields: []string{"date"}},
					},
					OptionalSections: []rpc.ReportingOptionalSection{
						{Key: "cash_report", Label: "Cash Report", Purpose: "FX", Status: flexstmt.QueryRequirementObserved},
					},
				}, "/tmp/candidate-token", func() { cleaned = true }, nil
			},
			Activate: func(_ context.Context, queryID, candidatePath string) (Activation, error) {
				activatedQuery = queryID + ":" + candidatePath
				return Activation{Message: "Connected and fetching statements.", Saved: true}, nil
			},
		},
		IdleTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	resp, err := client.Get(srv.LaunchURL())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	payload, _ := json.Marshal(connectRequest{QueryID: "123456", Token: "synthetic-token"})
	postReq, _ := http.NewRequest(http.MethodPost, "http://"+srv.Addr()+"/api/connect", bytes.NewReader(payload))
	postReq.Header.Set("Origin", "http://"+srv.Addr())
	postReq.Header.Set("X-Canary-Setup", "1")
	postReq.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	var out connectResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if out.Status != "connected" || activatedQuery != "123456:/tmp/candidate-token" || cleaned {
		t.Fatalf("unexpected connect result=%+v activated=%q cleaned=%v", out, activatedQuery, cleaned)
	}
	if !srv.Wait(t.Context()) {
		t.Fatal("Wait() reported not connected")
	}
}

func readyValidation(cleaned *bool) func(context.Context, string, []byte) (*rpc.ReportingValidationResult, string, func(), error) {
	return func(context.Context, string, []byte) (*rpc.ReportingValidationResult, string, func(), error) {
		return &rpc.ReportingValidationResult{
			SchemaVersion:    rpc.ReportingSchemaVersion,
			Outcome:          rpc.ReportingValidationReady,
			ManifestVersion:  flexstmt.ManifestVersion,
			ReadyForRotation: true,
		}, "/tmp/candidate-token", func() { *cleaned = true }, nil
	}
}

// sessionClient returns a client holding the setup session cookie.
func sessionClient(t *testing.T, srv *Server) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	resp, err := client.Get(srv.LaunchURL())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return client
}

func connectRequestFor(ctx context.Context, srv *Server) *http.Request {
	payload, _ := json.Marshal(connectRequest{QueryID: "123456", Token: "synthetic-token"})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+srv.Addr()+"/api/connect", bytes.NewReader(payload))
	req.Header.Set("Origin", "http://"+srv.Addr())
	req.Header.Set("X-Canary-Setup", "1")
	req.Header.Set("Content-Type", "application/json")
	return req
}

// Once the config names the candidate token, a failed restart must not
// delete that file: the next daemon start reads it.
func TestSavedTokenSurvivesFailedRestart(t *testing.T) {
	cleaned := false
	srv, err := Start(Options{Callbacks: Callbacks{
		Validate: readyValidation(&cleaned),
		Activate: func(context.Context, string, string) (Activation, error) {
			return Activation{Saved: true}, errors.New("restart failed")
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	resp, err := sessionClient(t, srv).Do(connectRequestFor(t.Context(), srv))
	if err != nil {
		t.Fatal(err)
	}
	var out connectResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cleaned {
		t.Fatal("the token file the config now names was removed")
	}
	if out.Status != "error" || !strings.Contains(out.Message, "saved") || !strings.Contains(out.Message, "canary restart") {
		t.Fatalf("the reader is not told the credentials are saved and what to run: %+v", out)
	}
}

func TestUnsavedCandidateIsRemovedWhenActivationFails(t *testing.T) {
	cleaned := false
	srv, err := Start(Options{Callbacks: Callbacks{
		Validate: readyValidation(&cleaned),
		Activate: func(context.Context, string, string) (Activation, error) {
			return Activation{}, errors.New("config write failed")
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	resp, err := sessionClient(t, srv).Do(connectRequestFor(t.Context(), srv))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !cleaned {
		t.Fatal("a candidate the config never named was left behind")
	}
}

// Activation stops and restarts the daemon. Closing the tab, or closing the
// server, must not cut it short.
func TestActivationOutlivesTheBrowserRequestAndHoldsClose(t *testing.T) {
	cleaned := false
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan error, 1)
	srv, err := Start(Options{Callbacks: Callbacks{
		Validate: readyValidation(&cleaned),
		Activate: func(ctx context.Context, _, _ string) (Activation, error) {
			close(started)
			<-release
			finished <- ctx.Err()
			return Activation{Saved: true}, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}

	client := sessionClient(t, srv)
	reqCtx, closeTab := context.WithCancel(t.Context())
	go func() {
		if resp, err := client.Do(connectRequestFor(reqCtx, srv)); err == nil {
			resp.Body.Close()
		}
	}()
	<-started
	closeTab()

	closed := make(chan struct{})
	go func() {
		_ = srv.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned while the activation was still running")
	case <-time.After(2500 * time.Millisecond): // past Close's own shutdown grace
	}
	close(release)
	if err := <-finished; err != nil {
		t.Fatalf("the activation was cancelled with the browser request: %v", err)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after the activation finished")
	}
	if cleaned {
		t.Fatal("the saved token was removed")
	}
}

// The window's clock restarts on every request: the reader spends most of
// the setup in IBKR's portal and comes back.
func TestIdleClockRestartsOnRequests(t *testing.T) {
	cleaned := false
	srv, err := Start(Options{
		Callbacks: Callbacks{
			Validate: readyValidation(&cleaned),
			Activate: func(context.Context, string, string) (Activation, error) { return Activation{}, nil },
		},
		IdleTimeout: 600 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	client := sessionClient(t, srv)
	for range 4 {
		time.Sleep(300 * time.Millisecond)
		resp, err := client.Get("http://" + srv.Addr() + "/")
		if err != nil {
			t.Fatalf("the window closed %v after the last request although requests kept arriving: %v", 300*time.Millisecond, err)
		}
		resp.Body.Close()
	}
	select {
	case <-srv.done:
	case <-time.After(3 * time.Second):
		t.Fatal("the window never closed after going idle")
	}
}

package reportingsetup

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/flexstmt"
	"github.com/osauer/canary/v3/internal/rpc"
)

func TestLoopbackSetupServerRejectsUnauthenticatedAndCrossOriginRequests(t *testing.T) {
	srv, err := Start(Options{
		Callbacks: Callbacks{
			Validate: func(context.Context, string, []byte) (*rpc.ReportingValidationResult, string, func(), error) {
				t.Fatal("validate called on rejected request")
				return nil, "", nil, nil
			},
			Activate: func(context.Context, string, string) (string, error) {
				t.Fatal("activate called on rejected request")
				return "", nil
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
			Activate: func(_ context.Context, queryID, candidatePath string) (string, error) {
				activatedQuery = queryID + ":" + candidatePath
				return "Connected and fetching statements.", nil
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

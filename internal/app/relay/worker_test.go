// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package relay

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osauer/hyperserve/v2/websocket"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestConnectOnceUsesConfiguredHTTPClientForWebSocketUpgrade(t *testing.T) {
	t.Parallel()

	serverErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer connector-token" {
			serverErr <- fmt.Errorf("Authorization = %q", got)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
		if err != nil {
			serverErr <- err
			return
		}
		if err := conn.CloseWithStatus(websocket.CloseNormalClosure, "fixture complete"); err != nil {
			serverErr <- err
		}
	}))
	defer server.Close()

	upgradeSeen := make(chan struct{})
	var once sync.Once
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
			once.Do(func() { close(upgradeSeen) })
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	w := &Worker{
		connectorURL: strings.Replace(server.URL, "http://", "ws://", 1),
		token:        "connector-token",
		httpClient:   client,
		publicURL:    server.URL,
		routeTTL:     defaultRouteTTL,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.connectOnce(ctx); err == nil {
		t.Fatal("connectOnce returned nil after the peer closed the fixture connection")
	}
	select {
	case <-upgradeSeen:
	default:
		t.Fatal("configured HTTP client did not perform the WebSocket upgrade")
	}
	select {
	case err := <-serverErr:
		t.Fatal(err)
	default:
	}
}

func TestForwardableAppPathKeepsLocalControlOffTheRelay(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{
		"/api/push/ack":              true,
		"/api/push/test":             true,
		"/api/alerts":                true,
		"/api/push/diagnostic":       false,
		"/api/push/diagnostic?x":     false,
		"/api/push/diagnostic/":      false,
		"/api/app-status":            false,
		"/api/app-status/":           false,
		"/api/devices":               false,
		"/api/devices/prune":         false,
		"/api/pairing/complete":      true, // the phone sends it after scanning the code
		"/api/pairing/sessions":      false,
		"/api/pairing/complete/x":    false,
		"/api/pairing/other":         false,
		"/api/devices#x":             false,
		"/api/pairing/sessions#x":    false,
		"/api/pairing/sessions/":     false,
		"/api//pairing/sessions":     false,
		"/api/./pairing/sessions":    false,
		"/api/x/../pairing/sessions": false,
		"/api//devices":              false,
		"/api//app-status":           false,
		"/api//push/diagnostic":      false,
		`/api\pairing\sessions`:      false,
	} {
		if got := forwardableAppPath(path); got != want {
			t.Errorf("forwardableAppPath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestServeRequestDoesNotFollowOriginRedirects(t *testing.T) {
	t.Parallel()
	pairingReached := false
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/pairing/sessions":
			pairingReached = true
			w.WriteHeader(http.StatusOK)
		default:
			http.Redirect(w, r, "/api/pairing/sessions", http.StatusTemporaryRedirect)
		}
	}))
	defer origin.Close()

	w, err := NewWorker(WorkerOptions{OriginURL: origin.URL, BaseURL: "https://relay.example"})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	var frames []frame
	err = w.serveRequest(t.Context(), frame{
		Type:   "request",
		ID:     "req-1",
		Method: http.MethodPost,
		Path:   "/api/bootstrap",
	}, func(_ context.Context, f frame) error {
		frames = append(frames, f)
		return nil
	})
	if err != nil {
		t.Fatalf("serveRequest: %v", err)
	}
	if pairingReached {
		t.Fatal("relay worker followed a loopback redirect onto /api/pairing/sessions")
	}
	if len(frames) == 0 || frames[0].Type != "response_start" || frames[0].Status != http.StatusTemporaryRedirect {
		t.Fatalf("frames = %+v, want unfollowed 307 response_start", frames)
	}
}

// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package reportingsetup serves a short-lived, strictly loopback (127.0.0.1)
// browser setup page for connecting an IBKR Activity Flex Query and token
// without requiring a terminal or exposing credentials to an AI chat.
//
// Security contract (owner decision 2026-12-13 11:11 CET):
//   - Listens only on 127.0.0.1:<ephemeral-port>, never 0.0.0.0 or a relay.
//   - Requires a 256-bit random one-time nonce to establish an HttpOnly
//     SameSite=Strict cookie; POST routes also enforce exact Host, exact
//     Origin, and a custom request header to prevent DNS rebinding and CSRF.
//   - Zeroes token bytes after writing the private 0600 file and never logs
//     or returns credentials.
//   - Exits automatically after one successful activation, or once no
//     request has arrived for IdleTimeout. An activation in flight is never
//     cut short: it stops and restarts the daemon, and half of that leaves
//     the daemon down.
package reportingsetup

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v3/internal/flexstmt"
	"github.com/osauer/canary/v3/internal/rpc"
)

//go:embed page.html
var setupPageHTML []byte

const (
	sessionCookieName = "canary_reporting_setup"
	defaultIdleTTL    = 30 * time.Minute
	// activateTimeout bounds one activation once it no longer follows the
	// browser request's lifetime.
	activateTimeout = 10 * time.Minute
	maxBodyBytes    = 8 * 1024
)

// Callbacks decouple the HTTP server from filesystem, daemon, and restart
// side effects so the full onboarding flow can be tested hermetically.
type Callbacks struct {
	Validate func(ctx context.Context, queryID string, token []byte) (*rpc.ReportingValidationResult, string, func(), error)
	Activate func(ctx context.Context, queryID, candidateTokenPath string) (Activation, error)
}

// Activation is what Activate did. Saved is true once the local config names
// the candidate token file, also when a later step (the daemon restart)
// failed: from then on the file is the live token and must not be removed.
type Activation struct {
	Message string
	Saved   bool
}

// Options configures a local reporting setup server.
type Options struct {
	Callbacks   Callbacks
	IdleTimeout time.Duration
}

// Server owns one ephemeral loopback HTTP setup session.
type Server struct {
	ln        net.Listener
	httpSrv   *http.Server
	nonce     string
	cookieVal string
	addr      string
	origin    string
	callbacks Callbacks

	idleTimeout time.Duration
	idleTimer   *time.Timer
	doneOnce    sync.Once
	done        chan struct{}

	mu          sync.Mutex
	idle        *sync.Cond // signalled when activations reaches zero
	connected   bool
	closing     bool
	activations int
}

// Start binds 127.0.0.1:0 and starts serving the local reporting setup page.
func Start(opts Options) (*Server, error) {
	if opts.Callbacks.Validate == nil || opts.Callbacks.Activate == nil {
		return nil, errors.New("reporting setup callbacks are required")
	}
	nonce, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	cookieVal, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen on loopback: %w", err)
	}
	idle := opts.IdleTimeout
	if idle <= 0 {
		idle = defaultIdleTTL
	}
	s := &Server{
		ln:          ln,
		nonce:       nonce,
		cookieVal:   cookieVal,
		addr:        ln.Addr().String(),
		origin:      "http://" + ln.Addr().String(),
		callbacks:   opts.Callbacks,
		idleTimeout: idle,
		done:        make(chan struct{}),
	}
	s.idle = sync.NewCond(&s.mu)
	s.idleTimer = time.AfterFunc(idle, func() { _ = s.Close() })
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handlePage)
	mux.HandleFunc("POST /api/connect", s.handleConnect)
	s.httpSrv = &http.Server{
		Handler:           s.guard(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      10 * time.Minute,
	}
	go func() {
		_ = s.httpSrv.Serve(ln)
		s.finish()
	}()
	return s, nil
}

// LaunchURL returns the one-time local URL to open in the user's browser.
func (s *Server) LaunchURL() string {
	return s.origin + "/?s=" + s.nonce
}

// Addr returns the bound loopback host:port.
func (s *Server) Addr() string {
	return s.addr
}

// Wait blocks until setup completes, the idle timer fires, or ctx cancels.
// It returns only after an activation in flight has finished.
func (s *Server) Wait(ctx context.Context) bool {
	select {
	case <-s.done:
	case <-ctx.Done():
		_ = s.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected
}

// Close stops accepting requests and returns once an activation in flight
// has finished, so the caller never exits halfway through a daemon restart.
func (s *Server) Close() error {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := s.httpSrv.Shutdown(ctx)
	s.mu.Lock()
	for s.activations > 0 {
		s.idle.Wait()
	}
	s.mu.Unlock()
	s.finish()
	return err
}

func (s *Server) finish() {
	s.doneOnce.Do(func() {
		s.idleTimer.Stop()
		close(s.done)
	})
}

// beginActivation reports false once the server is closing; an activation
// that has begun holds Close until endActivation.
func (s *Server) beginActivation() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.activations++
	s.idleTimer.Stop()
	return true
}

func (s *Server) endActivation() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activations--
	if s.activations == 0 {
		if !s.closing {
			s.idleTimer.Reset(s.idleTimeout)
		}
		s.idle.Broadcast()
	}
}

// touch restarts the idle clock on a request, unless an activation holds it.
func (s *Server) touch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closing && s.activations == 0 {
		s.idleTimer.Reset(s.idleTimeout)
	}
}

func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		if !strings.EqualFold(r.Host, s.addr) {
			http.Error(w, "invalid host", http.StatusForbidden)
			return
		}
		s.touch()
		next.ServeHTTP(w, r)
	})
}

func setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
}

func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if supplied := r.URL.Query().Get("s"); supplied != "" {
		if subtle.ConstantTimeCompare([]byte(supplied), []byte(s.nonce)) != 1 {
			http.Error(w, "invalid setup link", http.StatusForbidden)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookieName,
			Value:    s.cookieVal,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !s.validSessionCookie(r) {
		http.Error(w, "open this page using the Canary setup link", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(setupPageHTML)
}

type connectRequest struct {
	QueryID        string `json:"query_id"`
	Token          string `json:"token"`
	AcceptUnproved bool   `json:"accept_unproved"`
}

type connectResponse struct {
	Status           string                         `json:"status"` // connected | needs_confirm | error
	Title            string                         `json:"title,omitempty"`
	Message          string                         `json:"message,omitempty"`
	Issues           []string                       `json:"issues,omitempty"`
	OptionalSections []rpc.ReportingOptionalSection `json:"optional_sections,omitempty"`
}

func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	if !s.validSessionCookie(r) || r.Header.Get("X-Canary-Setup") != "1" || r.Header.Get("Origin") != s.origin {
		writeJSON(w, http.StatusForbidden, connectResponse{Status: "error", Title: "Session check failed", Message: "Re-open the setup window from Canary."})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes {
		writeJSON(w, http.StatusBadRequest, connectResponse{Status: "error", Title: "Invalid request", Message: "Please check your Query ID and token and try again."})
		return
	}
	defer clear(body)
	var req connectRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, connectResponse{Status: "error", Title: "Invalid request", Message: "Please check your Query ID and token and try again."})
		return
	}
	queryID := strings.TrimSpace(req.QueryID)
	tokenBytes := []byte(strings.TrimSpace(req.Token))
	req.Token = ""
	defer clear(tokenBytes)

	if !validQueryID(queryID) {
		writeJSON(w, http.StatusBadRequest, connectResponse{
			Status:  "error",
			Title:   "Query ID must be numbers only",
			Message: "Click the (i) info icon next to your Activity Flex Query in IBKR Client Portal and copy its numeric Query ID.",
		})
		return
	}
	if len(tokenBytes) == 0 {
		writeJSON(w, http.StatusBadRequest, connectResponse{
			Status:  "error",
			Title:   "Flex token is empty",
			Message: "Copy the Current Token from IBKR → Flex Web Service Configuration and paste it here.",
		})
		return
	}

	validation, candidatePath, cleanup, err := s.callbacks.Validate(r.Context(), queryID, tokenBytes)
	clear(tokenBytes)
	promoted := false
	if cleanup != nil {
		defer func() {
			if !promoted {
				cleanup()
			}
		}()
	}
	if err != nil {
		writeJSON(w, http.StatusOK, connectResponse{
			Status:  "error",
			Title:   "Could not reach Canary",
			Message: "Log out of IBKR Client Portal so IB Gateway or TWS can reconnect, make sure IB Gateway or TWS is running, and try again.",
		})
		return
	}
	if validation == nil || !validation.ReadyForRotation {
		issues := validationIssues(validation)
		msg := ""
		if validation != nil {
			msg = validation.Action
		}
		if msg == "" {
			msg = "Check your IBKR Flex Query settings and try again."
		}
		writeJSON(w, http.StatusOK, connectResponse{
			Status:           "error",
			Title:            "IBKR report needs a quick fix",
			Message:          msg,
			Issues:           issues,
			OptionalSections: optionalSectionsOf(validation),
		})
		return
	}

	// Auto-accept when core account equity passed with zero missing fields so
	// quiet 35-day accounts do not hit an intimidating confirmation step.
	if validation.Outcome == rpc.ReportingValidationUnproved && !req.AcceptUnproved && !equitySectionProved(validation) {
		writeJSON(w, http.StatusOK, connectResponse{
			Status:           "needs_confirm",
			Message:          "Some sections were not returned in the last 35 days. If you selected all required sections with Select All, you can connect now.",
			Issues:           validationIssues(validation),
			OptionalSections: validation.OptionalSections,
		})
		return
	}

	if !s.beginActivation() {
		writeJSON(w, http.StatusOK, connectResponse{
			Status:  "error",
			Title:   "Setup window is closing",
			Message: "Nothing was changed. Run setup again from Claude or Terminal.",
		})
		return
	}
	// Activation stops and restarts the daemon. A closed or reloaded tab
	// cancels the request; it must not cancel a restart already under way.
	actCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), activateTimeout)
	act, err := s.callbacks.Activate(actCtx, queryID, candidatePath)
	cancel()
	s.endActivation()
	// Once the config names the candidate file it is the live token.
	promoted = act.Saved
	if err != nil {
		resp := connectResponse{
			Status:  "error",
			Title:   "Could not save local configuration",
			Message: "Validation succeeded, but Canary could not update local config. Nothing was changed. Try again.",
		}
		if act.Saved {
			resp.Title = "Saved, but Canary did not restart"
			resp.Message = "Your Query ID and token are saved. Canary could not restart to load them: run `canary restart` in Terminal, then `canary reporting status`."
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	msg := act.Message
	s.mu.Lock()
	s.connected = true
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, connectResponse{
		Status:           "connected",
		Message:          msg,
		OptionalSections: validation.OptionalSections,
	})
	// Close shortly after flushing the success response so no listener lingers.
	go func() {
		time.Sleep(1500 * time.Millisecond)
		_ = s.Close()
	}()
}

func (s *Server) validSessionCookie(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.cookieVal)) == 1
}

func equitySectionProved(res *rpc.ReportingValidationResult) bool {
	if res == nil {
		return false
	}
	for _, req := range res.Requirements {
		if req.Key == "equity" && (req.Status == flexstmt.QueryRequirementObserved || req.Status == flexstmt.QueryRequirementEmpty) {
			return true
		}
	}
	return false
}

func optionalSectionsOf(res *rpc.ReportingValidationResult) []rpc.ReportingOptionalSection {
	if res == nil {
		return nil
	}
	return res.OptionalSections
}

func validationIssues(res *rpc.ReportingValidationResult) []string {
	if res == nil {
		return nil
	}
	var out []string
	for _, req := range res.Requirements {
		detail := ""
		if req.LevelOfDetail != "" {
			detail = " (" + req.LevelOfDetail + ")"
		}
		switch req.Status {
		case flexstmt.QueryRequirementMissing:
			out = append(out, fmt.Sprintf("%s%s: open section and click Select All", req.Label, detail))
		case flexstmt.QueryRequirementAbsent:
			out = append(out, fmt.Sprintf("%s%s: not returned in the last 35 days", req.Label, detail))
		}
	}
	return out
}

func validQueryID(value string) bool {
	if len(value) == 0 || len(value) > 32 {
		return false
	}
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

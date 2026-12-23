// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package apphttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	nethttp "net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	hyperserve "github.com/osauer/hyperserve/v2"

	appalerts "github.com/osauer/canary/v4/internal/app/alerts"
	"github.com/osauer/canary/v4/internal/app/auth"
	"github.com/osauer/canary/v4/internal/app/daemonclient"
	"github.com/osauer/canary/v4/internal/app/live"
	"github.com/osauer/canary/v4/internal/app/relay"
	"github.com/osauer/canary/v4/internal/app/state"
	"github.com/osauer/canary/v4/internal/app/web"
	"github.com/osauer/canary/v4/internal/rpc"
)

// Dependencies supplies the app host's explicit adapters and authorities to
// the HTTP layer. Registering a daemon client makes RPC methods reachable but
// does not transfer daemon policy or broker-write authority to HTTP.
type Dependencies struct {
	Server           *hyperserve.Server
	Store            *state.Store
	Auth             *auth.Manager
	Daemon           daemonclient.Client
	Live             *live.Service
	Relay            relay.Client
	PublicURL        string
	Version          string
	AlertController  AlertDeliveryController
	UpdateController UpdateController
	// Addr is the listen address; the preview read grant derives its exact
	// allowed Host values from it and stays disabled when it is unparsable.
	Addr string
	// PreviewReadGrant lets unpaired loopback browsers reach GET read routes.
	// See the preview read grant contract in previewread.go.
	PreviewReadGrant bool
}

// AlertDeliveryController serializes every production mode or target-topology
// mutation with final alert confirmation and transport.
type AlertDeliveryController interface {
	SetAlertMode(string) error
	PruneDevices(time.Time) (int, error)
	AddPushSubscription(state.PushSubscription) error
	RemovePushSubscription(string) error
	SendSafeDiagnostic(context.Context, string) (appalerts.DiagnosticResult, error)
	SendDiagnostic(context.Context) (appalerts.DiagnosticResult, error)
	RecordPushAck(noticeID, deviceID, event string, deviceAt time.Time) (state.PushAckOutcome, error)
}

type handler struct {
	deps        Dependencies
	web         nethttp.Handler
	readHosts   []string
	readOrigins []string
}

type contextKey string

const (
	sessionKey  contextKey = "canary-app-session"
	readOnlyKey contextKey = "canary-app-read-only"
)

// Register installs the embedded SPA, pairing, authenticated read, settings,
// preview, and paired-device action routes on deps.Server.
func Register(deps Dependencies) {
	h := &handler{deps: deps}
	if deps.PreviewReadGrant {
		h.readHosts = previewReadHosts(deps.Addr)
		for _, host := range h.readHosts {
			h.readOrigins = append(h.readOrigins, "http://"+host)
		}
	}
	sub, err := fs.Sub(web.Files, ".")
	if err != nil {
		panic(err)
	}
	h.web = nethttp.FileServer(nethttp.FS(sub))

	srv := deps.Server
	srv.GET("/", h.serveIndex)
	srv.GET("/pair.html", h.serveIndex)
	srv.GET("/manifest.webmanifest", h.serveStatic)
	// Imported modules do not inherit app.js's query string. All embedded JS
	// therefore uses serveStatic's no-cache revalidation; new embedded bytes
	// become visible after reinstalling, restarting the app, and reloading.
	for _, name := range web.EmbeddedJavaScriptFileNames() {
		srv.GET("/"+name, h.serveStatic)
	}
	srv.GET("/styles.css", h.serveStyles)
	srv.GET("/icon-192.png", h.serveStatic)
	srv.GET("/icon-512.png", h.serveStatic)
	srv.GET("/favicon-16.png", h.serveStatic)
	srv.GET("/favicon-32.png", h.serveStatic)
	srv.GET("/favicon-64.png", h.serveStatic)
	srv.GET("/favicon.ico", h.serveIcon)

	srv.POST("/api/pairing/sessions", h.handleStartPairing)
	srv.GET("/api/devices", h.handleDevicesList)
	srv.POST("/api/devices/prune", h.handleDevicesPrune)
	srv.GET(AppStatusPath, h.handleAppStatus)
	srv.POST("/api/pairing/complete", h.handleCompletePairing)
	srv.POST("/api/auth/challenge", h.handleAuthChallenge)
	srv.POST("/api/auth/session", h.handleAuthSession)

	srv.GET("/api/bootstrap", h.requireRead(h.handleBootstrap))
	srv.GET("/api/data/health", h.requireRead(h.handleDataHealth))
	srv.GET("/api/update", h.requireRead(h.handleUpdateStatus))
	srv.POST("/api/update", h.requireAuth(h.handleUpdateStart))
	srv.GET("/api/snapshot", h.requireRead(h.handleSnapshot))
	srv.GET("/api/edge", h.requireRead(h.handleEdgeSnapshot))
	srv.GET("/api/financing/fees", h.requireRead(h.handleFinancingFees))
	srv.GET("/api/market-tape", h.requireRead(h.handleMarketTape))
	srv.GET("/api/settings", h.requireRead(h.handleGetSettings))
	srv.PATCH("/api/settings", h.requireAuth(h.handlePatchSettings))
	srv.GET("/api/market-calendar", h.requireRead(h.handleMarketCalendar))
	srv.GET("/api/events", h.requireRead(h.handleEvents))
	srv.GET("/api/alerts/settings", h.requireRead(h.handleGetAlertSettings))
	srv.PUT("/api/alerts/settings", h.requireAuth(h.handlePutAlertSettings))
	srv.GET("/api/alerts", h.requireRead(h.handleAlerts))
	srv.GET("/api/alerts/attention", h.requireRead(h.handleAlertAttention))
	srv.POST("/api/alerts/attention/read", h.requireAuth(h.handleAlertAttentionRead))
	srv.GET("/api/orders/open", h.requireRead(h.handleOrdersOpen))
	srv.GET("/api/orders/{id}", h.requireRead(h.handleOrderStatus))
	srv.POST("/api/orders/{id}/cancel", h.requireAuth(h.handleOrderCancel))
	srv.POST("/api/orders/{id}/preview-modify", h.requireAuth(h.handleOrderPreviewModify))
	srv.POST("/api/orders/{id}/modify", h.requireAuth(h.handleOrderModify))
	srv.POST("/api/strategies/preview", h.requireAuth(h.handleStrategyPreview))
	srv.POST("/api/strategies/submit", h.requireAuth(h.handleStrategySubmit))
	srv.GET("/api/proposals", h.requireRead(h.handleProposalsSnapshot))
	srv.POST("/api/proposals/refresh", h.requireAuth(h.handleProposalsRefresh))
	srv.POST("/api/proposals/preview", h.requireAuth(h.handleProposalsPreview))
	srv.POST("/api/proposals/submit", h.requireAuth(h.handleProposalsSubmit))
	srv.POST("/api/proposals/reduce/preview", h.requireAuth(h.handleProposalsReducePreview))
	srv.POST("/api/proposals/reduce/submit", h.requireAuth(h.handleProposalsReduceSubmit))
	srv.POST("/api/proposals/reduce-portfolio/preview", h.requireAuth(h.handleProposalsReducePortfolioPreview))
	srv.POST("/api/proposals/reduce-portfolio/submit", h.requireAuth(h.handleProposalsReducePortfolioSubmit))
	srv.POST("/api/proposals/request-stop", h.requireAuth(h.handleProposalsRequestStop))
	srv.POST("/api/proposals/ignore", h.requireAuth(h.handleProposalsIgnore))
	srv.POST("/api/proposals/veto", h.requireAuth(h.handleProposalsVeto))
	srv.GET("/api/opportunities", h.requireRead(h.handleOpportunitiesSnapshot))
	srv.POST("/api/opportunities/refresh", h.requireAuth(h.handleOpportunitiesRefresh))
	srv.POST("/api/opportunities/preview-exercise", h.requireAuth(h.handleOpportunitiesPreviewExercise))
	srv.POST("/api/opportunities/exercise", h.requireAuth(h.handleOpportunitiesSubmitExercise))
	srv.POST("/api/opportunities/ignore", h.requireAuth(h.handleOpportunitiesIgnore))
	srv.GET("/api/recon/status", h.requireRead(h.handleReconcileStatus))
	srv.POST("/api/recon/check", h.requireAuth(h.handleReconcileCheck))
	srv.POST("/api/push/subscribe", h.requireAuth(h.handlePushSubscribe))
	srv.DELETE("/api/push/{id}", h.requireAuth(h.handlePushDelete))
	srv.POST("/api/push/test", h.requireAuth(h.handleSafePushTest))
	srv.POST(PushAckPath, h.requireAuth(h.handlePushAck))
	srv.POST(PushDiagnosticPath, h.handleLocalPushDiagnostic)
}

func (h *handler) serveIndex(w nethttp.ResponseWriter, r *nethttp.Request) {
	// GET / is a subtree pattern in net/http. Keep unknown JavaScript paths
	// and removed or unknown API paths from falling through to index.html.
	// Only exact routes registered above may return those resources.
	if strings.HasSuffix(r.URL.Path, ".js") || strings.HasPrefix(r.URL.Path, "/api/") {
		nethttp.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	nethttp.ServeFileFS(w, r, web.Files, "index.html")
}

func (h *handler) serveStatic(w nethttp.ResponseWriter, r *nethttp.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	h.web.ServeHTTP(w, r)
}

func (h *handler) serveStyles(w nethttp.ResponseWriter, r *nethttp.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	nethttp.ServeContent(w, r, "styles.css", time.Time{}, bytes.NewReader(web.StylesCSS()))
}

func (h *handler) serveIcon(w nethttp.ResponseWriter, r *nethttp.Request) {
	w.Header().Set("Content-Type", "image/png")
	nethttp.ServeFileFS(w, r, web.Files, "favicon-32.png")
}

func (h *handler) handleStartPairing(w nethttp.ResponseWriter, r *nethttp.Request) {
	if !isDirectLocalMacRequest(r) {
		writeError(w, nethttp.StatusForbidden, "pairing sessions can only be created from the local Mac")
		return
	}
	publicURL := h.deps.PublicURL
	var req struct {
		PublicURL string `json:"public_url"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			writeJSONRequestError(w, err, "")
			return
		}
	}
	explicitPublicURL := strings.TrimSpace(req.PublicURL) != ""
	if explicitPublicURL {
		clean, err := cleanPairingPublicURL(req.PublicURL)
		if err != nil {
			writeError(w, nethttp.StatusBadRequest, err.Error())
			return
		}
		publicURL = clean
	}
	session, err := h.deps.Auth.StartPairing(publicURL)
	if err != nil {
		writeError(w, nethttp.StatusInternalServerError, err.Error())
		return
	}
	if !explicitPublicURL {
		session.URL = h.deps.Relay.PairingURL(session.URL)
	}
	writeJSON(w, session)
}

type deviceSummary struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	CreatedAt       time.Time `json:"created_at"`
	LastSeenAt      time.Time `json:"last_seen_at,omitzero"`
	HasKey          bool      `json:"has_key"`
	CookieCredCount int       `json:"cookie_credentials"`
}

// handleDevicesList and handleDevicesPrune are local-Mac management
// surfaces, like pairing-session creation: the relay refuses to forward
// them (forwardableAppPath), because relay-forwarded requests reach this
// process from 127.0.0.1 and would otherwise pass the local gate.
func (h *handler) handleDevicesList(w nethttp.ResponseWriter, r *nethttp.Request) {
	if !isDirectLocalMacRequest(r) {
		writeError(w, nethttp.StatusForbidden, "device management is local-Mac only")
		return
	}
	grants := h.deps.Store.Devices()
	devices := make([]deviceSummary, 0, len(grants))
	for _, d := range grants {
		devices = append(devices, deviceSummary{
			ID:              d.ID,
			Name:            d.Name,
			CreatedAt:       d.CreatedAt,
			LastSeenAt:      d.LastSeenAt,
			HasKey:          strings.TrimSpace(d.PublicKeyJWK) != "",
			CookieCredCount: len(d.DeviceCookieHashes),
		})
	}
	writeJSON(w, map[string]any{"devices": devices, "total": len(devices)})
}

func (h *handler) handleDevicesPrune(w nethttp.ResponseWriter, r *nethttp.Request) {
	if !isDirectLocalMacRequest(r) {
		writeError(w, nethttp.StatusForbidden, "device management is local-Mac only")
		return
	}
	var req struct {
		KeepDays int `json:"keep_days"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSONRequestError(w, err, "")
		return
	}
	if req.KeepDays < 1 {
		writeError(w, nethttp.StatusBadRequest, "keep_days must be at least 1")
		return
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -req.KeepDays)
	removed, err := h.deps.AlertController.PruneDevices(cutoff)
	if err != nil {
		writeError(w, nethttp.StatusInternalServerError, err.Error())
		return
	}
	kept := len(h.deps.Store.Devices())
	slog.Info("canary app auth: pruned device grants", "removed", removed, "older_than_days", req.KeepDays, "kept", kept)
	writeJSON(w, map[string]any{"removed": removed, "kept": kept, "keep_days": req.KeepDays})
}

func cleanPairingPublicURL(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("public_url must use http or https")
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", errors.New("public_url must include a host")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("public_url must be a base URL without query or fragment")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func (h *handler) handleCompletePairing(w nethttp.ResponseWriter, r *nethttp.Request) {
	var req auth.CompletePairingRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSONRequestError(w, err, "")
		return
	}
	res, err := h.deps.Auth.CompletePairing(req)
	if err != nil {
		slog.Info("canary app auth: pairing rejected", "error", err)
		writeError(w, nethttp.StatusUnauthorized, err.Error())
		return
	}
	setSessionCookie(w, r, res.Token, res.ExpiresAt)
	if cookie, err := h.deps.Auth.IssueDeviceCookie(res.DeviceID); err == nil {
		setDeviceCookie(w, r, cookie)
	} else {
		slog.Error("canary app auth: issue device cookie", "device_id", res.DeviceID, "error", err)
	}
	slog.Info("canary app auth: paired device", "device_id", res.DeviceID)
	writeJSON(w, res)
}

func (h *handler) handleAuthChallenge(w nethttp.ResponseWriter, r *nethttp.Request) {
	var req struct {
		DeviceID string `json:"device_id"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSONRequestError(w, err, "")
		return
	}
	ch, err := h.deps.Auth.StartChallenge(req.DeviceID)
	if err != nil {
		slog.Info("canary app auth: challenge rejected", "device_id", req.DeviceID, "error", err)
		writeError(w, nethttp.StatusUnauthorized, err.Error())
		return
	}
	writeJSON(w, ch)
}

func (h *handler) handleAuthSession(w nethttp.ResponseWriter, r *nethttp.Request) {
	var req struct {
		DeviceID  string `json:"device_id"`
		Challenge string `json:"challenge"`
		Signature string `json:"signature"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSONRequestError(w, err, "")
		return
	}
	sess, err := h.deps.Auth.CompleteChallenge(req.DeviceID, req.Challenge, req.Signature)
	if err != nil {
		slog.Info("canary app auth: session rejected", "device_id", req.DeviceID, "error", err)
		writeError(w, nethttp.StatusUnauthorized, err.Error())
		return
	}
	setSessionCookie(w, r, sess.Token, sess.ExpiresAt)
	// Re-provision the device cookie on every key/secret login: a client
	// that lost its cookie gets a fresh one, and because grants keep a
	// capped list of valid cookie hashes, issuing to this twin never
	// invalidates the copy Safari or the installed home-screen app holds.
	if cookie, err := h.deps.Auth.IssueDeviceCookie(sess.DeviceID); err == nil {
		setDeviceCookie(w, r, cookie)
	} else {
		slog.Error("canary app auth: issue device cookie", "device_id", sess.DeviceID, "error", err)
	}
	slog.Info("canary app auth: device login", "device_id", sess.DeviceID)
	writeJSON(w, sess)
}

// bootstrapBroker is the broker the SPA words its strings for: "opend", or empty
// for IBKR and before the first status.
func bootstrapBroker(snapshot live.Snapshot) string {
	if snapshot.Status == nil {
		return ""
	}
	return snapshot.Status.Broker
}

func (h *handler) handleBootstrap(w nethttp.ResponseWriter, r *nethttp.Request) {
	vapid, _ := h.deps.Store.VAPID()
	writeJSON(w, map[string]any{
		"version":          h.deps.Version,
		"public_url":       h.deps.PublicURL,
		"snapshot":         h.deps.Live.Snapshot(),
		"broker":           bootstrapBroker(h.deps.Live.Snapshot()),
		"settings":         h.settingsSnapshot(r.Context()),
		"alert_settings":   h.deps.Store.AlertSettings(),
		"alerts":           h.alertDTO(),
		"relay":            h.deps.Relay.Status(),
		"vapid_public_key": vapid.PublicKey,
		"auth":             h.authStatus(r),
	})
}

type reconciliationResponseDTO struct {
	Outcome        string              `json:"outcome,omitempty"`
	Reconciliation live.Reconciliation `json:"reconciliation"`
}

func reconciliationTerminal(status rpc.ReconAutomationStatus) bool {
	if status.Report.State == rpc.ReconReportStateDue || status.Report.State == rpc.ReconReportStateChecking {
		return false
	}
	return status.Evaluation.State != rpc.ReconEvaluationStateChecking
}

func (h *handler) handleEdgeSnapshot(w nethttp.ResponseWriter, r *nethttp.Request) {
	client, ok := h.deps.Daemon.(daemonclient.EdgeClient)
	if !ok {
		writeError(w, nethttp.StatusServiceUnavailable, "Canary Edge unavailable")
		return
	}
	params := rpc.EdgeSnapshotParams{Window: strings.TrimSpace(r.URL.Query().Get("window")), ChangeID: strings.TrimSpace(r.URL.Query().Get("change")), OptionID: strings.TrimSpace(r.URL.Query().Get("option"))}
	if raw := strings.TrimSpace(r.URL.Query().Get("horizon")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, nethttp.StatusBadRequest, "invalid Edge horizon")
			return
		}
		params.HorizonSessions = value
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, nethttp.StatusBadRequest, "invalid Edge limit")
			return
		}
		params.Limit = value
	}
	var err error
	params, err = rpc.NormalizeEdgeSnapshotParams(params)
	if err != nil {
		writeError(w, nethttp.StatusBadRequest, err.Error())
		return
	}
	result, err := client.EdgeSnapshot(r.Context(), params)
	if err != nil || result == nil {
		writeError(w, nethttp.StatusServiceUnavailable, "Canary Edge unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, result)
}

func (h *handler) handleReconcileStatus(w nethttp.ResponseWriter, r *nethttp.Request) {
	client, ok := h.deps.Daemon.(daemonclient.ReconciliationClient)
	if !ok {
		writeError(w, nethttp.StatusServiceUnavailable, "daily report status unavailable")
		return
	}
	result, err := client.ReconcileStatus(r.Context())
	if err != nil || result == nil {
		writeError(w, nethttp.StatusServiceUnavailable, "daily report status unavailable")
		return
	}
	reconciliation, err := live.ProjectReconciliation(&result.Status)
	if err != nil || reconciliation == nil {
		writeError(w, nethttp.StatusBadGateway, "invalid daily report status")
		return
	}
	if reconciliationTerminal(result.Status) && h.deps.Live != nil {
		h.deps.Live.PollNudgesOnce(r.Context())
	}
	writeJSON(w, reconciliationResponseDTO{Reconciliation: *reconciliation})
}

func (h *handler) handleReconcileCheck(w nethttp.ResponseWriter, r *nethttp.Request) {
	if err := decodeRequiredEmptyJSONObject(w, r); err != nil {
		writeJSONRequestError(w, err, "daily report check body must be an empty JSON object")
		return
	}
	client, ok := h.deps.Daemon.(daemonclient.ReconciliationClient)
	if !ok {
		writeError(w, nethttp.StatusServiceUnavailable, "daily report check unavailable")
		return
	}
	result, err := client.ReconcileCheck(r.Context())
	if err != nil || result == nil {
		writeError(w, nethttp.StatusServiceUnavailable, "daily report check unavailable")
		return
	}
	reconciliation, err := live.ProjectReconciliation(&result.Status)
	if err != nil || reconciliation == nil || rpc.ValidateReconCheckResult(*result) != nil {
		writeError(w, nethttp.StatusBadGateway, "invalid daily report check result")
		return
	}
	if reconciliationTerminal(result.Status) && h.deps.Live != nil {
		h.deps.Live.PollNudgesOnce(r.Context())
	}
	writeJSON(w, reconciliationResponseDTO{Outcome: result.Outcome, Reconciliation: *reconciliation})
}

func decodeRequiredEmptyJSONObject(w nethttp.ResponseWriter, r *nethttp.Request) error {
	if r.Body == nil || r.Body == nethttp.NoBody {
		return errors.New("body is required")
	}
	defer r.Body.Close()
	decoder, err := boundedJSONDecoder(w, r)
	if err != nil {
		return err
	}
	var fixed map[string]json.RawMessage
	if err := decoder.Decode(&fixed); err != nil {
		return err
	}
	if fixed == nil || len(fixed) != 0 {
		return errors.New("body must be an empty JSON object")
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return jsonShapeError(err, "body must contain exactly one empty JSON object")
	}
	return nil
}

func (h *handler) settingsSnapshot(ctx context.Context) *rpc.PlatformSettings {
	settings, err := h.deps.Daemon.Settings(ctx)
	if err != nil {
		snap := h.deps.Live.Snapshot()
		return snap.Settings
	}
	return settings
}

func (h *handler) handleGetSettings(w nethttp.ResponseWriter, r *nethttp.Request) {
	settings, err := h.deps.Daemon.Settings(r.Context())
	if err != nil {
		writeDaemonSettingsError(w, err)
		return
	}
	writeJSON(w, settings)
}

func (h *handler) handlePatchSettings(w nethttp.ResponseWriter, r *nethttp.Request) {
	var patch map[string]json.RawMessage
	if err := decodeJSON(w, r, &patch); err != nil {
		writeJSONRequestError(w, err, "")
		return
	}
	if patch == nil {
		writeError(w, nethttp.StatusBadRequest, "settings patch must be a JSON object")
		return
	}
	if _, ok := patch["trading"]; ok {
		writeError(w, nethttp.StatusBadRequest, "trading settings are not writable from the app; use the CLI")
		return
	}

	// Origin is server-assigned, never client-claimed: every authenticated
	// app caller is a paired device regardless of what the body says.
	delete(patch, "origin")
	patch["origin"] = json.RawMessage(strconv.Quote(rpc.OrderOriginPairedDevice))
	forwardedPatch, err := json.Marshal(patch)
	if err != nil {
		writeError(w, nethttp.StatusInternalServerError, err.Error())
		return
	}
	settings, err := h.deps.Daemon.UpdateSettings(r.Context(), forwardedPatch)
	if err != nil {
		writeDaemonSettingsError(w, err)
		return
	}
	writeJSON(w, settings)
}

func writeDaemonSettingsError(w nethttp.ResponseWriter, err error) {
	var rpcErr *rpc.Error
	if errors.As(err, &rpcErr) && rpcErr.Code == rpc.CodeBadRequest {
		writeError(w, nethttp.StatusBadRequest, rpcErr.Message)
		return
	}
	writeError(w, nethttp.StatusBadGateway, err.Error())
}

func (h *handler) handleSnapshot(w nethttp.ResponseWriter, _ *nethttp.Request) {
	writeJSON(w, h.deps.Live.Snapshot())
}

func (h *handler) handleMarketCalendar(w nethttp.ResponseWriter, r *nethttp.Request) {
	market := strings.TrimSpace(r.URL.Query().Get("market"))
	if market == "" {
		market = "us"
	}
	calendar, err := h.deps.Daemon.MarketCalendarFor(r.Context(), market)
	if err != nil {
		writeError(w, nethttp.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, calendar)
}

func (h *handler) handleEvents(w nethttp.ResponseWriter, r *nethttp.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	if _, ok := w.(nethttp.Flusher); !ok {
		writeError(w, nethttp.StatusInternalServerError, "streaming unsupported")
		return
	}
	controller := checkedResponseController(w)
	// net/http writes a final chunk after this handler returns. Reapply a
	// deadline even when cancellation arrives between otherwise healthy sends.
	defer func() { _ = controller.SetWriteDeadline(time.Now().Add(sseWriteTimeout)) }()
	ch, release := h.deps.Live.Subscribe()
	defer release()
	alerts := h.alertDTO()
	alertCursor := newAlertStreamCursor(alerts)
	if err := sendSSE(w, controller,
		hyperserve.SSEMessage{Event: "snapshot", Data: h.deps.Live.Snapshot()},
		hyperserve.SSEMessage{Event: "alerts", Data: alerts},
	); err != nil {
		slog.Debug("app events: initial stream write ended", "err", err)
		return
	}
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	alertPoll := time.NewTicker(alertPollInterval)
	defer alertPoll.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			msg := hyperserve.SSEMessage{Event: "heartbeat", Data: map[string]any{"at": time.Now().UTC()}}
			if err := sendSSE(w, controller, msg); err != nil {
				slog.Debug("app events: heartbeat write ended", "err", err)
				return
			}
		case <-alertPoll.C:
			next := h.alertDTO()
			nextCursor := newAlertStreamCursor(next)
			if nextCursor == alertCursor {
				continue
			}
			alertCursor = nextCursor
			msg := hyperserve.SSEMessage{Event: "alerts", Data: next}
			if err := sendSSE(w, controller, msg); err != nil {
				slog.Debug("app events: alert write ended", "err", err)
				return
			}
		case ev, ok := <-ch:
			if !ok {
				return
			}
			msg := hyperserve.SSEMessage{Event: ev.Type, Data: ev.Data}
			if err := sendSSE(w, controller, msg); err != nil {
				slog.Debug("app events: live write ended", "err", err)
				return
			}
		}
	}
}

const sseWriteTimeout = 5 * time.Second

// sendSSE does not treat a successful Write as proof that bytes reached the
// client: ResponseController.Flush reports wrapper and socket flush failures
// that the legacy http.Flusher.Flush method cannot return.
func sendSSE(w nethttp.ResponseWriter, controller *nethttp.ResponseController, messages ...hyperserve.SSEMessage) error {
	if err := controller.SetWriteDeadline(time.Now().Add(sseWriteTimeout)); err != nil {
		return fmt.Errorf("set SSE write deadline: %w", err)
	}
	for _, message := range messages {
		if _, err := io.WriteString(w, message.String()); err != nil {
			return fmt.Errorf("write SSE event %q: %w", message.Event, err)
		}
	}
	if err := controller.Flush(); err != nil {
		return fmt.Errorf("flush SSE events: %w", err)
	}
	// Healthy streams can idle indefinitely between sends. On failure retain
	// the deadline so net/http's final buffered flush cannot block again.
	if err := controller.SetWriteDeadline(time.Time{}); err != nil {
		return fmt.Errorf("clear SSE write deadline: %w", err)
	}
	return nil
}

// checkedResponseController unwraps middleware before controller operations.
// Legacy wrappers exposing both Flush() and Unwrap() can hide flush errors:
// net/http chooses the no-error Flush before reaching the underlying writer's
// FlushError method. HyperServe v2.1.5 preserves that error itself; unwrapping
// also protects against other legacy wrappers. Writes still pass through the
// wrapper so metrics and response accounting remain intact.
func checkedResponseController(w nethttp.ResponseWriter) *nethttp.ResponseController {
	for {
		unwrapper, ok := w.(interface{ Unwrap() nethttp.ResponseWriter })
		if !ok {
			return nethttp.NewResponseController(w)
		}
		next := unwrapper.Unwrap()
		if next == nil {
			return nethttp.NewResponseController(w)
		}
		w = next
	}
}

func (h *handler) handleGetAlertSettings(w nethttp.ResponseWriter, _ *nethttp.Request) {
	writeJSON(w, h.deps.Store.AlertSettings())
}

func (h *handler) handlePutAlertSettings(w nethttp.ResponseWriter, r *nethttp.Request) {
	var req state.AlertSettings
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSONRequestError(w, err, "")
		return
	}
	if err := h.deps.AlertController.SetAlertMode(req.Mode); err != nil {
		writeError(w, nethttp.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, h.deps.Store.AlertSettings())
}

func (h *handler) handlePushSubscribe(w nethttp.ResponseWriter, r *nethttp.Request) {
	sess, _ := h.session(r)
	var req struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256DH string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSONRequestError(w, err, "")
		return
	}
	sub := state.PushSubscription{
		ID:         fmt.Sprintf("%d", time.Now().UnixNano()),
		DeviceID:   sess.DeviceID,
		Endpoint:   req.Endpoint,
		P256DH:     req.Keys.P256DH,
		Auth:       req.Keys.Auth,
		CreatedAt:  time.Now().UTC(),
		LastSeenAt: time.Now().UTC(),
	}
	if err := h.deps.AlertController.AddPushSubscription(sub); err != nil {
		writeError(w, nethttp.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, sub)
}

func (h *handler) handlePushDelete(w nethttp.ResponseWriter, r *nethttp.Request) {
	if err := h.deps.AlertController.RemovePushSubscription(r.PathValue("id")); err != nil {
		writeError(w, nethttp.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// SafePushTestResult reports a redacted diagnostic transport class. A true
// PushServiceAccepted is not proof of device display or human attention;
// the device's displayed/opened receipt for NoticeID is.
type SafePushTestResult struct {
	State               string `json:"state"`
	PushServiceAccepted bool   `json:"push_service_accepted"`
	NoticeID            string `json:"notice_id,omitempty"`
}

func (h *handler) handleSafePushTest(w nethttp.ResponseWriter, r *nethttp.Request) {
	if r.Body != nil && r.ContentLength != 0 {
		var fixed map[string]json.RawMessage
		if err := decodeJSON(w, r, &fixed); err != nil {
			writeJSONRequestError(w, err, "")
			return
		}
		if fixed == nil || len(fixed) != 0 {
			writeError(w, nethttp.StatusBadRequest, "safe notification test body must be empty")
			return
		}
	}
	sess, ok := h.session(r)
	if !ok {
		writeError(w, nethttp.StatusUnauthorized, "unauthorized")
		return
	}
	result, err := h.deps.AlertController.SendSafeDiagnostic(r.Context(), sess.DeviceID)
	if err != nil {
		writeError(w, nethttp.StatusInternalServerError, "diagnostic dispatch failed")
		return
	}
	writeJSON(w, SafePushTestResult{State: result.State, PushServiceAccepted: result.Accepted, NoticeID: result.NoticeID})
}

func (h *handler) requireAuth(next nethttp.HandlerFunc) nethttp.HandlerFunc {
	return func(w nethttp.ResponseWriter, r *nethttp.Request) {
		sess, ok := h.authenticatedSession(w, r)
		if !ok {
			writeError(w, nethttp.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), sessionKey, sess)))
	}
}

// requireRead protects GET read routes: a paired-device session as in
// requireAuth, or the preview read grant for unpaired loopback browsers.
func (h *handler) requireRead(next nethttp.HandlerFunc) nethttp.HandlerFunc {
	return func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if sess, ok := h.authenticatedSession(w, r); ok {
			next(w, r.WithContext(context.WithValue(r.Context(), sessionKey, sess)))
			return
		}
		if h.previewReadGranted(r) {
			next(w, r.WithContext(context.WithValue(r.Context(), readOnlyKey, true)))
			return
		}
		writeError(w, nethttp.StatusUnauthorized, "unauthorized")
	}
}

func (h *handler) authenticatedSession(w nethttp.ResponseWriter, r *nethttp.Request) (auth.Session, bool) {
	token := bearerToken(r)
	if token == "" {
		if c, err := r.Cookie("ibkr_app_session"); err == nil {
			token = c.Value
		}
	}
	sess, ok := h.deps.Auth.Authenticate(token)
	if !ok {
		sess, ok = h.deviceCookieSession(w, r)
	}
	return sess, ok
}

// deviceCookieSession mints a session from the long-lived device cookie.
// This is the continuity path for clients whose script storage does not
// survive — the iOS home-screen web app inherits Safari's cookies but not
// its localStorage/IndexedDB, so the key/secret re-login can never run
// there. Every outcome is logged: a silent 401 on the phone is otherwise
// undiagnosable from the Mac.
func (h *handler) deviceCookieSession(w nethttp.ResponseWriter, r *nethttp.Request) (auth.Session, bool) {
	c, err := r.Cookie(deviceCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return auth.Session{}, false
	}
	sess, err := h.deps.Auth.AuthenticateDeviceCookie(c.Value)
	if err != nil {
		slog.Info("canary app auth: device cookie rejected", "method", r.Method, "path", r.URL.Path, "error", err)
		return auth.Session{}, false
	}
	slog.Info("canary app auth: session minted from device cookie", "device_id", sess.DeviceID, "method", r.Method, "path", r.URL.Path)
	setSessionCookie(w, r, sess.Token, sess.ExpiresAt)
	// Slide the cookie's clock without rotating its value (twin jars).
	setDeviceCookie(w, r, c.Value)
	return sess, true
}

func (h *handler) session(r *nethttp.Request) (auth.Session, bool) {
	v := r.Context().Value(sessionKey)
	sess, ok := v.(auth.Session)
	return sess, ok
}

func (h *handler) authStatus(r *nethttp.Request) map[string]any {
	sess, ok := h.session(r)
	if !ok {
		// The preview read grant is authenticated enough to render: without
		// this the SPA would show the pairing screen over data it already has.
		if granted, _ := r.Context().Value(readOnlyKey).(bool); granted {
			return map[string]any{"authenticated": true, "read_only": true}
		}
		return map[string]any{"authenticated": false}
	}
	device, _ := h.deps.Store.Device(sess.DeviceID)
	return map[string]any{
		"authenticated": true,
		"session":       sess,
		"device":        device,
	}
}

const maxJSONRequestBytes int64 = 1 << 20

func decodeJSON(w nethttp.ResponseWriter, r *nethttp.Request, dst any) error {
	defer r.Body.Close()
	dec, err := boundedJSONDecoder(w, r)
	if err != nil {
		return err
	}
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return jsonShapeError(err, "request body must contain exactly one JSON value")
	}
	return nil
}

func decodeAttentionReadRequest(w nethttp.ResponseWriter, r *nethttp.Request) (uint64, error) {
	defer r.Body.Close()
	dec, err := boundedJSONDecoder(w, r)
	if err != nil {
		return 0, err
	}
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return 0, jsonShapeError(err, "attention read body must be an object")
	}
	key, err := dec.Token()
	if err != nil || key != "through_seq" {
		return 0, jsonShapeError(err, "attention read body must contain through_seq")
	}
	var throughSeq *uint64
	if err := dec.Decode(&throughSeq); err != nil || throughSeq == nil {
		return 0, jsonShapeError(err, "through_seq must be an unsigned integer")
	}
	end, err := dec.Token()
	if err != nil || end != json.Delim('}') {
		return 0, jsonShapeError(err, "attention read body must contain only through_seq")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return 0, jsonShapeError(err, "attention read body must contain exactly one object")
	}
	return *throughSeq, nil
}

func boundedJSONDecoder(w nethttp.ResponseWriter, r *nethttp.Request) (*json.Decoder, error) {
	if r.ContentLength > maxJSONRequestBytes {
		return nil, &nethttp.MaxBytesError{Limit: maxJSONRequestBytes}
	}
	r.Body = nethttp.MaxBytesReader(w, r.Body, maxJSONRequestBytes)
	return json.NewDecoder(r.Body), nil
}

func jsonShapeError(err error, message string) error {
	if _, ok := errors.AsType[*nethttp.MaxBytesError](err); ok {
		return err
	}
	return errors.New(message)
}

func writeJSONRequestError(w nethttp.ResponseWriter, err error, badRequestMessage string) {
	if _, ok := errors.AsType[*nethttp.MaxBytesError](err); ok {
		writeError(w, nethttp.StatusRequestEntityTooLarge, "request body exceeds 1 MiB limit")
		return
	}
	if badRequestMessage == "" {
		badRequestMessage = err.Error()
	}
	writeError(w, nethttp.StatusBadRequest, badRequestMessage)
}

func writeJSON(w nethttp.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w nethttp.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func bearerToken(r *nethttp.Request) string {
	raw := r.Header.Get("Authorization")
	if raw == "" {
		return ""
	}
	typ, token, ok := strings.Cut(raw, " ")
	if !ok || !strings.EqualFold(typ, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func setSessionCookie(w nethttp.ResponseWriter, r *nethttp.Request, token string, expires time.Time) {
	nethttp.SetCookie(w, &nethttp.Cookie{
		Name:     "ibkr_app_session",
		Value:    token,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		SameSite: nethttp.SameSiteStrictMode,
		Secure:   requestIsHTTPS(r),
	})
}

const (
	deviceCookieName = "ibkr_app_device"
	// 400 days, the browser cookie-lifetime cap; the clock slides on every
	// device-cookie login.
	deviceCookieMaxAge = 400 * 24 * 60 * 60
)

func setDeviceCookie(w nethttp.ResponseWriter, r *nethttp.Request, value string) {
	nethttp.SetCookie(w, &nethttp.Cookie{
		Name:     deviceCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   deviceCookieMaxAge,
		HttpOnly: true,
		// Lax, not Strict: the first navigation into the app after a QR
		// scan is a cross-site top-level navigation and must still carry
		// the continuity credential.
		SameSite: nethttp.SameSiteLaxMode,
		Secure:   requestIsHTTPS(r),
	})
}

func requestIsHTTPS(r *nethttp.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

type interfaceAddrsFunc func() ([]net.Addr, error)

func isDirectLocalMacRequest(r *nethttp.Request) bool {
	if r == nil || hasForwardedOriginHeader(r.Header) {
		return false
	}
	return isLocalMac(r.RemoteAddr)
}

func hasForwardedOriginHeader(h nethttp.Header) bool {
	for _, k := range []string{"X-Forwarded-Proto", "X-Forwarded-Host", "X-Forwarded-For", "Forwarded"} {
		if len(h.Values(k)) > 0 {
			return true
		}
	}
	return false
}

func isLocalMac(remote string) bool {
	return isLocalMacWithAddrs(remote, net.InterfaceAddrs)
}

func isLocalMacWithAddrs(remote string, addrs interfaceAddrsFunc) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	return isLocalInterfaceIP(ip, addrs)
}

func isLocalInterfaceIP(ip net.IP, addrs interfaceAddrsFunc) bool {
	if addrs == nil {
		return false
	}
	items, err := addrs()
	if err != nil {
		return false
	}
	for _, item := range items {
		var local net.IP
		switch v := item.(type) {
		case *net.IPNet:
			local = v.IP
		case *net.IPAddr:
			local = v.IP
		default:
			continue
		}
		if local != nil && local.Equal(ip) {
			return true
		}
	}
	return false
}

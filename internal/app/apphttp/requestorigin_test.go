// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package apphttp

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/osauer/canary/v4/internal/app/auth"
)

type originRequest struct {
	method, target, body, contentType, peer string
	header                                  map[string]string
	cookie                                  *http.Cookie
}

func (c originRequest) send(handler http.Handler) *httptest.ResponseRecorder {
	req := httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
	req.RemoteAddr = c.peer
	if c.contentType != "" {
		req.Header.Set("Content-Type", c.contentType)
	}
	for k, v := range c.header {
		req.Header.Set(k, v)
	}
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}

var localOnlyRoutes = []struct{ method, path, body string }{
	{http.MethodPost, "/api/pairing/sessions", `{}`},
	{http.MethodGet, "/api/devices", ``},
	{http.MethodPost, "/api/devices/prune", `{"keep_days":7}`},
	{http.MethodGet, AppStatusPath, ``},
	{http.MethodPost, PushDiagnosticPath, `{}`},
}

func TestLocalOnlyRoutesRefuseBrowserPagesFromElsewhere(t *testing.T) {
	t.Parallel()
	handler := newTestHandler(t).Handler()
	cases := map[string]struct {
		host   string
		header map[string]string
	}{
		"foreign host":                 {"page.example:8765", nil},
		"foreign host with own origin": {"page.example:8765", map[string]string{"Origin": "http://page.example:8765", "Sec-Fetch-Site": "same-origin"}},
		"name resembling an address":   {"127.0.0.1.page.example:8765", nil},
		"name under localhost":         {"page.localhost:8765", nil},
		"address of another machine":   {"192.0.2.10:8765", nil},
		"foreign origin":               {"127.0.0.1:8765", map[string]string{"Origin": "https://page.example"}},
		"other port on this machine":   {"127.0.0.1:8765", map[string]string{"Origin": "http://127.0.0.1:9000"}},
		"other scheme":                 {"127.0.0.1:8765", map[string]string{"Origin": "https://127.0.0.1:8765"}},
		"opaque origin":                {"127.0.0.1:8765", map[string]string{"Origin": "null"}},
		"cross-site fetch":             {"127.0.0.1:8765", map[string]string{"Sec-Fetch-Site": "cross-site"}},
		"same-site fetch":              {"127.0.0.1:8765", map[string]string{"Sec-Fetch-Site": "same-site"}},
	}
	for _, route := range localOnlyRoutes {
		for name, tc := range cases {
			res := originRequest{
				method: route.method, target: "http://" + tc.host + route.path, body: route.body,
				contentType: "application/json", peer: "127.0.0.1:50000", header: tc.header,
			}.send(handler)
			if res.Code != http.StatusForbidden {
				t.Errorf("%s %s, %s: status=%d, want 403", route.method, route.path, name, res.Code)
			}
		}
	}
}

func TestLocalOnlyRoutesTakeOnlyDeclaredJSON(t *testing.T) {
	t.Parallel()
	handler := newTestHandler(t).Handler()
	for _, route := range localOnlyRoutes {
		if route.body == "" {
			continue
		}
		for contentType, want := range map[string]int{
			"": http.StatusUnsupportedMediaType, "text/plain": http.StatusUnsupportedMediaType,
			"application/x-www-form-urlencoded": http.StatusUnsupportedMediaType,
			"application/json":                  http.StatusOK, "application/json; charset=utf-8": http.StatusOK,
		} {
			res := originRequest{
				method: route.method, target: "http://127.0.0.1:8765" + route.path, body: route.body,
				contentType: contentType, peer: "127.0.0.1:50000",
			}.send(handler)
			if res.Code != want {
				t.Errorf("%s with content type %q: status=%d, want %d", route.path, contentType, res.Code, want)
			}
		}
	}
}

func TestLocalOnlyRoutesServeThisMachine(t *testing.T) {
	t.Parallel()
	handler := newTestHandler(t).Handler()
	hosts := map[string]string{"127.0.0.1:8765": "127.0.0.1:50000", "localhost:8765": "127.0.0.1:50000", "[::1]:8765": "[::1]:50000", "localhost": "127.0.0.1:50000"}
	if own := ownInterfaceIP(t); own != "" {
		hosts[net.JoinHostPort(own, "8765")] = net.JoinHostPort(own, "50000")
	}
	for host, peer := range hosts {
		for name, header := range map[string]map[string]string{
			"command line":      nil,
			"typed address":     {"Sec-Fetch-Site": "none"},
			"same-origin fetch": {"Origin": "http://" + host, "Sec-Fetch-Site": "same-origin"},
		} {
			for _, route := range localOnlyRoutes {
				contentType := ""
				if route.body != "" {
					contentType = "application/json"
				}
				res := originRequest{
					method: route.method, target: "http://" + host + route.path, body: route.body,
					contentType: contentType, peer: peer, header: header,
				}.send(handler)
				if res.Code != http.StatusOK {
					t.Errorf("%s %s at %s, %s: status=%d, want 200; body=%s", route.method, route.path, host, name, res.Code, res.Body.String())
				}
			}
		}
	}
}

func TestLocalOnlyRoutesRefuseAnotherMachine(t *testing.T) {
	t.Parallel()
	handler := newTestHandler(t).Handler()
	for _, route := range localOnlyRoutes {
		res := originRequest{
			method: route.method, target: "http://127.0.0.1:8765" + route.path, body: route.body,
			contentType: "application/json", peer: "192.0.2.10:50000",
		}.send(handler)
		if res.Code != http.StatusForbidden {
			t.Errorf("%s from another machine: status=%d, want 403", route.path, res.Code)
		}
	}
}

func ownInterfaceIP(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range addrs {
		if n, ok := addr.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			return n.IP.String()
		}
	}
	return ""
}

// A phone completes pairing from another machine, at whatever address the
// person gave it; the one-use code from the local-only route is its authority.
func TestPairingCompletesAtEveryAddressAPhoneUses(t *testing.T) {
	t.Parallel()
	handler := newTestHandler(t).Handler() // configured public URL: https://relay.example
	for name, tc := range map[string]struct {
		host   string
		header map[string]string
		want   int
	}{
		"LAN address, plain HTTP": {"192.168.1.5:8765", map[string]string{"Origin": "http://192.168.1.5:8765"}, http.StatusOK},
		"LAN name, plain HTTP":    {"mac.local:8765", map[string]string{"Origin": "http://mac.local:8765"}, http.StatusOK},
		"relay":                   {"relay.example", map[string]string{"Origin": "https://relay.example", "Sec-Fetch-Site": "same-origin", "X-Forwarded-Proto": "https", "X-Forwarded-Host": "relay.example"}, http.StatusOK},
		"public URL, proxy rewrites Host, older browser": {"127.0.0.1:8765", map[string]string{"Origin": "https://relay.example"}, http.StatusOK},
		"unlisted URL, proxy rewrites Host":              {"127.0.0.1:8765", map[string]string{"Origin": "https://mac.example", "Sec-Fetch-Site": "same-origin"}, http.StatusOK},
		"page from elsewhere":                            {"192.168.1.5:8765", map[string]string{"Origin": "https://page.example", "Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		"page from elsewhere, older browser":             {"192.168.1.5:8765", map[string]string{"Origin": "https://page.example"}, http.StatusForbidden},
	} {
		start := originRequest{method: http.MethodPost, target: "http://127.0.0.1:8765/api/pairing/sessions", peer: "127.0.0.1:50000"}.send(handler)
		var session auth.PairingSession
		if err := json.NewDecoder(start.Body).Decode(&session); err != nil || session.Nonce == "" {
			t.Fatalf("start pairing: status=%d err=%v", start.Code, err)
		}
		body, err := json.Marshal(map[string]string{"pairing_id": session.ID, "nonce": session.Nonce, "device_name": "iPhone"})
		if err != nil {
			t.Fatal(err)
		}
		res := originRequest{
			method: http.MethodPost, target: "http://" + tc.host + "/api/pairing/complete", body: string(body),
			contentType: "application/json", peer: "192.168.1.20:50000", header: tc.header,
		}.send(handler)
		if res.Code != tc.want {
			t.Errorf("%s: status=%d, want %d; body=%s", name, res.Code, tc.want, res.Body.String())
		}
	}
}

// Browsers attach the session cookie to requests from any port of the same
// host, so a paired session alone does not prove that Canary's page asked.
func TestPairedActionsRefuseOtherPagesOnTheSameHost(t *testing.T) {
	t.Parallel()
	handler := newTestHandler(t).Handler()
	cookie := routeSessionCookie(t, handler)
	send := func(header map[string]string) int {
		return originRequest{
			method: http.MethodPost, target: "http://192.168.1.5:8765/api/orders/ord-1/cancel",
			body: `{"confirm_account":"DU123","confirm_mode":"paper"}`, contentType: "text/plain",
			peer: "192.168.1.20:50000", header: header, cookie: cookie,
		}.send(handler).Code
	}
	for name, tc := range map[string]struct {
		header map[string]string
		want   int
	}{
		"other port":                {map[string]string{"Origin": "http://192.168.1.5:9000", "Sec-Fetch-Site": "same-site"}, http.StatusForbidden},
		"other port, older browser": {map[string]string{"Origin": "http://192.168.1.5:9000"}, http.StatusForbidden},
		"the app itself":            {map[string]string{"Origin": "http://192.168.1.5:8765"}, http.StatusOK},
	} {
		if got := send(tc.header); got != tc.want {
			t.Errorf("%s: cancel status=%d, want %d", name, got, tc.want)
		}
	}
}

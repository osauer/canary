// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package apphttp

import (
	"mime"
	"net"
	nethttp "net/http"
	"net/url"
	"strings"
)

// A browser on this machine or on the network can be made to send requests
// here by any page it shows, so where a connection comes from does not say who
// asked. Two gates decide that before a handler runs:
//
//   - localOnly, for operator control without a paired device;
//   - fromOwnPage, for everything else that changes state or signs a device in.

// localOnly serves next only to a program or a Canary page on this machine:
//
//   - a loopback or own-interface peer, and no forwarding header, which marks
//     relayed traffic;
//   - a Host that is localhost or one of this machine's addresses, never
//     another name: whoever owns a name can point it at this machine and make
//     their page's requests look same-origin;
//   - no other page's Origin or Sec-Fetch-Site;
//   - a body only as declared JSON, which a page elsewhere cannot send without
//     asking first.
//
// refusal completes the sentence a refused caller reads.
func (h *handler) localOnly(refusal string, next nethttp.HandlerFunc) nethttp.HandlerFunc {
	return func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if !isDirectLocalMacRequest(r) {
			writeError(w, nethttp.StatusForbidden, refusal+", at localhost or this Mac's IP address")
			return
		}
		if r.ContentLength != 0 && !isJSONRequest(r) {
			writeError(w, nethttp.StatusUnsupportedMediaType, "request body must be application/json")
			return
		}
		next(w, r)
	}
}

// fromOwnPage refuses state-changing requests that a browser marks as coming
// from another origin. Cookies are not enough: browsers send them with requests
// from any port of the same host. It does not restrict Host, because a phone
// reaches the app by LAN address, public URL or relay.
func (h *handler) fromOwnPage(next nethttp.HandlerFunc) nethttp.HandlerFunc {
	return func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if err := h.crossOrigin.Check(r); err != nil {
			writeError(w, nethttp.StatusForbidden, "request came from another site")
			return
		}
		next(w, r)
	}
}

// newCrossOriginProtection trusts the configured public URL by name, for a
// proxy that rewrites Host in front of a browser that sends no Sec-Fetch-Site.
func newCrossOriginProtection(publicURL string) *nethttp.CrossOriginProtection {
	protection := nethttp.NewCrossOriginProtection()
	if u, err := url.Parse(publicURL); err == nil && u.Host != "" {
		// Only an unusable URL fails here, and then no page has that origin.
		_ = protection.AddTrustedOrigin(strings.ToLower(u.Scheme + "://" + u.Host))
	}
	return protection
}

func isDirectLocalMacRequest(r *nethttp.Request) bool {
	if hasForwardedOriginHeader(r.Header) || !sameOriginOrNoPage(r) {
		return false
	}
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !isLocalIP(peer) {
		return false
	}
	host := (&url.URL{Host: r.Host}).Hostname()
	return strings.EqualFold(host, "localhost") || isLocalIP(host)
}

func hasForwardedOriginHeader(h nethttp.Header) bool {
	for _, k := range []string{"X-Forwarded-Proto", "X-Forwarded-Host", "X-Forwarded-For", "Forwarded"} {
		if len(h.Values(k)) > 0 {
			return true
		}
	}
	return false
}

// sameOriginOrNoPage reports whether r carries no sign of another page: no
// Origin but the one it was sent to, and no Sec-Fetch-Site naming another site.
// Unlike [nethttp.CrossOriginProtection] it also judges GET requests.
func sameOriginOrNoPage(r *nethttp.Request) bool {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if origin := r.Header.Get("Origin"); origin != "" && !strings.EqualFold(origin, scheme+"://"+r.Host) {
		return false
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "none", "same-origin":
		return true
	default:
		return false
	}
}

func isJSONRequest(r *nethttp.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mediaType == "application/json"
}

// isLocalIP reports whether host is an IP literal of this machine.
func isLocalIP(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		switch v := addr.(type) {
		case *net.IPNet:
			if v.IP.Equal(ip) {
				return true
			}
		case *net.IPAddr:
			if v.IP.Equal(ip) {
				return true
			}
		}
	}
	return false
}

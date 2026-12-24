// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	mobileapp "github.com/osauer/canary/v4/internal/app"
)

// The app host's own gate decides here: every local-control command must still
// be served, whatever form of this machine's address the person passes.
func TestLocalControlCommandsPassTheAppHostGate(t *testing.T) {
	dir := t.TempDir()
	app, err := mobileapp.New(mobileapp.Options{
		Addr: "127.0.0.1:0", PublicURL: "http://127.0.0.1", StateDir: dir,
		SocketPath: filepath.Join(dir, "no-daemon.sock"), Version: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	server := httptest.NewServer(app.Server.Handler())
	t.Cleanup(server.Close)
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// Any name dials the test server, so the listen address can be one.
	previous := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = previous })
	http.DefaultClient.Transport = &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, server.Listener.Addr().String())
	}}
	commands := map[string]func(addr string) error{
		"pair": func(addr string) error { _, err := createPairingSession(addr, ""); return err },
		"pair with public URL": func(addr string) error {
			_, err := createPairingSession(addr, "https://mac.example")
			return err
		},
		"status":    func(addr string) error { _, err := fetchAppStatus(context.Background(), addr); return err },
		"push-test": func(addr string) error { _, err := postAppPushDiagnostic(context.Background(), addr); return err },
	}
	for _, addr := range []string{"127.0.0.1:" + port, "localhost:" + port, "0.0.0.0:" + port, "mac.example:" + port} {
		for name, run := range commands {
			if err := run(addr); err != nil {
				t.Errorf("%s at %s: %v", name, addr, err)
			}
		}
		for name, args := range map[string][]string{"devices": {"--addr", addr, "--json"}, "devices prune": {"prune", "--addr", addr, "--json"}} {
			if code := runAppDevices(args); code != 0 {
				t.Errorf("%s at %s: exit %d", name, addr, code)
			}
		}
	}
}

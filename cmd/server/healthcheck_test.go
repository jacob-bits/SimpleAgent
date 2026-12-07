package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestHealthcheckTarget(t *testing.T) {
	tests := []struct {
		name    string
		addr    string
		want    string
		wantErr bool
	}{
		{name: "empty uses server default", addr: "", want: "127.0.0.1:8080"},
		{name: "loopback passthrough", addr: "127.0.0.1:9090", want: "127.0.0.1:9090"},
		{name: "ipv6 loopback passthrough", addr: "[::1]:9090", want: "[::1]:9090"},
		{name: "ipv4 wildcard becomes loopback", addr: "0.0.0.0:8080", want: "127.0.0.1:8080"},
		{name: "ipv6 wildcard becomes loopback", addr: "[::]:8080", want: "[::1]:8080"},
		{name: "empty host becomes loopback", addr: ":8080", want: "127.0.0.1:8080"},
		{name: "spaces are trimmed", addr: " 127.0.0.1:8080 ", want: "127.0.0.1:8080"},
		{name: "missing port", addr: "localhost", wantErr: true},
		{name: "invalid address", addr: "not an address", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := healthcheckTarget(tc.addr)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("healthcheckTarget(%q) = %q, want an error", tc.addr, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("healthcheckTarget(%q): %v", tc.addr, err)
			}
			if got != tc.want {
				t.Fatalf("healthcheckTarget(%q) = %q, want %q", tc.addr, got, tc.want)
			}
		})
	}
}

func TestRunHealthcheck(t *testing.T) {
	ready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ready.Close)

	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(unavailable.Close)

	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(notFound.Close)

	tests := []struct {
		name    string
		addr    string
		want    int
		wantErr string
	}{
		{name: "ready", addr: hostPort(t, ready.URL), want: exitOK},
		{name: "unavailable", addr: hostPort(t, unavailable.URL), want: exitRun, wantErr: "503"},
		{name: "not found", addr: hostPort(t, notFound.URL), want: exitRun, wantErr: "404"},
		{name: "invalid address", addr: "not-an-address", want: exitRun, wantErr: "healthcheck addr"},
		{name: "connection refused", addr: closedAddr(t), want: exitRun, wantErr: "healthcheck:"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), []string{"-healthcheck", "-addr", tc.addr}, &stdout, &stderr)
			if code != tc.want {
				t.Fatalf("run() = %d, want %d; stderr=%q", code, tc.want, stderr.String())
			}
			if tc.wantErr == "" {
				if stderr.Len() != 0 {
					t.Fatalf("stderr = %q, want empty on a ready probe", stderr.String())
				}
				return
			}
			if !strings.Contains(stderr.String(), tc.wantErr) {
				t.Fatalf("stderr = %q, want it to contain %q", stderr.String(), tc.wantErr)
			}
		})
	}
}

// TestRunHealthcheckIgnoresConfig pins the property that keeps the probe
// usable while the configuration is broken: the healthcheck path must not load
// or validate the config file.
func TestRunHealthcheckIgnoresConfig(t *testing.T) {
	ready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ready.Close)

	missing := filepath.Join(t.TempDir(), "missing.yaml")
	var stdout, stderr bytes.Buffer
	code := run(context.Background(),
		[]string{"-healthcheck", "-config", missing, "-addr", hostPort(t, ready.URL)},
		&stdout, &stderr)
	if code != exitOK {
		t.Fatalf("run() = %d, want %d; stderr=%q", code, exitOK, stderr.String())
	}
}

func hostPort(t *testing.T, rawURL string) string {
	t.Helper()
	addr := strings.TrimPrefix(rawURL, "http://")
	if addr == rawURL {
		t.Fatalf("unexpected test server URL %q", rawURL)
	}
	return addr
}

// closedAddr reserves a loopback port and releases it, giving the probe a
// connection that is refused rather than a server that answers.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback address: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("release loopback address: %v", err)
	}
	return addr
}

package api_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"simpleagent/internal/api"
)

func TestNewAuthDevLocal(t *testing.T) {
	auth, err := api.NewAuth("127.0.0.1:8080", "", nil)
	if err != nil {
		t.Fatalf("NewAuth() error = %v", err)
	}
	if auth.Mode() != "dev-local" {
		t.Fatalf("mode = %q", auth.Mode())
	}
	principal, err := auth.Authenticate(httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil || principal.TenantID != "local" {
		t.Fatalf("principal = %+v, err = %v", principal, err)
	}
}

func TestNewAuthRequiresKeysOffLoopback(t *testing.T) {
	for _, addr := range []string{":8080", "0.0.0.0:8080", "192.168.1.5:8080"} {
		if _, err := api.NewAuth(addr, "", nil); err == nil {
			t.Fatalf("NewAuth(%q) error = nil, want keys required", addr)
		}
	}
	for _, addr := range []string{"127.0.0.1:8080", "[::1]:8080", "localhost:8080"} {
		if _, err := api.NewAuth(addr, "", nil); err != nil {
			t.Fatalf("NewAuth(%q) error = %v, want dev-local", addr, err)
		}
	}
}

func TestNewAuthKeys(t *testing.T) {
	tenants := map[string]struct{}{"acme": {}, "beta": {}}
	auth, err := api.NewAuth("0.0.0.0:8080", "acme:secret1, beta:secret2", tenants)
	if err != nil {
		t.Fatalf("NewAuth() error = %v", err)
	}
	if auth.Mode() != "key" {
		t.Fatalf("mode = %q", auth.Mode())
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer secret2")
	principal, err := auth.Authenticate(req)
	if err != nil || principal.TenantID != "beta" {
		t.Fatalf("principal = %+v, err = %v", principal, err)
	}

	req.Header.Set("Authorization", "Bearer nope")
	if _, err := auth.Authenticate(req); !errors.Is(err, api.ErrUnauthenticated) {
		t.Fatalf("wrong key error = %v", err)
	}
	if _, err := auth.Authenticate(httptest.NewRequest(http.MethodGet, "/", nil)); !errors.Is(err, api.ErrUnauthenticated) {
		t.Fatalf("missing header error = %v", err)
	}
}

func TestNewAuthRejects(t *testing.T) {
	tenants := map[string]struct{}{"acme": {}}
	tests := []struct {
		name    string
		addr    string
		spec    string
		tenants map[string]struct{}
	}{
		{"keys without tenants", "0.0.0.0:8080", "acme:secret", nil},
		{"unknown tenant", "0.0.0.0:8080", "other:secret", tenants},
		{"malformed entry", "0.0.0.0:8080", "acmesecret", tenants},
		{"empty secret", "0.0.0.0:8080", "acme:", tenants},
		{"duplicate secret", "0.0.0.0:8080", "acme:secret,acme:secret", tenants},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := api.NewAuth(tt.addr, tt.spec, tt.tenants); err == nil {
				t.Fatal("NewAuth() error = nil, want error")
			}
		})
	}
}

package api

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"

	"simpleagent/internal/run"
)

// ErrUnauthenticated is returned when a request carries no valid credentials.
var ErrUnauthenticated = errors.New("api: unauthenticated")

// Authenticator maps an HTTP request to the principal that owns it.
type Authenticator interface {
	Authenticate(r *http.Request) (run.Principal, error)
}

// Auth implements the two Phase 1 modes: static keys and dev-local.
type Auth struct {
	mode  string
	keys  map[string]run.Principal
	local run.Principal
}

// NewAuth builds the authenticator from the listen address and the key spec.
//
//	spec empty + loopback   -> dev-local, principal tenant is the reserved "local"
//	spec empty + non-loop    -> error, the server must not run unauthenticated
//	spec non-empty           -> key mode, "tenant:secret[,tenant:secret]"
func NewAuth(addr, spec string, knownTenants map[string]struct{}) (*Auth, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		if !isLoopbackAddr(addr) {
			return nil, fmt.Errorf("api: api keys are required when listening on %q", addr)
		}
		return &Auth{mode: "dev-local", local: run.Principal{TenantID: "local"}}, nil
	}
	if len(knownTenants) == 0 {
		return nil, errors.New("api: tenants must be configured before enabling API keys")
	}

	keys := make(map[string]run.Principal)
	for _, entry := range strings.Split(spec, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		tenant, secret, ok := strings.Cut(entry, ":")
		if !ok || tenant == "" || secret == "" {
			return nil, fmt.Errorf("api: invalid key entry %q, want tenant:secret", entry)
		}
		if _, ok := knownTenants[tenant]; !ok {
			return nil, fmt.Errorf("api: key references unknown tenant %q", tenant)
		}
		if _, duplicate := keys[secret]; duplicate {
			return nil, errors.New("api: duplicate key secret")
		}
		keys[secret] = run.Principal{TenantID: tenant}
	}
	if len(keys) == 0 {
		return nil, errors.New("api: no api keys configured")
	}
	return &Auth{mode: "key", keys: keys}, nil
}

// Mode reports "key" or "dev-local" for startup logs and /healthz.
func (a *Auth) Mode() string {
	if a == nil {
		return "unknown"
	}
	return a.mode
}

// Authenticate implements Authenticator.
func (a *Auth) Authenticate(r *http.Request) (run.Principal, error) {
	if a == nil {
		return run.Principal{}, ErrUnauthenticated
	}
	if a.mode == "dev-local" {
		return a.local, nil
	}
	const prefix = "Bearer "
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, prefix) {
		return run.Principal{}, ErrUnauthenticated
	}
	secret := strings.TrimPrefix(header, prefix)

	var match *run.Principal
	for key, principal := range a.keys {
		if subtle.ConstantTimeCompare([]byte(key), []byte(secret)) == 1 {
			found := principal
			match = &found
		}
	}
	if match == nil {
		return run.Principal{}, ErrUnauthenticated
	}
	return *match, nil
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	switch host {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

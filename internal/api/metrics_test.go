package api_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"simpleagent/internal/api"
	"simpleagent/internal/metrics"
	"simpleagent/internal/obs"
	"simpleagent/internal/run"
	"simpleagent/internal/runmgr"
	"simpleagent/internal/store"
	"simpleagent/internal/store/memory"
)

// newInstrumentedServer builds the API over st with metrics on.
func newInstrumentedServer(t *testing.T, st store.Store, mtr *metrics.Metrics) *httptest.Server {
	t.Helper()
	mgr, err := runmgr.New(runmgr.Config{
		MaxConcurrent: 1,
		QueueSize:     2,
		RunTimeout:    5 * time.Second,
		Tenants:       map[string]runmgr.TenantPolicy{"acme": {}},
		Metrics:       mtr,
	}, &scriptedRunner{}, st)
	if err != nil {
		t.Fatalf("runmgr.New: %v", err)
	}
	srv, err := api.New(api.Deps{
		Manager: mgr,
		Auth:    fakeAuth{principal: run.Principal{TenantID: "acme"}, mode: "key"},
		Logger:  obs.New(slog.LevelError, io.Discard),
		Metrics: mtr,
	})
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = mgr.Close(ctx)
	})
	return ts
}

func TestMetricsEndpoint(t *testing.T) {
	ts := newInstrumentedServer(t, memory.New(), metrics.New())
	if status, body := do(t, ts, http.MethodGet, "/healthz", ""); status != http.StatusOK {
		t.Fatalf("healthz = %d %s", status, body)
	}
	status, body := do(t, ts, http.MethodGet, "/metrics", "")
	if status != http.StatusOK {
		t.Fatalf("metrics = %d %s", status, body)
	}
	want := `simpleagent_http_requests_total{route="/healthz",status="200"} 1`
	if !strings.Contains(string(body), want) {
		t.Fatalf("metrics body is missing %q:\n%s", want, body)
	}
}

func TestMetricsEndpointDisabled(t *testing.T) {
	ts, _ := newServer(t, &scriptedRunner{}, fakeAuth{principal: run.Principal{TenantID: "acme"}})
	if status, body := do(t, ts, http.MethodGet, "/metrics", ""); status != http.StatusNotFound {
		t.Fatalf("metrics = %d %s, want 404", status, body)
	}
}

// failingPingStore keeps every operation but the readiness probe.
type failingPingStore struct{ store.Store }

func (failingPingStore) Ping(context.Context) error { return errors.New("db down") }

func TestReadyzFailsWhenTheStoreIsUnreachable(t *testing.T) {
	ts := newInstrumentedServer(t, failingPingStore{Store: memory.New()}, nil)
	status, body := do(t, ts, http.MethodGet, "/readyz", "")
	if status != http.StatusServiceUnavailable || !strings.Contains(string(body), "unavailable") {
		t.Fatalf("readyz = %d %s", status, body)
	}
}

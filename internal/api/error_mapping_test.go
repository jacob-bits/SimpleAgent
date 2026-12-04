package api_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"simpleagent/internal/agent"
	"simpleagent/internal/api"
	"simpleagent/internal/obs"
	"simpleagent/internal/run"
	"simpleagent/internal/runmgr"
	"simpleagent/internal/store/memory"
)

// newServerWith builds a server around a caller-supplied manager config.
func newServerWith(t *testing.T, cfg runmgr.Config, runner runmgr.Runner, auth api.Authenticator) (*httptest.Server, *runmgr.Manager) {
	t.Helper()
	mgr, err := runmgr.New(cfg, runner, memory.New())
	if err != nil {
		t.Fatalf("runmgr.New: %v", err)
	}
	srv, err := api.New(api.Deps{
		Manager: mgr,
		Auth:    auth,
		Logger:  obs.New(slog.LevelError, io.Discard),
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
	return ts, mgr
}

// doHeaders is do() with access to the response headers.
func doHeaders(t *testing.T, ts *httptest.Server, method, path, body string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, resp.Header, data
}

// errorCode decodes error.code from an error envelope.
func errorCode(t *testing.T, body []byte) string {
	t.Helper()
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode error body: %v (%s)", err, body)
	}
	return envelope.Error.Code
}

// TestQueueFullResponse pins the documented 429 contract: TOO_MANY_RUNS plus a
// Retry-After hint, only when both the workers and the queue are busy.
func TestQueueFullResponse(t *testing.T) {
	block := make(chan struct{})
	runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
	ts, _ := newServerWith(t, runmgr.Config{
		MaxConcurrent: 1,
		QueueSize:     1,
		RunTimeout:    5 * time.Second,
		Tenants:       map[string]runmgr.TenantPolicy{"acme": {AllowedRoots: []string{"/srv/acme"}}},
	}, runner, fakeAuth{principal: run.Principal{TenantID: "acme"}})

	if status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"first"}`); status != http.StatusAccepted {
		t.Fatalf("first create = %d, body = %s", status, body)
	}
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first run did not start")
	}

	// One slot: the first run holds the worker, the second fills the queue.
	if status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"second"}`); status != http.StatusAccepted {
		t.Fatalf("second create = %d, body = %s", status, body)
	}
	status, header, body := doHeaders(t, ts, http.MethodPost, "/v1/runs", `{"input":"third"}`)
	if status != http.StatusTooManyRequests {
		t.Fatalf("third create = %d, body = %s", status, body)
	}
	if code := errorCode(t, body); code != "TOO_MANY_RUNS" {
		t.Fatalf("code = %q, want TOO_MANY_RUNS", code)
	}
	if got := header.Get("Retry-After"); got == "" {
		t.Fatal("429 response is missing Retry-After")
	}
	close(block)
}

func TestUnknownTenantResponse(t *testing.T) {
	ts, _ := newServer(t, &scriptedRunner{}, fakeAuth{principal: run.Principal{TenantID: "ghost"}})
	status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"q"}`)
	if status != http.StatusForbidden {
		t.Fatalf("status = %d, body = %s", status, body)
	}
	if code := errorCode(t, body); code != "UNKNOWN_TENANT" {
		t.Fatalf("code = %q, want UNKNOWN_TENANT", code)
	}
}

func TestCancelTerminalRun(t *testing.T) {
	runner := &scriptedRunner{result: agent.Result{Answer: "ok", Reason: agent.StopFinalAnswer}}
	ts, _ := newServer(t, runner, fakeAuth{principal: run.Principal{TenantID: "acme"}})

	_, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"q"}`)
	id := decodeRun(t, body)["id"].(string)
	waitStatus(t, ts, id, "succeeded")

	status, body := do(t, ts, http.MethodPost, "/v1/runs/"+id+"/cancel", "")
	if status != http.StatusConflict {
		t.Fatalf("cancel terminal = %d, body = %s", status, body)
	}
	if code := errorCode(t, body); code != "RUN_TERMINAL" {
		t.Fatalf("code = %q, want RUN_TERMINAL", code)
	}
}

func TestClosedManagerResponse(t *testing.T) {
	ts, mgr := newServer(t, &scriptedRunner{}, fakeAuth{principal: run.Principal{TenantID: "acme"}})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := mgr.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"q"}`)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, body = %s", status, body)
	}
	if code := errorCode(t, body); code != "SHUTTING_DOWN" {
		t.Fatalf("code = %q, want SHUTTING_DOWN", code)
	}
}

func TestEventsUnknownRun(t *testing.T) {
	ts, _ := newServer(t, &scriptedRunner{}, fakeAuth{principal: run.Principal{TenantID: "acme"}})
	status, body := do(t, ts, http.MethodGet, "/v1/runs/missing/events", "")
	if status != http.StatusNotFound {
		t.Fatalf("events for unknown run = %d, body = %s", status, body)
	}
	if code := errorCode(t, body); code != "RUN_NOT_FOUND" {
		t.Fatalf("code = %q, want RUN_NOT_FOUND", code)
	}
}

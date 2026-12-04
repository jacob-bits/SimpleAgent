package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"simpleagent/internal/agent"
	"simpleagent/internal/api"
	"simpleagent/internal/llm"
	"simpleagent/internal/run"
	"simpleagent/internal/runmgr"
)

type fakeAuth struct {
	principal run.Principal
	err       error
	mode      string
}

func (a fakeAuth) Authenticate(*http.Request) (run.Principal, error) {
	return a.principal, a.err
}

func (a fakeAuth) Mode() string { return a.mode }

type scriptedRunner struct {
	mu      sync.Mutex
	block   chan struct{}
	started chan struct{}
	events  []agent.Event
	result  agent.Result
	err     error
}

func (r *scriptedRunner) RunWith(ctx context.Context, rc agent.RunContext, _ string) (agent.Result, error) {
	r.mu.Lock()
	block := r.block
	started := r.started
	events := append([]agent.Event(nil), r.events...)
	result, err := r.result, r.err
	r.mu.Unlock()

	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if rc.Events != nil {
		for _, ev := range events {
			rc.Events(ev)
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return agent.Result{}, ctx.Err()
		}
	}
	if err != nil {
		return agent.Result{}, err
	}
	return result, nil
}

func newServer(t *testing.T, runner runmgr.Runner, auth api.Authenticator) (*httptest.Server, *runmgr.Manager) {
	t.Helper()
	return newServerWith(t, runmgr.Config{
		MaxConcurrent: 2,
		QueueSize:     4,
		RunTimeout:    5 * time.Second,
		EventBuffer:   8,
		SubBuffer:     4,
		Tenants:       map[string]runmgr.TenantPolicy{"acme": {AllowedRoots: []string{"/srv/acme"}}},
	}, runner, auth)
}

func do(t *testing.T, ts *httptest.Server, method, path, body string) (int, []byte) {
	t.Helper()
	status, _, data := doHeaders(t, ts, method, path, body)
	return status, data
}

func decodeRun(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode run: %v (%s)", err, data)
	}
	return out
}

func waitStatus(t *testing.T, ts *httptest.Server, id, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, body := do(t, ts, http.MethodGet, "/v1/runs/"+id, "")
		got := decodeRun(t, body)
		if got["status"] == want {
			return got
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("run %s never reached %q", id, want)
	return nil
}

func TestCreateAndGetRun(t *testing.T) {
	runner := &scriptedRunner{result: agent.Result{
		Answer: "Orion",
		Steps:  2,
		Reason: agent.StopFinalAnswer,
		Usage:  llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}}
	ts, _ := newServer(t, runner, fakeAuth{principal: run.Principal{TenantID: "acme"}, mode: "key"})

	status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"question"}`)
	if status != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", status, body)
	}
	id, _ := decodeRun(t, body)["id"].(string)
	if id == "" {
		t.Fatalf("id missing: %s", body)
	}

	run := waitStatus(t, ts, id, "succeeded")
	if run["answer"] != "Orion" || run["input"] != "question" {
		t.Fatalf("run = %+v", run)
	}
	usage, ok := run["usage"].(map[string]any)
	if !ok {
		t.Fatalf("usage missing: %+v", run)
	}
	if usage["prompt_tokens"] != float64(10) || usage["completion_tokens"] != float64(5) || usage["total_tokens"] != float64(15) {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestCreateValidation(t *testing.T) {
	ts, _ := newServer(t, &scriptedRunner{}, fakeAuth{principal: run.Principal{TenantID: "acme"}})

	bigBody := `{"input":"` + strings.Repeat("x", 6*(64<<10)+8<<10) + `"}`
	tests := []struct {
		name string
		body string
		want int
		code string
	}{
		{"empty input", `{"input":"   "}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"unknown field", `{"input":"x","tenant":"other"}`, http.StatusBadRequest, "INVALID_REQUEST"},
		{"invalid json", "{", http.StatusBadRequest, "INVALID_REQUEST"},
		{"input too large", `{"input":"` + strings.Repeat("x", 64<<10+1) + `"}`, http.StatusRequestEntityTooLarge, "INPUT_TOO_LARGE"},
		{"body too large", bigBody, http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, body := do(t, ts, http.MethodPost, "/v1/runs", tt.body)
			if status != tt.want {
				t.Fatalf("status = %d, want %d (%s)", status, tt.want, body)
			}
			var envelope struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(body, &envelope); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if envelope.Error.Code != tt.code {
				t.Fatalf("code = %q, want %q", envelope.Error.Code, tt.code)
			}
		})
	}
}

func TestAuthRequired(t *testing.T) {
	ts, _ := newServer(t, &scriptedRunner{}, fakeAuth{err: errors.New("no key")})
	status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"x"}`)
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, body = %s", status, body)
	}
}

func TestHealthAndReady(t *testing.T) {
	ts, mgr := newServer(t, &scriptedRunner{}, fakeAuth{principal: run.Principal{TenantID: "acme"}, mode: "dev-local"})

	status, body := do(t, ts, http.MethodGet, "/healthz", "")
	if status != http.StatusOK || !bytes.Contains(body, []byte(`"mode":"dev-local"`)) {
		t.Fatalf("healthz = %d %s", status, body)
	}
	status, body = do(t, ts, http.MethodGet, "/readyz", "")
	if status != http.StatusOK || !bytes.Contains(body, []byte("ready")) {
		t.Fatalf("readyz = %d %s", status, body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := mgr.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	status, body = do(t, ts, http.MethodGet, "/readyz", "")
	if status != http.StatusServiceUnavailable || !bytes.Contains(body, []byte("draining")) {
		t.Fatalf("readyz after close = %d %s", status, body)
	}
}

func TestRequestIDHeader(t *testing.T) {
	ts, _ := newServer(t, &scriptedRunner{}, fakeAuth{principal: run.Principal{TenantID: "acme"}})

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/healthz", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.Header.Get("X-Request-ID") == "" {
		t.Fatal("X-Request-ID missing")
	}

	req, err = http.NewRequest(http.MethodGet, ts.URL+"/healthz", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-Request-ID", "req-fixed")
	resp2, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if got := resp2.Header.Get("X-Request-ID"); got != "req-fixed" {
		t.Fatalf("X-Request-ID = %q, want echoed id", got)
	}
}

func TestCancelRun(t *testing.T) {
	block := make(chan struct{})
	runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
	ts, _ := newServer(t, runner, fakeAuth{principal: run.Principal{TenantID: "acme"}})

	_, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"q"}`)
	id := decodeRun(t, body)["id"].(string)
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not start")
	}

	status, body := do(t, ts, http.MethodPost, "/v1/runs/"+id+"/cancel", "")
	if status != http.StatusAccepted {
		t.Fatalf("cancel status = %d, body = %s", status, body)
	}
	waitStatus(t, ts, id, "canceled")
	close(block)
}

func TestEventsSSE(t *testing.T) {
	runner := &scriptedRunner{
		result: agent.Result{Answer: "ok", Reason: agent.StopFinalAnswer},
		events: []agent.Event{
			{Kind: agent.EventStep, Step: 1},
			{Kind: agent.EventStop, Step: 2, StopReason: agent.StopFinalAnswer},
		},
	}
	ts, _ := newServer(t, runner, fakeAuth{principal: run.Principal{TenantID: "acme"}})

	_, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"q"}`)
	id := decodeRun(t, body)["id"].(string)
	waitStatus(t, ts, id, "succeeded")

	status, stream := do(t, ts, http.MethodGet, "/v1/runs/"+id+"/events", "")
	if status != http.StatusOK {
		t.Fatalf("events status = %d", status)
	}
	text := string(stream)
	for _, want := range []string{"id: 1\nevent: step\ndata: ", "id: 2\nevent: stop\ndata: "} {
		if !strings.Contains(text, want) {
			t.Fatalf("stream missing %q:\n%s", want, text)
		}
	}
}

func TestListRuns(t *testing.T) {
	runner := &scriptedRunner{result: agent.Result{Answer: "ok", Reason: agent.StopFinalAnswer}}
	ts, _ := newServer(t, runner, fakeAuth{principal: run.Principal{TenantID: "acme"}})

	for i := 0; i < 2; i++ {
		status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"q"}`)
		if status != http.StatusAccepted {
			t.Fatalf("create status = %d", status)
		}
		id := decodeRun(t, body)["id"].(string)
		waitStatus(t, ts, id, "succeeded")
	}

	status, body := do(t, ts, http.MethodGet, "/v1/runs?limit=10", "")
	if status != http.StatusOK {
		t.Fatalf("list status = %d", status)
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(list.Items))
	}
}

func TestIdempotentCreate(t *testing.T) {
	block := make(chan struct{})
	runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
	ts, _ := newServer(t, runner, fakeAuth{principal: run.Principal{TenantID: "acme"}})
	defer close(block)

	post := func(body string) (int, http.Header, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/runs", strings.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "key-1")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("do: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return resp.StatusCode, resp.Header, data
	}

	status, _, firstBody := post(`{"input":"q"}`)
	if status != http.StatusAccepted {
		t.Fatalf("first create = %d, body = %s", status, firstBody)
	}
	status, header, secondBody := post(`{"input":"q"}`)
	if status != http.StatusAccepted {
		t.Fatalf("replayed create = %d, body = %s", status, secondBody)
	}
	if header.Get("Idempotent-Replayed") != "true" {
		t.Fatal("replayed create is missing Idempotent-Replayed")
	}
	var first, second struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(firstBody, &first); err != nil {
		t.Fatalf("decode first: %v", err)
	}
	if err := json.Unmarshal(secondBody, &second); err != nil {
		t.Fatalf("decode second: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("ids differ: %q vs %q", first.ID, second.ID)
	}
	badReq, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/runs", strings.NewReader(`{"input":"q"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	badReq.Header.Set("Idempotency-Key", strings.Repeat("k", 129))
	badResp, err := ts.Client().Do(badReq)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("long key = %d, want 400", badResp.StatusCode)
	}

	if status, _, body := post(`{"input":"different"}`); status != http.StatusUnprocessableEntity {
		t.Fatalf("conflicting create = %d, body = %s", status, body)
	}
}

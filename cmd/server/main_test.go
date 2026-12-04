package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"simpleagent/internal/config"
	"simpleagent/internal/obs"
)

// mockLLM replays canned assistant messages through an OpenAI-compatible
// /chat/completions endpoint.
type mockLLM struct {
	server    *httptest.Server
	mu        sync.Mutex
	calls     int
	responses []string
}

func newMockLLM(t *testing.T, responses ...string) *mockLLM {
	t.Helper()
	m := &mockLLM{responses: responses}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		m.mu.Lock()
		index := m.calls
		m.calls++
		m.mu.Unlock()

		if index >= len(m.responses) {
			http.Error(w, "no scripted response", http.StatusInternalServerError)
			return
		}
		content, err := json.Marshal(m.responses[index])
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, "{\"id\":\"mock\",\"model\":\"mock\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":%s},\"finish_reason\":\"stop\"}]}", content)
	}))
	t.Cleanup(m.server.Close)
	return m
}

// logSink collects the server's JSON log lines so tests can learn the resolved
// listen address and assert on startup warnings. A full channel drops lines
// instead of blocking the server.
type logSink struct {
	lines chan map[string]any

	mu  sync.Mutex
	raw bytes.Buffer
}

func newLogSink() *logSink {
	return &logSink{lines: make(chan map[string]any, 64)}
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	s.raw.Write(p)
	s.mu.Unlock()

	for _, line := range bytes.Split(bytes.TrimSpace(p), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			continue
		}
		select {
		case s.lines <- record:
		default:
		}
	}
	return len(p), nil
}

func (s *logSink) await(t *testing.T, msg string) map[string]any {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case record := <-s.lines:
			if record["msg"] == msg {
				return record
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for log line %q; logs:\n%s", msg, s.dump())
			return nil
		}
	}
}

// dump returns everything written to the sink so far.
func (s *logSink) dump() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.raw.String()
}

// startServer runs the server in the background and returns its base URL.
func startServer(t *testing.T, configPath string) (string, map[string]any, *logSink) {
	t.Helper()
	logs := newLogSink()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"-config", configPath, "-addr", freeAddr(t)}, io.Discard, logs) }()
	t.Cleanup(func() {
		cancel()
		select {
		case code := <-done:
			if code != exitOK {
				t.Errorf("run() = %d, want %d; logs:\n%s", code, exitOK, logs.dump())
			}
		case <-time.After(10 * time.Second):
			t.Error("server did not shut down")
		}
	})

	start := logs.await(t, "server.start")
	addr, ok := start["addr"].(string)
	if !ok || addr == "" {
		t.Fatalf("server.start log has no addr: %+v", start)
	}
	return "http://" + addr, start, logs
}

func writeConfig(t *testing.T, llmURL, root, addr string, tenants map[string][]string) string {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, `llm:
  base_url: %q
  model: mock
  timeout_seconds: 10
agent:
  timeout_seconds: 30
tools:
  allowed_root: %q
server:
  addr: %q
  max_concurrent_runs: 2
  queue_size: 8
  run_timeout_seconds: 20
  shutdown_seconds: 5
  api_keys_env: SIMPLEAGENT_API_KEYS
`, llmURL, root, addr)
	if len(tenants) > 0 {
		b.WriteString("  tenants:\n")
		for name, roots := range tenants {
			fmt.Fprintf(&b, "    %s:\n      allowed_roots:\n", name)
			for _, r := range roots {
				fmt.Fprintf(&b, "        - %q\n", r)
			}
		}
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("WriteFile config: %v", err)
	}
	return path
}

// doJSON performs one API call and decodes the JSON response body into out.
func doJSON(t *testing.T, client *http.Client, method, url, bearer, body string, out any) int {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, url, reader)
	if err != nil {
		t.Fatalf("NewRequest %s %s: %v", method, url, err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("%s %s: decode response: %v", method, url, err)
		}
	}
	return resp.StatusCode
}

type runResponse struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Input      string `json:"input"`
	Answer     string `json:"answer"`
	StopReason string `json:"stop_reason"`
	Steps      int    `json:"steps"`
}

type errorResponse struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type sseEvent struct {
	Seq  int64
	Type string
	Data string
}

// streamRun opens the SSE endpoint and reads until the run's stop event.
func streamRun(t *testing.T, base, runID string) []sseEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/runs/"+runID+"/events", nil)
	if err != nil {
		t.Fatalf("NewRequest events: %v", err)
	}
	// No client timeout: the stream is expected to outlive a single request.
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("open event stream: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	events := readSSE(t, resp.Body)
	// Read to EOF: a real SSE client consumes the stream until the server
	// closes it, which happens as soon as the run reaches a terminal state.
	_, _ = io.Copy(io.Discard, resp.Body)
	return events
}

func readSSE(t *testing.T, body io.Reader) []sseEvent {
	t.Helper()
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)

	var events []sseEvent
	var current sseEvent
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "id: "):
			seq, err := strconv.ParseInt(strings.TrimPrefix(line, "id: "), 10, 64)
			if err != nil {
				t.Fatalf("parse event id %q: %v", line, err)
			}
			current.Seq = seq
		case strings.HasPrefix(line, "event: "):
			current.Type = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			current.Data = strings.TrimPrefix(line, "data: ")
		case line == "":
			if current.Type == "" {
				continue
			}
			events = append(events, current)
			if current.Type == "stop" {
				return events
			}
			current = sseEvent{}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read event stream: %v", err)
	}
	t.Fatalf("event stream ended without a stop event: %+v", events)
	return nil
}

func TestRunDevLocalEndToEnd(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("项目代号是 Orion。"), 0o600); err != nil {
		t.Fatalf("WriteFile notes.txt: %v", err)
	}
	llm := newMockLLM(t,
		"{\"thought\":\"read\",\"action\":\"read_file\",\"action_input\":{\"path\":\"notes.txt\"}}",
		"{\"thought\":\"done\",\"final_answer\":\"Orion\"}",
	)
	// The config points at port 1 (valid but unusable); -addr overrides it so
	// the test also covers the flag layer.
	configPath := writeConfig(t, llm.server.URL, root, "127.0.0.1:1", nil)
	t.Setenv("SIMPLEAGENT_API_KEYS", "")

	base, _, logs := startServer(t, configPath)

	if record := logs.await(t, "unauthenticated dev mode"); record["tenant"] != localTenantID {
		t.Errorf("dev-mode warning tenant = %v, want %q", record["tenant"], localTenantID)
	}

	var health struct {
		Status string `json:"status"`
		Mode   string `json:"mode"`
	}
	if code := doJSON(t, http.DefaultClient, http.MethodGet, base+"/healthz", "", "", &health); code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", code)
	}
	if health.Mode != "dev-local" {
		t.Errorf("/healthz mode = %q, want dev-local", health.Mode)
	}

	var created runResponse
	code := doJSON(t, http.DefaultClient, http.MethodPost, base+"/v1/runs", "",
		"{\"input\":\"根据 notes.txt，项目代号是什么？\"}", &created)
	if code != http.StatusAccepted {
		t.Fatalf("POST /v1/runs = %d, want 202", code)
	}
	if created.ID == "" {
		t.Fatal("POST /v1/runs returned an empty run id")
	}

	events := streamRun(t, base, created.ID)
	if len(events) == 0 {
		t.Fatal("no events received")
	}
	if last := events[len(events)-1]; last.Type != "stop" {
		t.Fatalf("last event = %q, want stop", last.Type)
	}
	if events[0].Seq != 1 {
		t.Errorf("first event seq = %d, want 1", events[0].Seq)
	}
	for i := 1; i < len(events); i++ {
		if events[i].Seq != events[i-1].Seq+1 {
			t.Errorf("event seq gap: %d then %d", events[i-1].Seq, events[i].Seq)
		}
	}
	var sawTool bool
	for _, event := range events {
		if event.Type == "tool" && strings.Contains(event.Data, "Orion") {
			sawTool = true
		}
	}
	if !sawTool {
		t.Errorf("no tool event carrying the file content: %+v", events)
	}

	var final runResponse
	if code := doJSON(t, http.DefaultClient, http.MethodGet, base+"/v1/runs/"+created.ID, "", "", &final); code != http.StatusOK {
		t.Fatalf("GET run = %d, want 200", code)
	}
	if final.Status != "succeeded" {
		t.Fatalf("run status = %q, want succeeded (error: %+v)", final.Status, final)
	}
	if final.Answer != "Orion" {
		t.Errorf("answer = %q, want Orion", final.Answer)
	}
	if final.StopReason != "final_answer" {
		t.Errorf("stop_reason = %q, want final_answer", final.StopReason)
	}
}

func TestRunKeyModeTenantIsolation(t *testing.T) {
	root := t.TempDir()
	llm := newMockLLM(t, "{\"thought\":\"done\",\"final_answer\":\"ok\"}")
	configPath := writeConfig(t, llm.server.URL, root, "127.0.0.1:1", map[string][]string{
		"acme": {root},
		"beta": {root},
	})
	t.Setenv("SIMPLEAGENT_API_KEYS", "acme:acme-secret,beta:beta-secret")

	base, start, _ := startServer(t, configPath)
	if start["mode"] != "key" {
		t.Fatalf("mode = %v, want key", start["mode"])
	}

	create := "{\"input\":\"hello\"}"
	var unauthenticated errorResponse
	if code := doJSON(t, http.DefaultClient, http.MethodPost, base+"/v1/runs", "", create, &unauthenticated); code != http.StatusUnauthorized {
		t.Fatalf("POST without a key = %d, want 401", code)
	}
	if unauthenticated.Error.Code != "UNAUTHENTICATED" {
		t.Errorf("error code = %q, want UNAUTHENTICATED", unauthenticated.Error.Code)
	}

	var wrongKey errorResponse
	if code := doJSON(t, http.DefaultClient, http.MethodPost, base+"/v1/runs", "nope", create, &wrongKey); code != http.StatusUnauthorized {
		t.Fatalf("POST with a bad key = %d, want 401", code)
	}

	var withTenantField errorResponse
	if code := doJSON(t, http.DefaultClient, http.MethodPost, base+"/v1/runs", "acme-secret",
		"{\"input\":\"hello\",\"tenant\":\"acme\"}", &withTenantField); code != http.StatusBadRequest {
		t.Fatalf("POST with a client-supplied tenant = %d, want 400", code)
	}

	var created runResponse
	if code := doJSON(t, http.DefaultClient, http.MethodPost, base+"/v1/runs", "acme-secret", create, &created); code != http.StatusAccepted {
		t.Fatalf("POST as acme = %d, want 202", code)
	}

	var crossTenant errorResponse
	if code := doJSON(t, http.DefaultClient, http.MethodGet, base+"/v1/runs/"+created.ID, "beta-secret", "", &crossTenant); code != http.StatusNotFound {
		t.Fatalf("GET as beta = %d, want 404", code)
	}
	if crossTenant.Error.Code != "RUN_NOT_FOUND" {
		t.Errorf("error code = %q, want RUN_NOT_FOUND", crossTenant.Error.Code)
	}

	var own runResponse
	if code := doJSON(t, http.DefaultClient, http.MethodGet, base+"/v1/runs/"+created.ID, "acme-secret", "", &own); code != http.StatusOK {
		t.Fatalf("GET as acme = %d, want 200", code)
	}
	if own.ID != created.ID {
		t.Errorf("run id = %q, want %q", own.ID, created.ID)
	}
}

func TestRunStartupFailures(t *testing.T) {
	root := t.TempDir()
	tests := []struct {
		name    string
		config  bool
		tenants map[string][]string
		env     string
		extra   []string
		code    int
		output  string
	}{
		{name: "help", extra: []string{"-h"}, code: exitOK, output: "Usage: server"},
		{name: "unknown flag", extra: []string{"-nope"}, code: exitUse, output: "flag provided but not defined"},
		{name: "missing config file", extra: []string{"-config", "does-not-exist.yaml"}, code: exitUse, output: "does-not-exist.yaml"},
		{name: "invalid addr override", config: true, extra: []string{"-addr", "nope"}, code: exitUse, output: "server.addr must be host:port"},
		{name: "keys without tenants", config: true, env: "acme:secret", code: exitUse, output: "tenants must be configured"},
		{name: "key for unknown tenant", config: true, tenants: map[string][]string{"acme": {root}}, env: "ghost:secret", code: exitUse, output: "unknown tenant"},
		{name: "reserved local tenant", config: true, tenants: map[string][]string{"local": {root}}, code: exitUse, output: "reserved"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := tc.extra
			if tc.config {
				path := writeConfig(t, "http://127.0.0.1:1/v1", root, "127.0.0.1:1", tc.tenants)
				args = append([]string{"-config", path}, tc.extra...)
			}
			t.Setenv("SIMPLEAGENT_API_KEYS", tc.env)

			// The timeout only matters if a case unexpectedly starts serving.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var stdout, stderr bytes.Buffer
			code := run(ctx, args, &stdout, &stderr)
			if code != tc.code {
				t.Fatalf("run() = %d, want %d; stdout=%q stderr=%q", code, tc.code, stdout.String(), stderr.String())
			}
			combined := stdout.String() + stderr.String()
			if !strings.Contains(combined, tc.output) {
				t.Fatalf("output = %q, want it to contain %q", combined, tc.output)
			}
		})
	}
}

func TestTenantPolicies(t *testing.T) {
	cfg := &config.Config{
		Tools: config.ToolsConfig{AllowedRoot: "/data"},
		Server: config.ServerConfig{Tenants: map[string]config.TenantConfig{
			"acme": {AllowedRoots: []string{"/data/shared", "/data/acme"}},
			"beta": {AllowedRoots: []string{"/data/shared"}},
		}},
	}

	policies, roots := tenantPolicies(cfg, false)
	if len(policies) != 2 {
		t.Fatalf("len(policies) = %d, want 2", len(policies))
	}
	if len(policies["acme"].AllowedRoots) != 2 {
		t.Errorf("acme roots = %v, want 2 entries", policies["acme"].AllowedRoots)
	}
	wantRoots := []string{"/data/acme", "/data/shared"}
	if strings.Join(roots, ",") != strings.Join(wantRoots, ",") {
		t.Errorf("roots = %v, want %v (deduplicated and sorted)", roots, wantRoots)
	}
	// The policy must not alias the config slice.
	policies["beta"].AllowedRoots[0] = "/mutated"
	if cfg.Server.Tenants["beta"].AllowedRoots[0] != "/data/shared" {
		t.Error("tenant policies alias the config slice")
	}

	policies, roots = tenantPolicies(cfg, true)
	if len(policies) != 1 {
		t.Fatalf("dev-local policies = %v, want only the reserved tenant", policies)
	}
	local, ok := policies[localTenantID]
	if !ok {
		t.Fatalf("dev-local policies = %v, want key %q", policies, localTenantID)
	}
	if len(local.AllowedRoots) != 1 || local.AllowedRoots[0] != "/data" {
		t.Errorf("dev-local roots = %v, want [/data]", local.AllowedRoots)
	}
	if len(roots) != 1 || roots[0] != "/data" {
		t.Errorf("dev-local startup roots = %v, want [/data]", roots)
	}
}

// freeAddr reserves a loopback port and releases it, so the server can bind a
// concrete address: config validation rejects port 0.
func freeAddr(t *testing.T) string {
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

func TestRunVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-version"}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("run() = %d, want %d (stderr: %s)", code, exitOK, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "server ") || !strings.Contains(stdout.String(), "commit") {
		t.Fatalf("stdout = %q, want the build version line", stdout.String())
	}
}

func TestOpenStoreDefaultsToMemory(t *testing.T) {
	cfg := config.Default()
	st, err := openStore(context.Background(), cfg, obs.New(slog.LevelError, io.Discard))
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	defer func() { _ = st.Close(context.Background()) }()
	if err := st.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestOpenStoreRejectsMissingDSN(t *testing.T) {
	cfg := config.Default()
	cfg.Store.Driver = "postgres"
	cfg.Store.Postgres.DSNEnv = "SIMPLEAGENT_TEST_DSN"
	t.Setenv("SIMPLEAGENT_TEST_DSN", "")

	if _, err := openStore(context.Background(), cfg, obs.New(slog.LevelError, io.Discard)); err == nil {
		t.Fatal("openStore() error = nil, want a missing-dsn error")
	}
}

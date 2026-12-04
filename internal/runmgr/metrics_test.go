package runmgr_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"simpleagent/internal/agent"
	"simpleagent/internal/llm"
	"simpleagent/internal/metrics"
	"simpleagent/internal/run"
	"simpleagent/internal/runmgr"
	"simpleagent/internal/store"
	"simpleagent/internal/store/memory"
)

// scrapeMetrics reads the exposition text a Prometheus server would see.
func scrapeMetrics(t *testing.T, m *metrics.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}

func TestRunMetrics(t *testing.T) {
	mtr := metrics.New()
	cfg := testConfig()
	cfg.Metrics = mtr
	runner := &scriptedRunner{result: agent.Result{
		Answer: "ok",
		Reason: agent.StopFinalAnswer,
		Steps:  2,
		Usage:  llm.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10},
	}}
	m := newManager(t, cfg, runner)

	rec := startRun(t, m, "question")
	waitState(t, m, "acme", rec.ID, run.StateSucceeded)

	body := scrapeMetrics(t, mtr)
	for _, want := range []string{
		`simpleagent_runs_total{status="succeeded"} 1`,
		`simpleagent_llm_tokens_total{kind="prompt"} 7`,
		`simpleagent_llm_tokens_total{kind="completion"} 3`,
		`simpleagent_run_steps_count 1`,
		`simpleagent_inflight_runs 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics are missing %q:\n%s", want, body)
		}
	}
}

func TestAdmissionRejectedMetrics(t *testing.T) {
	mtr := metrics.New()
	cfg := testConfig()
	cfg.Metrics = mtr
	cfg.MaxConcurrent = 1
	cfg.QueueSize = 0
	m := newManager(t, cfg, &scriptedRunner{})

	_, err := m.Start(context.Background(), runmgr.Request{TenantID: "acme", Question: "q"})
	if !errors.Is(err, runmgr.ErrQueueFull) {
		t.Fatalf("Start() error = %v, want ErrQueueFull", err)
	}
	_, err = m.Start(context.Background(), runmgr.Request{TenantID: "acme", Question: "  "})
	if !errors.Is(err, runmgr.ErrEmptyQuestion) {
		t.Fatalf("Start() error = %v, want ErrEmptyQuestion", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := m.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, err = m.Start(context.Background(), runmgr.Request{TenantID: "acme", Question: "q"})
	if !errors.Is(err, runmgr.ErrClosed) {
		t.Fatalf("Start() after Close = %v, want ErrClosed", err)
	}

	body := scrapeMetrics(t, mtr)
	for _, want := range []string{
		`simpleagent_admission_rejected_total{reason="queue_full"} 1`,
		`simpleagent_admission_rejected_total{reason="empty_question"} 1`,
		`simpleagent_admission_rejected_total{reason="closed"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics are missing %q:\n%s", want, body)
		}
	}
}

// failingPingStore keeps every operation but the readiness probe.
type failingPingStore struct{ store.Store }

func (failingPingStore) Ping(context.Context) error { return errors.New("db down") }

func TestQueueGaugesFollowTheStore(t *testing.T) {
	mtr := metrics.New()
	block := make(chan struct{})
	runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
	cfg := testConfig()
	cfg.MaxConcurrent = 1
	cfg.Metrics = mtr
	cfg.PollInterval = 5 * time.Millisecond
	m := newManager(t, cfg, runner)

	startRun(t, m, "first")
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first run did not start")
	}
	startRun(t, m, "second")

	deadline := time.Now().Add(2 * time.Second)
	for {
		body := scrapeMetrics(t, mtr)
		if strings.Contains(body, "simpleagent_queue_depth 1") {
			if !strings.Contains(body, "simpleagent_queue_oldest_seconds") {
				t.Fatalf("queue age was never exported:\n%s", body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue depth never reached 1:\n%s", body)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(block)
}

func TestStoreErrorsAreCounted(t *testing.T) {
	mtr := metrics.New()
	cfg := testConfig()
	cfg.Metrics = mtr
	m := newManagerWithStore(t, cfg, &scriptedRunner{}, failingPingStore{Store: memory.New()})

	if err := m.Ready(context.Background()); err == nil {
		t.Fatal("Ready() = nil, want the store error")
	}
	body := scrapeMetrics(t, mtr)
	if !strings.Contains(body, `simpleagent_store_errors_total{op="ping"} 1`) {
		t.Fatalf("store error was not counted:\n%s", body)
	}
}

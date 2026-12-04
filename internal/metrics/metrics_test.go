package metrics_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"simpleagent/internal/metrics"
)

// scrape reads the exposition text, which is what a Prometheus server sees.
func scrape(t *testing.T, m *metrics.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("scrape status = %d", rec.Code)
	}
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}

func TestExposition(t *testing.T) {
	m := metrics.New()
	m.RunFinished("succeeded", 2*time.Second, 3)
	m.RunsInterrupted(2)
	m.Tokens(10, 5)
	m.QueueDepth(4)
	m.QueueOldest(30 * time.Second)
	m.Inflight(1)
	m.Inflight(-1)
	m.AdmissionRejected("queue_full")
	m.HTTPRequest("/v1/runs", http.StatusAccepted, 10*time.Millisecond)
	m.StoreError("claim")

	body := scrape(t, m)
	for _, want := range []string{
		`simpleagent_runs_total{status="succeeded"} 1`,
		`simpleagent_runs_total{status="interrupted"} 2`,
		`simpleagent_llm_tokens_total{kind="prompt"} 10`,
		`simpleagent_llm_tokens_total{kind="completion"} 5`,
		`simpleagent_queue_depth 4`,
		`simpleagent_queue_oldest_seconds 30`,
		`simpleagent_inflight_runs 0`,
		`simpleagent_admission_rejected_total{reason="queue_full"} 1`,
		`simpleagent_http_requests_total{route="/v1/runs",status="202"} 1`,
		`simpleagent_http_request_duration_seconds_count{route="/v1/runs"} 1`,
		`simpleagent_store_errors_total{op="claim"} 1`,
		`simpleagent_run_duration_seconds_count 1`,
		`simpleagent_run_steps_count 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("exposition is missing %q:\n%s", want, body)
		}
	}
}

func TestNilRecorderIsQuiet(t *testing.T) {
	var m *metrics.Metrics
	// Every method must tolerate the disabled case without a branch at the
	// call site.
	m.RunFinished("succeeded", time.Second, 1)
	m.RunsInterrupted(1)
	m.RunsInterrupted(0)
	m.Tokens(0, 0)
	m.Tokens(1, 1)
	m.QueueDepth(1)
	m.QueueOldest(0)
	m.Inflight(1)
	m.AdmissionRejected("closed")
	m.HTTPRequest("/v1/runs", 200, time.Millisecond)
	m.StoreError("ping")
}

func TestRegistryIsPerInstance(t *testing.T) {
	first, second := metrics.New(), metrics.New()
	first.RunFinished("failed", time.Second, 1)
	if strings.Contains(scrape(t, second), "simpleagent_runs_total") {
		t.Fatal("a fresh registry exported another instance's counters")
	}
}

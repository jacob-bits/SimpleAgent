package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"simpleagent/internal/run"
	"simpleagent/internal/store"
	"simpleagent/internal/store/memory"
)

func TestGetSweptRunReturnsGone(t *testing.T) {
	st := memory.New()
	ts := newInstrumentedServer(t, st, nil)
	ctx := context.Background()

	base := time.Now().Add(-48 * time.Hour)
	if _, _, err := st.CreateRun(ctx, store.NewRun{
		ID: "old", TenantID: "acme", Question: "q",
		CreatedAt: base, Deadline: base.Add(time.Minute),
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, ok, err := st.Claim(ctx, "seeder"); err != nil || !ok {
		t.Fatalf("Claim: %v, %v", ok, err)
	}
	if err := st.FinishRun(ctx, "old", store.Outcome{State: run.StateSucceeded, Answer: "a", FinishedAt: base.Add(time.Hour)}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if swept, err := st.Sweep(ctx, time.Now()); err != nil || swept != 1 {
		t.Fatalf("Sweep = %d, %v; want 1", swept, err)
	}

	status, body := do(t, ts, http.MethodGet, "/v1/runs/old", "")
	if status != http.StatusGone || !strings.Contains(string(body), "RUN_EXPIRED") {
		t.Fatalf("GET swept run = %d %s, want 410 RUN_EXPIRED", status, body)
	}
}

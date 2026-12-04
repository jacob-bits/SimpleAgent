package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"simpleagent/internal/store"
	"simpleagent/internal/store/memory"
)

type recorder struct{ ops []string }

func (r *recorder) StoreError(op string) { r.ops = append(r.ops, op) }

func TestObserveReportsFailedOperations(t *testing.T) {
	ctx := context.Background()
	rec := &recorder{}
	st := store.Observe(memory.New(), rec)

	if _, err := st.GetRun(ctx, "acme", "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetRun(missing) = %v, want ErrNotFound", err)
	}
	if len(rec.ops) != 1 || rec.ops[0] != "get_run" {
		t.Fatalf("reported %v, want one get_run", rec.ops)
	}

	created, replayed, err := st.CreateRun(ctx, store.NewRun{ID: "run-1", TenantID: "acme", Question: "q"})
	if err != nil || replayed || created.ID != "run-1" {
		t.Fatalf("CreateRun = %+v, %v, %v", created, replayed, err)
	}
	if err := st.FinishRun(ctx, "run-1", store.Outcome{}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("FinishRun(non-terminal) = %v, want ErrConflict", err)
	}
	if len(rec.ops) != 2 || rec.ops[1] != "finish_run" {
		t.Fatalf("reported %v, want get_run then finish_run", rec.ops)
	}

	if err := st.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if len(rec.ops) != 2 {
		t.Fatalf("a successful call was reported: %v", rec.ops)
	}
}

// TestObserveForwardsEveryMethod walks the whole interface through the
// wrapper: a method added without a forwarder would compile and then silently
// skip observation, so the wrapper has to be exercised end to end.
func TestObserveForwardsEveryMethod(t *testing.T) {
	ctx := context.Background()
	st := store.Observe(memory.New(), &recorder{})

	if _, _, err := st.CreateRun(ctx, store.NewRun{ID: "run-1", TenantID: "acme", Question: "q"}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := st.GetRun(ctx, "acme", "run-1"); err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if _, _, err := st.ListRuns(ctx, "acme", store.ListQuery{}); err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if err := st.StartRun(ctx, "run-1", time.Now()); err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	_ = st.Heartbeat(ctx, "run-1", "worker-1")
	if _, err := st.AppendEvent(ctx, "run-1", store.Event{Kind: "step"}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	if _, err := st.Events(ctx, "acme", "run-1", 0); err != nil {
		t.Fatalf("Events: %v", err)
	}
	if _, err := st.CountQueued(ctx); err != nil {
		t.Fatalf("CountQueued: %v", err)
	}
	if _, _, err := st.OldestQueued(ctx); err != nil {
		t.Fatalf("OldestQueued: %v", err)
	}
	if _, err := st.CancelQueued(ctx, "acme", "run-1"); err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	if err := st.FinishRun(ctx, "run-1", store.Outcome{State: "canceled", FinishedAt: time.Now()}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if _, err := st.Ledger(ctx, "acme", "run-1"); err != nil {
		t.Fatalf("Ledger: %v", err)
	}
	if _, err := st.Reap(ctx, time.Minute); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if err := st.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if err := st.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestObserveWithNothingToReport(t *testing.T) {
	st := memory.New()
	if got := store.Observe(st, nil); got != st {
		t.Fatal("Observe with a nil reporter must return the store unchanged")
	}
	if got := store.Observe(nil, &recorder{}); got != nil {
		t.Fatal("Observe with a nil store must return nil")
	}
}

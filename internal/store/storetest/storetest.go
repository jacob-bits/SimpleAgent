// Package storetest holds the behaviour every store.Store implementation must
// satisfy. Implementations run it from their own tests, so memory and Postgres
// cannot drift apart.
package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"simpleagent/internal/run"
	"simpleagent/internal/store"
)

// Factory returns a fresh, empty store for one subtest.
type Factory func(t *testing.T) store.Store

// Run checks the whole contract against the factory.
func Run(t *testing.T, newStore Factory) {
	t.Helper()
	ctx := context.Background()

	t.Run("create and get", func(t *testing.T) {
		st := newStore(t)
		created := mustCreate(t, st, "run-1", "acme")
		if created.State != run.StateQueued {
			t.Fatalf("state = %q, want queued", created.State)
		}
		got, err := st.GetRun(ctx, "acme", "run-1")
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if got.ID != "run-1" || got.TenantID != "acme" || got.Question != "q" {
			t.Fatalf("run = %+v", got)
		}
		if !got.StartedAt.IsZero() || !got.FinishedAt.IsZero() {
			t.Fatalf("times should be zero before transitions: %+v", got)
		}
	})

	t.Run("get is tenant scoped", func(t *testing.T) {
		st := newStore(t)
		mustCreate(t, st, "run-1", "acme")
		if _, err := st.GetRun(ctx, "beta", "run-1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("child tenant GetRun = %v, want ErrNotFound", err)
		}
		if _, err := st.GetRun(ctx, "acme", "missing"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("missing GetRun = %v, want ErrNotFound", err)
		}
	})

	t.Run("duplicate id is a conflict", func(t *testing.T) {
		st := newStore(t)
		mustCreate(t, st, "run-1", "acme")
		if _, err := st.CreateRun(ctx, store.NewRun{ID: "run-1", TenantID: "acme", Question: "q"}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("duplicate CreateRun = %v, want ErrConflict", err)
		}
	})

	t.Run("start then finish", func(t *testing.T) {
		st := newStore(t)
		mustCreate(t, st, "run-1", "acme")
		started := time.Now()
		if err := st.StartRun(ctx, "run-1", started); err != nil {
			t.Fatalf("StartRun: %v", err)
		}
		if err := st.StartRun(ctx, "run-1", started); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("second StartRun = %v, want ErrConflict", err)
		}
		finished := started.Add(time.Second)
		out := store.Outcome{
			State:      run.StateSucceeded,
			Answer:     "Orion",
			StopReason: "final_answer",
			Steps:      2,
			Duration:   time.Second,
			FinishedAt: finished,
		}
		if err := st.FinishRun(ctx, "run-1", out); err != nil {
			t.Fatalf("FinishRun: %v", err)
		}
		got, err := st.GetRun(ctx, "acme", "run-1")
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if got.State != run.StateSucceeded || got.Answer != "Orion" || got.Steps != 2 {
			t.Fatalf("run after finish = %+v", got)
		}
		// Postgres keeps microseconds and the memory store keeps nanoseconds,
		// so the assertions check "stored, close enough" rather than equality.
		if d := got.StartedAt.Sub(started); d < -time.Millisecond || d > time.Millisecond {
			t.Fatalf("started_at = %v, want ~%v", got.StartedAt, started)
		}
		if d := got.FinishedAt.Sub(finished); d < -time.Millisecond || d > time.Millisecond {
			t.Fatalf("finished_at = %v, want ~%v", got.FinishedAt, finished)
		}
		if err := st.FinishRun(ctx, "run-1", out); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("second FinishRun = %v, want ErrConflict", err)
		}
	})

	t.Run("finish rejects a non-terminal outcome", func(t *testing.T) {
		st := newStore(t)
		mustCreate(t, st, "run-1", "acme")
		if err := st.FinishRun(ctx, "run-1", store.Outcome{State: run.StateRunning}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("FinishRun(running) = %v, want ErrConflict", err)
		}
	})

	t.Run("events get rising sequence numbers", func(t *testing.T) {
		st := newStore(t)
		mustCreate(t, st, "run-1", "acme")
		for i := 1; i <= 3; i++ {
			seq, err := st.AppendEvent(ctx, "run-1", store.Event{Kind: "step", Step: i})
			if err != nil {
				t.Fatalf("AppendEvent: %v", err)
			}
			if seq != int64(i) {
				t.Fatalf("seq = %d, want %d", seq, i)
			}
		}
		events, err := st.Events(ctx, "acme", "run-1", 0)
		if err != nil {
			t.Fatalf("Events: %v", err)
		}
		if len(events) != 3 {
			t.Fatalf("events = %d, want 3", len(events))
		}
		for i, ev := range events {
			if ev.Seq != int64(i+1) || ev.Step != i+1 {
				t.Fatalf("event %d = %+v", i, ev)
			}
		}
		tail, err := st.Events(ctx, "acme", "run-1", 2)
		if err != nil {
			t.Fatalf("Events(after): %v", err)
		}
		if len(tail) != 1 || tail[0].Seq != 3 {
			t.Fatalf("tail = %+v, want only seq 3", tail)
		}
	})

	t.Run("events are tenant scoped and stop at terminal", func(t *testing.T) {
		st := newStore(t)
		mustCreate(t, st, "run-1", "acme")
		if _, err := st.Events(ctx, "beta", "run-1", 0); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("cross-tenant Events = %v, want ErrNotFound", err)
		}
		if _, err := st.AppendEvent(ctx, "missing", store.Event{Kind: "step"}); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("AppendEvent(missing) = %v, want ErrNotFound", err)
		}
		now := time.Now()
		if err := st.FinishRun(ctx, "run-1", store.Outcome{State: run.StateCanceled, FinishedAt: now}); err != nil {
			t.Fatalf("FinishRun: %v", err)
		}
		if _, err := st.AppendEvent(ctx, "run-1", store.Event{Kind: "step"}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("AppendEvent(after terminal) = %v, want ErrConflict", err)
		}
	})

	t.Run("returned values are copies", func(t *testing.T) {
		st := newStore(t)
		in := store.NewRun{
			ID:        "run-1",
			TenantID:  "acme",
			Question:  "q",
			Principal: run.Principal{TenantID: "acme", Scopes: []string{"read"}},
		}
		if _, err := st.CreateRun(ctx, in); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		got, err := st.GetRun(ctx, "acme", "run-1")
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		got.Principal.Scopes[0] = "mutated"
		again, err := st.GetRun(ctx, "acme", "run-1")
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if again.Principal.Scopes[0] != "read" {
			t.Fatalf("store returned an aliased principal: %+v", again.Principal)
		}
	})

	t.Run("ping", func(t *testing.T) {
		if err := newStore(t).Ping(ctx); err != nil {
			t.Fatalf("Ping: %v", err)
		}
	})
}

func mustCreate(t *testing.T, st store.Store, id, tenant string) store.Run {
	t.Helper()
	created, err := st.CreateRun(context.Background(), store.NewRun{
		ID:        id,
		TenantID:  tenant,
		Question:  "q",
		CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	return created
}

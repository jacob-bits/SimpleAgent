// Package storetest holds the behaviour every store.Store implementation must
// satisfy. Implementations run it from their own tests, so memory and Postgres
// cannot drift apart.
package storetest

import (
	"context"
	"errors"
	"fmt"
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
		if _, _, err := st.CreateRun(ctx, store.NewRun{ID: "run-1", TenantID: "acme", Question: "q"}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("duplicate CreateRun = %v, want ErrConflict", err)
		}
	})

	t.Run("claim then finish", func(t *testing.T) {
		st := newStore(t)
		mustCreateAt(t, st, "run-1", "acme", baseTime)
		mustCreateAt(t, st, "run-2", "acme", baseTime.Add(time.Second))

		first, ok, err := st.Claim(ctx, "worker-1")
		if err != nil || !ok {
			t.Fatalf("Claim() = %v, %v; want a run", ok, err)
		}
		if first.ID != "run-1" {
			t.Fatalf("claimed %q, want the oldest run", first.ID)
		}
		if first.State != run.StateRunning || first.StartedAt.IsZero() {
			t.Fatalf("claimed run = %+v", first)
		}
		if !first.Deadline.Equal(baseTime.Add(10 * time.Minute)) {
			t.Fatalf("deadline = %v, want the queue deadline", first.Deadline)
		}

		second, ok, err := st.Claim(ctx, "worker-1")
		if err != nil || !ok || second.ID != "run-2" {
			t.Fatalf("second Claim() = %+v, %v, %v", second, ok, err)
		}
		if _, ok, err := st.Claim(ctx, "worker-1"); err != nil || ok {
			t.Fatalf("Claim() on an empty queue = %v, %v; want false", ok, err)
		}

		out := store.Outcome{
			State:      run.StateSucceeded,
			Answer:     "Orion",
			StopReason: "final_answer",
			Steps:      2,
			Duration:   time.Second,
			Usage:      store.Usage{Prompt: 10, Completion: 5, Total: 15},
			FinishedAt: time.Now(),
		}
		if err := st.FinishRun(ctx, "run-1", out); err != nil {
			t.Fatalf("FinishRun: %v", err)
		}
		got, err := st.GetRun(ctx, "acme", "run-1")
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if got.State != run.StateSucceeded || got.Answer != "Orion" || got.Steps != 2 || got.Usage.Total != 15 {
			t.Fatalf("run after finish = %+v", got)
		}
		if d := got.StartedAt.Sub(first.StartedAt); d < -time.Millisecond || d > time.Millisecond {
			t.Fatalf("started_at = %v, want ~%v", got.StartedAt, first.StartedAt)
		}
		if err := st.FinishRun(ctx, "run-1", out); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("second FinishRun = %v, want ErrConflict", err)
		}
	})

	t.Run("settled usage becomes one ledger row", func(t *testing.T) {
		st := newStore(t)
		mustCreate(t, st, "run-1", "acme")
		if _, ok, err := st.Claim(ctx, "worker-1"); err != nil || !ok {
			t.Fatalf("Claim: %v, %v", ok, err)
		}
		finishedAt := time.Now().Truncate(time.Microsecond)
		out := store.Outcome{
			State:      run.StateSucceeded,
			Usage:      store.Usage{Prompt: 10, Completion: 5, Total: 15},
			FinishedAt: finishedAt,
		}
		if err := st.FinishRun(ctx, "run-1", out); err != nil {
			t.Fatalf("FinishRun: %v", err)
		}
		entries, err := st.Ledger(ctx, "acme", "run-1")
		if err != nil {
			t.Fatalf("Ledger: %v", err)
		}
		if len(entries) != 1 {
			t.Fatalf("ledger = %+v, want one row", entries)
		}
		entry := entries[0]
		if entry.Kind != "llm" || entry.EntryType != "settle" || entry.Quantity != 15 || entry.Unit != "token" || entry.CostFen != 0 {
			t.Fatalf("ledger entry = %+v", entry)
		}
		if !entry.At.Equal(finishedAt) {
			t.Fatalf("ledger at = %v, want %v", entry.At, finishedAt)
		}

		// A rejected second finish settles nothing more.
		if err := st.FinishRun(ctx, "run-1", out); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("second FinishRun = %v, want ErrConflict", err)
		}
		if entries, err := st.Ledger(ctx, "acme", "run-1"); err != nil || len(entries) != 1 {
			t.Fatalf("ledger after conflict = %+v, %v; want one row", entries, err)
		}

		// A run that used no tokens settles nothing.
		mustCreate(t, st, "run-2", "acme")
		if _, ok, err := st.Claim(ctx, "worker-1"); err != nil || !ok {
			t.Fatalf("Claim: %v, %v", ok, err)
		}
		if err := st.FinishRun(ctx, "run-2", store.Outcome{State: run.StateCanceled, FinishedAt: finishedAt}); err != nil {
			t.Fatalf("FinishRun(canceled): %v", err)
		}
		if entries, err := st.Ledger(ctx, "acme", "run-2"); err != nil || len(entries) != 0 {
			t.Fatalf("ledger of an unused run = %+v, %v; want none", entries, err)
		}

		if _, err := st.Ledger(ctx, "beta", "run-1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("cross-tenant Ledger = %v, want ErrNotFound", err)
		}
		if _, err := st.Ledger(ctx, "acme", "missing"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("Ledger(missing) = %v, want ErrNotFound", err)
		}
	})

	t.Run("heartbeat belongs to the claimer", func(t *testing.T) {
		st := newStore(t)
		mustCreate(t, st, "run-1", "acme")
		if _, ok, err := st.Claim(ctx, "worker-1"); err != nil || !ok {
			t.Fatalf("Claim: %v, %v", ok, err)
		}
		if err := st.Heartbeat(ctx, "run-1", "worker-2"); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("Heartbeat(worker-2) = %v, want ErrConflict", err)
		}
		if err := st.Heartbeat(ctx, "run-1", "worker-1"); err != nil {
			t.Fatalf("Heartbeat(worker-1) = %v", err)
		}
		if err := st.Heartbeat(ctx, "missing", "worker-1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("Heartbeat(missing) = %v, want ErrNotFound", err)
		}
	})

	t.Run("count queued", func(t *testing.T) {
		st := newStore(t)
		mustCreateAt(t, st, "run-1", "acme", baseTime)
		mustCreateAt(t, st, "run-2", "acme", baseTime.Add(time.Second))
		if queued, err := st.CountQueued(ctx); err != nil || queued != 2 {
			t.Fatalf("CountQueued = %d, %v; want 2", queued, err)
		}
		if _, _, err := st.Claim(ctx, "worker-1"); err != nil {
			t.Fatalf("Claim: %v", err)
		}
		if queued, err := st.CountQueued(ctx); err != nil || queued != 1 {
			t.Fatalf("CountQueued after claim = %d, %v; want 1", queued, err)
		}
	})

	t.Run("sweep clears expired runs and keeps the ledger", func(t *testing.T) {
		st := newStore(t)
		oldFinished := baseTime.Add(time.Minute)
		mustCreateAt(t, st, "old", "acme", baseTime)
		if _, ok, err := st.Claim(ctx, "worker-1"); err != nil || !ok {
			t.Fatalf("Claim: %v, %v", ok, err)
		}
		if _, err := st.AppendEvent(ctx, "old", store.Event{Kind: "step", Step: 1}); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
		if err := st.FinishRun(ctx, "old", store.Outcome{
			State:      run.StateSucceeded,
			Answer:     "answer",
			Usage:      store.Usage{Total: 15},
			FinishedAt: oldFinished,
		}); err != nil {
			t.Fatalf("FinishRun: %v", err)
		}

		recentFinished := baseTime.Add(2 * time.Hour)
		mustCreateAt(t, st, "recent", "acme", baseTime.Add(time.Hour))
		if _, ok, err := st.Claim(ctx, "worker-1"); err != nil || !ok {
			t.Fatalf("Claim: %v, %v", ok, err)
		}
		if _, err := st.AppendEvent(ctx, "recent", store.Event{Kind: "step", Step: 1}); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
		if err := st.FinishRun(ctx, "recent", store.Outcome{State: run.StateFailed, Answer: "kept", FinishedAt: recentFinished}); err != nil {
			t.Fatalf("FinishRun: %v", err)
		}

		// A queued run has not finished, so retention must leave it alone.
		mustCreateAt(t, st, "queued", "acme", baseTime)

		swept, err := st.Sweep(ctx, baseTime.Add(90*time.Minute))
		if err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		if swept != 1 {
			t.Fatalf("Sweep = %d, want 1", swept)
		}

		expired, err := st.GetRun(ctx, "acme", "old")
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if expired.SweptAt.IsZero() || expired.Question != "" || expired.Answer != "" {
			t.Fatalf("swept run = %+v", expired)
		}
		if events, err := st.Events(ctx, "acme", "old", 0); err != nil || len(events) != 0 {
			t.Fatalf("events after sweep = %+v, %v; want none", events, err)
		}
		if entries, err := st.Ledger(ctx, "acme", "old"); err != nil || len(entries) != 1 {
			t.Fatalf("ledger after sweep = %+v, %v; want one row", entries, err)
		}

		kept, err := st.GetRun(ctx, "acme", "recent")
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if !kept.SweptAt.IsZero() || kept.Question != "q" || kept.Answer != "kept" {
			t.Fatalf("recent run = %+v", kept)
		}
		if events, err := st.Events(ctx, "acme", "recent", 0); err != nil || len(events) != 1 {
			t.Fatalf("events of the recent run = %+v, %v; want one", events, err)
		}
		if queued, err := st.GetRun(ctx, "acme", "queued"); err != nil || queued.Question != "q" {
			t.Fatalf("queued run = %+v, %v; want its question", queued, err)
		}
		if swept, err := st.Sweep(ctx, baseTime.Add(90*time.Minute)); err != nil || swept != 0 {
			t.Fatalf("second Sweep = %d, %v; want 0", swept, err)
		}
	})

	t.Run("oldest queued tracks the queue head", func(t *testing.T) {
		st := newStore(t)
		if _, ok, err := st.OldestQueued(ctx); err != nil || ok {
			t.Fatalf("OldestQueued() on an empty queue = %v, %v; want false", ok, err)
		}
		mustCreateAt(t, st, "run-1", "acme", baseTime.Add(time.Second))
		mustCreateAt(t, st, "run-2", "acme", baseTime)
		at, ok, err := st.OldestQueued(ctx)
		if err != nil || !ok {
			t.Fatalf("OldestQueued() = %v, %v; want the queue head", ok, err)
		}
		if !at.Equal(baseTime) {
			t.Fatalf("OldestQueued() = %v, want %v", at, baseTime)
		}
		if _, _, err := st.Claim(ctx, "worker-1"); err != nil {
			t.Fatalf("Claim: %v", err)
		}
		if at, _, err := st.OldestQueued(ctx); err != nil || !at.Equal(baseTime.Add(time.Second)) {
			t.Fatalf("OldestQueued() after claim = %v, %v; want run-1", at, err)
		}
		if _, ok, err := st.Claim(ctx, "worker-1"); err != nil || !ok {
			t.Fatalf("Claim: %v, %v", ok, err)
		}
		if _, ok, err := st.OldestQueued(ctx); err != nil || ok {
			t.Fatalf("OldestQueued() on a drained queue = %v, %v; want false", ok, err)
		}
	})

	t.Run("cancel queued reports the transition", func(t *testing.T) {
		st := newStore(t)
		mustCreate(t, st, "run-1", "acme")
		done, err := st.CancelQueued(ctx, "acme", "run-1")
		if err != nil || !done {
			t.Fatalf("CancelQueued = %v, %v; want true", done, err)
		}
		got, err := st.GetRun(ctx, "acme", "run-1")
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if got.State != run.StateCanceled || got.Failure == nil || got.Failure.Code != "CANCELED" {
			t.Fatalf("canceled run = %+v", got)
		}
		if done, err := st.CancelQueued(ctx, "acme", "run-1"); err != nil || done {
			t.Fatalf("second CancelQueued = %v, %v; want false", done, err)
		}
		if _, err := st.CancelQueued(ctx, "beta", "run-1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("cross-tenant CancelQueued = %v, want ErrNotFound", err)
		}

		// A claimed run is no longer cancelable through the queue method.
		mustCreate(t, st, "run-2", "acme")
		if _, ok, err := st.Claim(ctx, "worker-1"); err != nil || !ok {
			t.Fatalf("Claim: %v, %v", ok, err)
		}
		if done, err := st.CancelQueued(ctx, "acme", "run-2"); err != nil || done {
			t.Fatalf("CancelQueued(running) = %v, %v; want false", done, err)
		}
	})

	t.Run("reap closes stale runs and keeps live ones", func(t *testing.T) {
		st := newStore(t)
		mustCreateAt(t, st, "run-1", "acme", baseTime)
		mustCreateAt(t, st, "run-2", "acme", baseTime.Add(time.Second))
		if _, ok, err := st.Claim(ctx, "worker-1"); err != nil || !ok {
			t.Fatalf("Claim: %v, %v", ok, err)
		}
		time.Sleep(20 * time.Millisecond)

		reaped, err := st.Reap(ctx, 10*time.Millisecond)
		if err != nil {
			t.Fatalf("Reap: %v", err)
		}
		if reaped != 1 {
			t.Fatalf("Reap = %d, want 1", reaped)
		}
		got, err := st.GetRun(ctx, "acme", "run-1")
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if got.State != run.StateInterrupted || got.Failure == nil || got.Failure.Code != "INTERRUPTED" {
			t.Fatalf("reaped run = %+v", got)
		}
		events, err := st.Events(ctx, "acme", "run-1", 0)
		if err != nil {
			t.Fatalf("Events: %v", err)
		}
		if len(events) != 1 || events[0].StopReason != "interrupted" {
			t.Fatalf("events = %+v", events)
		}
		// A run that was never claimed is untouched.
		if queued, err := st.CountQueued(ctx); err != nil || queued != 1 {
			t.Fatalf("CountQueued = %d, %v; want 1", queued, err)
		}
		// Reaping again is a no-op.
		if reaped, err := st.Reap(ctx, time.Millisecond); err != nil || reaped != 0 {
			t.Fatalf("second Reap = %d, %v; want 0", reaped, err)
		}
	})

	t.Run("idempotency returns the original run", func(t *testing.T) {
		st := newStore(t)
		in := store.NewRun{
			ID:             "run-1",
			TenantID:       "acme",
			Question:       "q",
			CreatedAt:      baseTime,
			Deadline:       baseTime.Add(time.Minute),
			IdempotencyKey: "key-1",
			RequestHash:    "hash-1",
		}
		first, replayed, err := st.CreateRun(ctx, in)
		if err != nil || replayed {
			t.Fatalf("first CreateRun = %v, %v; want a fresh run", replayed, err)
		}
		if first.ID != "run-1" {
			t.Fatalf("first id = %q", first.ID)
		}
		in.ID = "run-2"
		again, replayed, err := st.CreateRun(ctx, in)
		if err != nil || !replayed {
			t.Fatalf("replayed CreateRun = %v, %v; want replayed", replayed, err)
		}
		if again.ID != "run-1" {
			t.Fatalf("replayed id = %q, want the original", again.ID)
		}
		in.RequestHash = "hash-2"
		if _, _, err := st.CreateRun(ctx, in); !errors.Is(err, store.ErrIdempotencyConflict) {
			t.Fatalf("conflicting CreateRun = %v, want ErrIdempotencyConflict", err)
		}
	})

	t.Run("list pages newest first", func(t *testing.T) {
		st := newStore(t)
		for i, id := range []string{"run-1", "run-2", "run-3"} {
			mustCreateAt(t, st, id, "acme", baseTime.Add(time.Duration(i)*time.Second))
		}
		mustCreateAt(t, st, "other", "beta", baseTime.Add(3*time.Second))

		first, next, err := st.ListRuns(ctx, "acme", store.ListQuery{Limit: 2})
		if err != nil {
			t.Fatalf("ListRuns: %v", err)
		}
		if len(first) != 2 || first[0].ID != "run-3" || first[1].ID != "run-2" {
			t.Fatalf("first page = %+v", first)
		}
		if next != "run-2" {
			t.Fatalf("next cursor = %q, want run-2", next)
		}
		second, next, err := st.ListRuns(ctx, "acme", store.ListQuery{Limit: 2, Cursor: next})
		if err != nil {
			t.Fatalf("ListRuns(cursor): %v", err)
		}
		if len(second) != 1 || second[0].ID != "run-1" {
			t.Fatalf("second page = %+v", second)
		}
		if next != "" {
			t.Fatalf("next cursor = %q, want none", next)
		}
	})

	t.Run("concurrent claims take different runs", func(t *testing.T) {
		st := newStore(t)
		for i, id := range []string{"run-1", "run-2", "run-3", "run-4"} {
			mustCreateAt(t, st, id, "acme", baseTime.Add(time.Duration(i)*time.Second))
		}
		const workers = 4
		results := make(chan string, workers)
		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			go func(n int) {
				rec, ok, err := st.Claim(ctx, fmt.Sprintf("worker-%d", n))
				if err != nil {
					errs <- err
					return
				}
				if ok {
					results <- rec.ID
				}
			}(i)
		}
		seen := make(map[string]bool)
		for i := 0; i < workers; i++ {
			select {
			case err := <-errs:
				t.Fatalf("concurrent Claim: %v", err)
			case id := <-results:
				if seen[id] {
					t.Fatalf("run %q claimed twice", id)
				}
				seen[id] = true
			case <-time.After(2 * time.Second):
				t.Fatal("concurrent claims did not finish")
			}
		}
		if len(seen) != workers {
			t.Fatalf("claimed %d distinct runs, want %d", len(seen), workers)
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
		if _, _, err := st.CreateRun(ctx, in); err != nil {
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

// baseTime keeps created_at deterministic so claim order is testable.
var baseTime = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

func mustCreate(t *testing.T, st store.Store, id, tenant string) store.Run {
	t.Helper()
	return mustCreateAt(t, st, id, tenant, baseTime)
}

func mustCreateAt(t *testing.T, st store.Store, id, tenant string, at time.Time) store.Run {
	t.Helper()
	created, _, err := st.CreateRun(context.Background(), store.NewRun{
		ID:        id,
		TenantID:  tenant,
		Question:  "q",
		CreatedAt: at,
		Deadline:  at.Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	return created
}

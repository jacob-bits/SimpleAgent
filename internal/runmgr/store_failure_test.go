package runmgr_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"simpleagent/internal/agent"
	"simpleagent/internal/run"
	"simpleagent/internal/runmgr"
	"simpleagent/internal/store"
	"simpleagent/internal/store/memory"
)

// failingStore delegates to a real store and fails one operation, so the
// manager's error paths are exercised without a broken database.
type failingStore struct {
	store.Store
	createErr error
	startErr  error
	finishErr error
	appendErr error
}

func (f *failingStore) CreateRun(ctx context.Context, in store.NewRun) (store.Run, bool, error) {
	if f.createErr != nil {
		return store.Run{}, false, f.createErr
	}
	return f.Store.CreateRun(ctx, in)
}

func (f *failingStore) StartRun(ctx context.Context, id string, at time.Time) error {
	if f.startErr != nil {
		return f.startErr
	}
	return f.Store.StartRun(ctx, id, at)
}

func (f *failingStore) FinishRun(ctx context.Context, id string, out store.Outcome) error {
	if f.finishErr != nil {
		return f.finishErr
	}
	return f.Store.FinishRun(ctx, id, out)
}

func (f *failingStore) AppendEvent(ctx context.Context, id string, ev store.Event) (int64, error) {
	if f.appendErr != nil {
		return 0, f.appendErr
	}
	return f.Store.AppendEvent(ctx, id, ev)
}

func quietConfig() runmgr.Config {
	cfg := testConfig()
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	return cfg
}

func TestNewRejectsNilStore(t *testing.T) {
	if _, err := runmgr.New(testConfig(), &scriptedRunner{}, nil); err == nil {
		t.Fatal("New(nil store) error = nil, want error")
	}
}

func TestStartReturnsTheStoreError(t *testing.T) {
	fs := &failingStore{Store: memory.New(), createErr: errors.New("boom")}
	m := newManagerWithStore(t, quietConfig(), &scriptedRunner{}, fs)

	if _, err := m.Start(context.Background(), runmgr.Request{TenantID: "acme", Question: "q"}); err == nil {
		t.Fatal("Start() error = nil, want the store error")
	} else if !errors.Is(err, runmgr.ErrStoreUnavailable) {
		t.Fatalf("Start() error = %v, want ErrStoreUnavailable", err)
	}
	if records, _ := m.List(context.Background(), "acme", 10, ""); len(records) != 0 {
		t.Fatalf("List() = %d runs, want none", len(records))
	}
}

// TestStoreFailuresDoNotBreakTheRun pins the phase-1 policy: a failing store
// is logged, and the live run still reaches its terminal state. Phase 2 step 3
// turns persistence failures into run failures.
func TestStoreFailuresDoNotBreakTheRun(t *testing.T) {
	tests := []struct {
		name string
		fail func(*failingStore)
		// storeState is what the persisted row ends up with. A failed start
		// transition only loses the running timestamp: the run still finishes
		// and the finish transition lands.
		storeState run.State
	}{
		{"start", func(f *failingStore) { f.startErr = errors.New("boom") }, run.StateSucceeded},
		{"append", func(f *failingStore) { f.appendErr = errors.New("boom") }, run.StateSucceeded},
		{"finish", func(f *failingStore) { f.finishErr = errors.New("boom") }, run.StateRunning},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := &failingStore{Store: memory.New()}
			tt.fail(fs)
			runner := &scriptedRunner{
				result: agent.Result{Answer: "ok", Reason: agent.StopFinalAnswer},
				events: []agent.Event{{Kind: agent.EventStep, Step: 1}},
			}
			m := newManagerWithStore(t, quietConfig(), runner, fs)

			rec := startRun(t, m, "q")
			if tt.name == "finish" {
				// The run executes and produces its step event, but the
				// terminal write fails, so the store keeps it running.
				waitEvent(t, fs.Store, "acme", rec.ID, 1)
			} else {
				done := waitState(t, m, "acme", rec.ID, run.StateSucceeded)
				if done.Result.Answer != "ok" {
					t.Fatalf("answer = %q, want ok", done.Result.Answer)
				}
			}
			stored, err := fs.GetRun(context.Background(), "acme", rec.ID)
			if err != nil {
				t.Fatalf("GetRun: %v", err)
			}
			if stored.State != tt.storeState {
				t.Fatalf("stored state = %q, want %q", stored.State, tt.storeState)
			}
			events, err := fs.Events(context.Background(), "acme", rec.ID, 0)
			if err != nil {
				t.Fatalf("Events: %v", err)
			}
			if tt.name == "append" && len(events) != 0 {
				t.Fatalf("stored events = %d, want none when appending fails", len(events))
			}
		})
	}
}

func TestQueueFullClosesTheRunEvenWhenTheStoreFails(t *testing.T) {
	cfg := quietConfig()
	cfg.MaxConcurrent = 1
	// One buffered slot: the first run occupies the worker, the second fills
	// the queue, and only a third hits the full path. QueueSize 0 would race
	// the first hand-off against the worker reaching its receive.
	cfg.QueueSize = 1
	fs := &failingStore{Store: memory.New(), finishErr: errors.New("boom")}
	block := make(chan struct{})
	runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
	m := newManagerWithStore(t, cfg, runner, fs)

	startRun(t, m, "first")
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first run did not start")
	}
	startRun(t, m, "second")
	if _, err := m.Start(context.Background(), runmgr.Request{TenantID: "acme", Question: "third"}); !errors.Is(err, runmgr.ErrQueueFull) {
		t.Fatalf("third Start error = %v, want ErrQueueFull", err)
	}
	close(block)
}

// waitEvent blocks until the run has at least n persisted events.
func waitEvent(t *testing.T, st store.Store, tenantID, id string, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if events, err := st.Events(context.Background(), tenantID, id, 0); err == nil && len(events) >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("run %s never produced %d event(s)", id, n)
}

type cancelErrorStore struct {
	store.Store
	err error
}

func (c cancelErrorStore) CancelQueued(context.Context, string, string) (bool, error) {
	return false, c.err
}

func TestCancelMarksStoreFailures(t *testing.T) {
	fs := cancelErrorStore{Store: memory.New(), err: errors.New("boom")}
	m := newManagerWithStore(t, quietConfig(), &scriptedRunner{}, fs)
	if err := m.Cancel("acme", "run-1"); !errors.Is(err, runmgr.ErrStoreUnavailable) {
		t.Fatalf("Cancel() error = %v, want ErrStoreUnavailable", err)
	}
}

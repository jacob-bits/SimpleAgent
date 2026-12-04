package runmgr_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"simpleagent/internal/agent"
	"simpleagent/internal/run"
	"simpleagent/internal/runmgr"
	"simpleagent/internal/store"
	"simpleagent/internal/store/memory"
)

// TestExpiredRunIsClosedWithoutExecuting covers the queue deadline: a run that
// waited too long is failed instead of executed.
func TestExpiredRunIsClosedWithoutExecuting(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	if _, _, err := st.CreateRun(ctx, store.NewRun{
		ID:        "stale",
		TenantID:  "acme",
		Question:  "q",
		CreatedAt: time.Now().Add(-time.Hour),
		Deadline:  time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	runner := &scriptedRunner{started: make(chan struct{}, 1)}
	m := newManagerWithStore(t, testConfig(), runner, st)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rec, ok := m.Get(ctx, "acme", "stale")
		if ok && rec.State == run.StateFailed && rec.Failure != nil && rec.Failure.Code == "EXPIRED" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("expired run was not closed")
}

// heartbeatSpy records lease refreshes.
type heartbeatSpy struct {
	store.Store
	mu     sync.Mutex
	calls  int
	worker string
	err    error
}

func (h *heartbeatSpy) Heartbeat(ctx context.Context, id, workerID string) error {
	h.mu.Lock()
	h.calls++
	h.worker = workerID
	err := h.err
	h.mu.Unlock()
	if err != nil {
		return err
	}
	return h.Store.Heartbeat(ctx, id, workerID)
}

func TestHeartbeatRefreshesTheLease(t *testing.T) {
	block := make(chan struct{})
	spy := &heartbeatSpy{Store: memory.New()}
	cfg := testConfig()
	cfg.Heartbeat = 5 * time.Millisecond
	runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
	m := newManagerWithStore(t, cfg, runner, spy)

	startRun(t, m, "q")
	waitCalls(t, spy, 2)
	spy.mu.Lock()
	worker := spy.worker
	spy.mu.Unlock()
	close(block)
	if worker == "" {
		t.Fatal("heartbeat did not carry a worker id")
	}
}

// waitCalls blocks until the spy has seen n calls.
func waitCalls(t *testing.T, spy *heartbeatSpy, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		spy.mu.Lock()
		calls := spy.calls
		spy.mu.Unlock()
		if calls >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("heartbeat was called %d times, want at least %d", n, n)
}

// errorStore injects failures into the queue-side calls.
type errorStore struct {
	store.Store
	claimErr error
	listErr  error
}

func (e *errorStore) Claim(ctx context.Context, workerID string) (store.Run, bool, error) {
	if e.claimErr != nil {
		return store.Run{}, false, e.claimErr
	}
	return e.Store.Claim(ctx, workerID)
}

func (e *errorStore) ListRuns(ctx context.Context, tenantID string, q store.ListQuery) ([]store.Run, string, error) {
	if e.listErr != nil {
		return nil, "", e.listErr
	}
	return e.Store.ListRuns(ctx, tenantID, q)
}

func TestClaimAndListErrorsAreSurvivable(t *testing.T) {
	cfg := testConfig()
	cfg.PollInterval = 5 * time.Millisecond
	st := &errorStore{Store: memory.New(), claimErr: errors.New("boom"), listErr: errors.New("boom")}
	m := newManagerWithStore(t, cfg, &scriptedRunner{}, st)

	if page, next := m.List(context.Background(), "acme", 10, ""); page != nil || next != "" {
		t.Fatalf("List with a failing store = %v, %q; want empty", page, next)
	}
	if rec, ok := m.Get(context.Background(), "acme", "missing"); ok {
		t.Fatalf("Get(missing) = %+v, want not found", rec)
	}
	time.Sleep(30 * time.Millisecond)
}

func TestStartAfterCloseIsRejected(t *testing.T) {
	m := newManagerWithStore(t, testConfig(), &scriptedRunner{}, memory.New())
	if err := m.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := m.Start(context.Background(), runmgr.Request{TenantID: "acme", Question: "q"}); !errors.Is(err, runmgr.ErrClosed) {
		t.Fatalf("Start after Close = %v, want ErrClosed", err)
	}
	if err := m.Cancel("acme", "missing"); !errors.Is(err, runmgr.ErrNotFound) {
		t.Fatalf("Cancel(missing) = %v, want ErrNotFound", err)
	}
}

// countErrorStore fails the startup reconcile.
type countErrorStore struct{ store.Store }

func (c *countErrorStore) CountQueued(context.Context) (int, error) {
	return 0, errors.New("boom")
}

func TestNewRejectsCountQueuedError(t *testing.T) {
	if _, err := runmgr.New(testConfig(), &scriptedRunner{}, &countErrorStore{Store: memory.New()}); err == nil {
		t.Fatal("New with a failing CountQueued = nil, want error")
	}
}

// TestCancelClosesSubscribers covers the fan-out shutdown path.
func TestCancelClosesSubscribers(t *testing.T) {
	block := make(chan struct{})
	runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
	m := newManagerWithStore(t, testConfig(), runner, memory.New())

	rec := startRun(t, m, "q")
	waitState(t, m, "acme", rec.ID, run.StateRunning)

	ch, unsubscribe, err := m.Subscribe("acme", rec.ID, 0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer unsubscribe()

	if err := m.Cancel("acme", rec.ID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	close(block)

	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("subscriber was not closed after cancel")
		}
	}
}

// cancelRaceStore keeps CancelQueued from stealing a claimed run.
type cancelRaceStore struct{ store.Store }

func (c *cancelRaceStore) CancelQueued(context.Context, string, string) (bool, error) {
	return false, nil
}

func TestCancelOfRunWithoutLocalRecord(t *testing.T) {
	ctx := context.Background()
	st := &cancelRaceStore{Store: memory.New()}
	if _, _, err := st.CreateRun(ctx, store.NewRun{
		ID: "remote", TenantID: "acme", Question: "q", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, ok, err := st.Claim(ctx, "other-worker"); err != nil || !ok {
		t.Fatalf("Claim: %v, %v", ok, err)
	}
	m := newManagerWithStore(t, testConfig(), &scriptedRunner{}, st)
	if err := m.Cancel("acme", "remote"); !errors.Is(err, runmgr.ErrNotCancelable) {
		t.Fatalf("Cancel(remote running) = %v, want ErrNotCancelable", err)
	}
}

// hookStore runs a hook inside CreateRun.
type hookStore struct {
	store.Store
	hook func()
}

func (h *hookStore) CreateRun(ctx context.Context, in store.NewRun) (store.Run, bool, error) {
	if h.hook != nil {
		h.hook()
	}
	return h.Store.CreateRun(ctx, in)
}

func TestStartRacingCloseIsRejected(t *testing.T) {
	var m *runmgr.Manager
	st := &hookStore{Store: memory.New()}
	st.hook = func() {
		if err := m.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	m = newManagerWithStore(t, testConfig(), &scriptedRunner{}, st)

	if _, err := m.Start(context.Background(), runmgr.Request{TenantID: "acme", Question: "q"}); !errors.Is(err, runmgr.ErrClosed) {
		t.Fatalf("Start racing Close = %v, want ErrClosed", err)
	}
}

func TestNilManagerIsDraining(t *testing.T) {
	var m *runmgr.Manager
	if !m.Draining() {
		t.Fatal("nil manager should report draining")
	}
}
func TestNilManagerReads(t *testing.T) {
	var m *runmgr.Manager
	if rec, ok := m.Get(context.Background(), "acme", "x"); ok || rec != nil {
		t.Fatalf("nil Get = %+v, %v; want not found", rec, ok)
	}
	if page, next := m.List(context.Background(), "acme", 10, ""); page != nil || next != "" {
		t.Fatalf("nil List = %v, %q; want empty", page, next)
	}
	if err := m.Close(context.Background()); err != nil {
		t.Fatalf("nil Close = %v", err)
	}
}

// appendErrorStore fails every event append.
type appendErrorStore struct{ store.Store }

func (a *appendErrorStore) AppendEvent(context.Context, string, store.Event) (int64, error) {
	return 0, errors.New("boom")
}

func TestExpireSurvivesAppendFailure(t *testing.T) {
	ctx := context.Background()
	st := &appendErrorStore{Store: memory.New()}
	if _, _, err := st.CreateRun(ctx, store.NewRun{
		ID:        "stale2",
		TenantID:  "acme",
		Question:  "q",
		CreatedAt: time.Now().Add(-time.Hour),
		Deadline:  time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	m := newManagerWithStore(t, testConfig(), &scriptedRunner{}, st)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok := m.Get(ctx, "acme", "stale2"); ok && rec.State == run.StateFailed {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("expired run was not closed")
}

// reapSpy counts reaper calls.
type reapSpy struct {
	store.Store
	mu    sync.Mutex
	calls int
}

func (s *reapSpy) Reap(ctx context.Context, staleAfter time.Duration) (int, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return s.Store.Reap(ctx, staleAfter)
}

func TestReaperRunsPeriodically(t *testing.T) {
	spy := &reapSpy{Store: memory.New()}
	cfg := testConfig()
	cfg.ReapInterval = 5 * time.Millisecond
	m := newManagerWithStore(t, cfg, &scriptedRunner{}, spy)
	_ = m

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		spy.mu.Lock()
		calls := spy.calls
		spy.mu.Unlock()
		if calls >= 2 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("reaper never ran")
}

// conflictStore makes FinishRun lose to another closer.
type conflictStore struct {
	store.Store
	state run.State
	code  string
}

func (c *conflictStore) FinishRun(context.Context, string, store.Outcome) error {
	return store.ErrConflict
}

func (c *conflictStore) GetRun(ctx context.Context, tenantID, id string) (store.Run, error) {
	rec, err := c.Store.GetRun(ctx, tenantID, id)
	if err != nil {
		return store.Run{}, err
	}
	if c.state != "" && !rec.State.Terminal() {
		rec.State = c.state
		rec.Failure = &store.Failure{Code: c.code, Message: "closed elsewhere"}
		rec.FinishedAt = time.Now()
	}
	return rec, nil
}

func TestFinishAdoptsTheStoredTerminalState(t *testing.T) {
	block := make(chan struct{})
	runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
	st := &conflictStore{Store: memory.New(), state: run.StateInterrupted, code: "INTERRUPTED"}
	m := newManagerWithStore(t, testConfig(), runner, st)

	rec := startRun(t, m, "q")
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not start")
	}
	close(block)

	got := waitState(t, m, "acme", rec.ID, run.StateInterrupted)
	if got.Failure == nil || got.Failure.Code != "INTERRUPTED" {
		t.Fatalf("failure = %+v, want INTERRUPTED", got.Failure)
	}
}
func TestStartKeyedReplaysTheOriginalRun(t *testing.T) {
	ctx := context.Background()
	runner := &scriptedRunner{result: scriptedAnswerResult()}
	m := newManagerWithStore(t, testConfig(), runner, memory.New())
	req := runmgr.Request{TenantID: "acme", Question: "q"}

	first, replayed, err := m.StartKeyed(ctx, req, "key-1", "hash-1")
	if err != nil || replayed {
		t.Fatalf("first StartKeyed = %v, %v; want a fresh run", replayed, err)
	}
	again, replayed, err := m.StartKeyed(ctx, req, "key-1", "hash-1")
	if err != nil || !replayed {
		t.Fatalf("replayed StartKeyed = %v, %v; want replayed", replayed, err)
	}
	if again.ID != first.ID {
		t.Fatalf("replayed id = %q, want %q", again.ID, first.ID)
	}
	if _, _, err := m.StartKeyed(ctx, req, "key-1", "hash-2"); !errors.Is(err, store.ErrIdempotencyConflict) {
		t.Fatalf("conflicting StartKeyed = %v, want ErrIdempotencyConflict", err)
	}
	waitState(t, m, "acme", first.ID, run.StateSucceeded)
}

func scriptedAnswerResult() agent.Result {
	return agent.Result{Answer: "ok", Reason: agent.StopFinalAnswer}
}

// TestSubscribeReplaysFromTheStore covers a restart: a new manager has no local
// history, so the backlog comes from the store.
func TestSubscribeReplaysFromTheStore(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	events := []agent.Event{
		{Kind: agent.EventStep, Step: 1},
		{Kind: agent.EventStep, Step: 2},
	}
	first := newManagerWithStore(t, testConfig(), &scriptedRunner{
		result: scriptedResult(), events: events,
	}, st)
	rec := startRun(t, first, "q")
	waitState(t, first, "acme", rec.ID, run.StateSucceeded)
	if err := first.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	second := newManagerWithStore(t, testConfig(), &scriptedRunner{}, st)
	ch, unsubscribe, err := second.Subscribe("acme", rec.ID, 0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer unsubscribe()

	var seqs []int64
	for ev := range ch {
		seqs = append(seqs, ev.Seq)
	}
	if len(seqs) != 2 || seqs[0] != 1 || seqs[1] != 2 {
		t.Fatalf("replayed seqs = %v, want [1 2]", seqs)
	}

	partial, _, err := second.Subscribe("acme", rec.ID, 1)
	if err != nil {
		t.Fatalf("Subscribe(after 1): %v", err)
	}
	count := 0
	for range partial {
		count++
	}
	if count != 1 {
		t.Fatalf("replayed %d events after seq 1, want 1", count)
	}
}

func scriptedResult() agent.Result {
	return agent.Result{Answer: "ok", Reason: agent.StopFinalAnswer}
}

// eventsErrorStore fails the replay read.
type eventsErrorStore struct{ store.Store }

func (e *eventsErrorStore) Events(context.Context, string, string, int64) ([]store.RecordedEvent, error) {
	return nil, errors.New("boom")
}

func TestSubscribeReportsReplayErrors(t *testing.T) {
	m := newManagerWithStore(t, testConfig(), &scriptedRunner{block: make(chan struct{}), started: make(chan struct{}, 1)}, &eventsErrorStore{Store: memory.New()})
	rec := startRun(t, m, "q")
	waitState(t, m, "acme", rec.ID, run.StateRunning)
	if _, _, err := m.Subscribe("acme", rec.ID, 0); err == nil {
		t.Fatal("Subscribe with a failing Events = nil, want error")
	}
}

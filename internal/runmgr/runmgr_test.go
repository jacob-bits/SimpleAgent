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

type scriptedRunner struct {
	mu        sync.Mutex
	block     chan struct{}
	emitAfter chan struct{}
	emitted   chan struct{}
	events    []agent.Event
	result    agent.Result
	err       error
	started   chan struct{}
	calls     []agent.RunContext
	questions []string
}

func (r *scriptedRunner) RunWith(ctx context.Context, rc agent.RunContext, question string) (agent.Result, error) {
	r.mu.Lock()
	r.calls = append(r.calls, rc)
	r.questions = append(r.questions, question)
	events := append([]agent.Event(nil), r.events...)
	result, err := r.result, r.err
	block := r.block
	emitAfter := r.emitAfter
	started := r.started
	r.mu.Unlock()

	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if emitAfter != nil {
		<-emitAfter
	}
	if rc.Events != nil {
		for _, ev := range events {
			rc.Events(ev)
		}
		if r.emitted != nil {
			select {
			case r.emitted <- struct{}{}:
			default:
			}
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

func (r *scriptedRunner) snapshotCalls() []agent.RunContext {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]agent.RunContext(nil), r.calls...)
}

func testConfig() runmgr.Config {
	return runmgr.Config{
		MaxConcurrent: 2,
		QueueSize:     4,
		RunTimeout:    30 * time.Second,
		EventBuffer:   8,
		SubBuffer:     4,
		Tenants: map[string]runmgr.TenantPolicy{
			"acme": {AllowedRoots: []string{"/srv/acme"}},
		},
	}
}

func newManager(t *testing.T, cfg runmgr.Config, runner runmgr.Runner) *runmgr.Manager {
	t.Helper()
	return newManagerWithStore(t, cfg, runner, memory.New())
}

func newManagerWithStore(t *testing.T, cfg runmgr.Config, runner runmgr.Runner, st store.Store) *runmgr.Manager {
	t.Helper()
	m, err := runmgr.New(cfg, runner, st)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = m.Close(ctx)
	})
	return m
}

func waitState(t *testing.T, m *runmgr.Manager, tenant, id string, want run.State) *runmgr.Record {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok := m.Get(context.Background(), tenant, id); ok && rec.State == want {
			return rec
		}
		time.Sleep(2 * time.Millisecond)
	}
	rec, _ := m.Get(context.Background(), tenant, id)
	t.Fatalf("state = %+v, want %v", rec, want)
	return nil
}

func startRun(t *testing.T, m *runmgr.Manager, question string) *runmgr.Record {
	t.Helper()
	rec, err := m.Start(context.Background(), runmgr.Request{
		TenantID:  "acme",
		Question:  question,
		Principal: run.Principal{TenantID: "acme"},
	})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	return rec
}

func TestRunSucceeds(t *testing.T) {
	runner := &scriptedRunner{
		result: agent.Result{Answer: "Orion", Steps: 2, Reason: agent.StopFinalAnswer},
		events: []agent.Event{{Kind: agent.EventStep, Step: 1}, {Kind: agent.EventStop, Step: 2}},
	}
	m := newManager(t, testConfig(), runner)

	rec := startRun(t, m, "question")
	done := waitState(t, m, "acme", rec.ID, run.StateSucceeded)
	if done.Result.Answer != "Orion" || done.Result.Steps != 2 {
		t.Fatalf("result = %+v", done.Result)
	}
	if done.Failure != nil {
		t.Fatalf("failure = %+v, want nil", done.Failure)
	}
	calls := runner.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	if calls[0].RunID != rec.ID || calls[0].Principal.TenantID != "acme" {
		t.Fatalf("call = %+v", calls[0])
	}
	if len(calls[0].Spec.AllowedRoots) != 1 || calls[0].Spec.AllowedRoots[0] != "/srv/acme" {
		t.Fatalf("roots = %v, want tenant policy", calls[0].Spec.AllowedRoots)
	}
}

func TestStartRejects(t *testing.T) {
	m := newManager(t, testConfig(), &scriptedRunner{})

	if _, err := m.Start(context.Background(), runmgr.Request{TenantID: "other", Question: "q"}); !errors.Is(err, runmgr.ErrUnknownTenant) {
		t.Fatalf("unknown tenant error = %v", err)
	}
	if _, err := m.Start(context.Background(), runmgr.Request{TenantID: "acme", Question: "  "}); !errors.Is(err, runmgr.ErrEmptyQuestion) {
		t.Fatalf("empty question error = %v", err)
	}
}

func TestQueueFull(t *testing.T) {
	cfg := testConfig()
	cfg.MaxConcurrent = 1
	cfg.QueueSize = 1
	block := make(chan struct{})
	runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
	m := newManager(t, cfg, runner)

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

func TestCancelRunning(t *testing.T) {
	block := make(chan struct{})
	runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
	m := newManager(t, testConfig(), runner)

	rec := startRun(t, m, "question")
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not start")
	}
	if err := m.Cancel("acme", rec.ID); err != nil {
		t.Fatalf("Cancel() error = %v", err)
	}
	canceled := waitState(t, m, "acme", rec.ID, run.StateCanceled)
	if canceled.Failure == nil || canceled.Failure.Code != "CANCELED" {
		t.Fatalf("failure = %+v, want CANCELED", canceled.Failure)
	}
}

func TestCancelTerminal(t *testing.T) {
	runner := &scriptedRunner{result: agent.Result{Answer: "ok", Reason: agent.StopFinalAnswer}}
	m := newManager(t, testConfig(), runner)

	rec := startRun(t, m, "question")
	waitState(t, m, "acme", rec.ID, run.StateSucceeded)
	if err := m.Cancel("acme", rec.ID); !errors.Is(err, runmgr.ErrNotCancelable) {
		t.Fatalf("Cancel() error = %v, want ErrNotCancelable", err)
	}
}

func TestRunTimeout(t *testing.T) {
	cfg := testConfig()
	cfg.RunTimeout = 20 * time.Millisecond
	runner := &scriptedRunner{block: make(chan struct{})}
	m := newManager(t, cfg, runner)

	rec := startRun(t, m, "question")
	failed := waitState(t, m, "acme", rec.ID, run.StateFailed)
	if failed.Failure == nil || failed.Failure.Code != "TIMEOUT" {
		t.Fatalf("failure = %+v, want TIMEOUT", failed.Failure)
	}
}

func TestEventsReplay(t *testing.T) {
	runner := &scriptedRunner{
		result: agent.Result{Answer: "ok", Reason: agent.StopFinalAnswer},
		events: []agent.Event{
			{Kind: agent.EventStep, Step: 1},
			{Kind: agent.EventTool, Step: 1},
			{Kind: agent.EventStop, Step: 2},
		},
	}
	m := newManager(t, testConfig(), runner)

	rec := startRun(t, m, "question")
	waitState(t, m, "acme", rec.ID, run.StateSucceeded)

	ch, unsubscribe, err := m.Subscribe("acme", rec.ID, 1)
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	defer unsubscribe()
	var seqs []int64
	for ev := range ch {
		seqs = append(seqs, ev.Seq)
	}
	if len(seqs) != 2 || seqs[0] != 2 || seqs[1] != 3 {
		t.Fatalf("replayed seqs = %v, want [2 3]", seqs)
	}
}

func TestSubscribeLive(t *testing.T) {
	block := make(chan struct{})
	runner := &scriptedRunner{
		block:   block,
		started: make(chan struct{}, 1),
		events:  []agent.Event{{Kind: agent.EventStep, Step: 1}},
	}
	m := newManager(t, testConfig(), runner)

	rec := startRun(t, m, "question")
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not start")
	}
	ch, unsubscribe, err := m.Subscribe("acme", rec.ID, 0)
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	defer unsubscribe()

	select {
	case ev := <-ch:
		if ev.Seq != 1 || ev.Agent.Kind != agent.EventStep {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no live event")
	}
	close(block)
}

func TestCancelQueued(t *testing.T) {
	cfg := testConfig()
	cfg.MaxConcurrent = 1
	cfg.QueueSize = 4
	block := make(chan struct{})
	runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
	m := newManager(t, cfg, runner)

	startRun(t, m, "first")
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first run did not start")
	}
	second := startRun(t, m, "second")
	if err := m.Cancel("acme", second.ID); err != nil {
		t.Fatalf("Cancel() error = %v", err)
	}
	canceled := waitState(t, m, "acme", second.ID, run.StateCanceled)
	if canceled.Failure == nil || canceled.Failure.Code != "CANCELED" {
		t.Fatalf("failure = %+v, want CANCELED", canceled.Failure)
	}
	if calls := runner.snapshotCalls(); len(calls) != 1 {
		t.Fatalf("calls = %d, canceled queued run must not execute", len(calls))
	}
	close(block)
}

func TestSlowSubscriberDropped(t *testing.T) {
	cfg := testConfig()
	cfg.SubBuffer = 1
	block := make(chan struct{})
	emitAfter := make(chan struct{})
	emitted := make(chan struct{}, 1)
	runner := &scriptedRunner{
		block:     block,
		started:   make(chan struct{}, 1),
		emitAfter: emitAfter,
		emitted:   emitted,
		events: []agent.Event{
			{Kind: agent.EventStep, Step: 1},
			{Kind: agent.EventStep, Step: 2},
			{Kind: agent.EventStep, Step: 3},
		},
	}
	m := newManager(t, cfg, runner)

	rec := startRun(t, m, "question")
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not start")
	}
	ch, unsubscribe, err := m.Subscribe("acme", rec.ID, 0)
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	defer unsubscribe()
	close(emitAfter)
	select {
	case <-emitted:
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not emit")
	}
	// The drop only happens while the pipeline is full, so let the publisher
	// fill the unread buffer first. Draining immediately races it and can
	// deliver every event instead of dropping the subscriber.
	time.Sleep(20 * time.Millisecond)

	var received int
	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				// The exact count depends on how much buffering the stream
				// adds; what matters is that a non-reader is dropped instead
				// of blocking the publisher.
				if received < 1 {
					t.Fatal("subscriber was dropped before receiving anything")
				}
				close(block)
				return
			}
			received++
		case <-deadline:
			t.Fatal("slow subscriber channel was not closed")
		}
	}
}

func TestListPagination(t *testing.T) {
	cfg := testConfig()
	var tick int64
	cfg.Now = func() time.Time {
		tick++
		return time.Unix(0, tick)
	}
	runner := &scriptedRunner{result: agent.Result{Answer: "ok", Reason: agent.StopFinalAnswer}}
	m := newManager(t, cfg, runner)

	for i := 0; i < 5; i++ {
		rec := startRun(t, m, "question")
		waitState(t, m, "acme", rec.ID, run.StateSucceeded)
	}

	page, cursor := m.List(context.Background(), "acme", 2, "")
	if len(page) != 2 || cursor == "" {
		t.Fatalf("page 1 = %d items, cursor %q", len(page), cursor)
	}
	page2, cursor2 := m.List(context.Background(), "acme", 2, cursor)
	if len(page2) != 2 || cursor2 == "" {
		t.Fatalf("page 2 = %d items, cursor %q", len(page2), cursor2)
	}
	page3, cursor3 := m.List(context.Background(), "acme", 2, cursor2)
	if len(page3) != 1 || cursor3 != "" {
		t.Fatalf("page 3 = %d items, cursor %q", len(page3), cursor3)
	}
	if page[0].CreatedAt.Before(page2[0].CreatedAt) || page2[0].CreatedAt.Before(page3[0].CreatedAt) {
		t.Fatal("pages are not ordered newest first")
	}
}

func TestCloseCancelsAndRejects(t *testing.T) {
	runner := &scriptedRunner{block: make(chan struct{}), started: make(chan struct{}, 1)}
	m := newManager(t, testConfig(), runner)

	rec := startRun(t, m, "question")
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not start")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := m.Close(ctx); err == nil {
		t.Fatal("Close() error = nil, want timeout error")
	}
	if !m.Draining() {
		t.Fatal("Draining() = false after Close")
	}
	waitState(t, m, "acme", rec.ID, run.StateCanceled)

	if _, err := m.Start(context.Background(), runmgr.Request{TenantID: "acme", Question: "q"}); !errors.Is(err, runmgr.ErrClosed) {
		t.Fatalf("Start after Close error = %v, want ErrClosed", err)
	}
}

// TestRunStateAndEventsArePersisted checks the write-through: after the run
// finishes, the store holds the same terminal state and the same event order
// the live subscribers saw.
func TestRunStateAndEventsArePersisted(t *testing.T) {
	st := memory.New()
	runner := &scriptedRunner{
		result: agent.Result{Answer: "Orion", Steps: 2, Reason: agent.StopFinalAnswer, Duration: 5 * time.Millisecond},
		events: []agent.Event{
			{Kind: agent.EventStep, Step: 1, Thought: "look"},
			{Kind: agent.EventStop, Step: 2, StopReason: agent.StopFinalAnswer},
		},
	}
	m := newManagerWithStore(t, testConfig(), runner, st)

	rec := startRun(t, m, "question")
	waitState(t, m, "acme", rec.ID, run.StateSucceeded)

	stored, err := st.GetRun(context.Background(), "acme", rec.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if stored.State != run.StateSucceeded || stored.Answer != "Orion" || stored.Steps != 2 {
		t.Fatalf("stored run = %+v", stored)
	}
	if stored.StartedAt.IsZero() || stored.FinishedAt.IsZero() {
		t.Fatalf("stored run timestamps incomplete: %+v", stored)
	}

	events, err := st.Events(context.Background(), "acme", rec.ID, 0)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("stored events = %d, want 2", len(events))
	}
	for i, ev := range events {
		if ev.Seq != int64(i+1) {
			t.Fatalf("event %d has seq %d, want %d", i, ev.Seq, i+1)
		}
	}
	if events[1].Kind != string(agent.EventStop) || events[1].StopReason != string(agent.StopFinalAnswer) {
		t.Fatalf("stop event = %+v", events[1])
	}
}

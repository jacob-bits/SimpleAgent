// Package runmgr owns the lifecycle of managed runs: admission, execution,
// event fan-out, cancellation and shutdown. It depends on the agent through a
// small Runner interface so tests can script behavior.
package runmgr

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"simpleagent/internal/agent"
	"simpleagent/internal/run"
	"simpleagent/internal/store"
)

var (
	ErrQueueFull     = errors.New("runmgr: queue is full")
	ErrNotFound      = errors.New("runmgr: run not found")
	ErrNotCancelable = errors.New("runmgr: run is already terminal")
	ErrUnknownTenant = errors.New("runmgr: unknown tenant")
	ErrEmptyQuestion = errors.New("runmgr: question is empty")
	ErrClosed        = errors.New("runmgr: manager is closed")
)

// Runner is the minimal Agent dependency: one run in, one result out.
type Runner interface {
	RunWith(ctx context.Context, rc agent.RunContext, question string) (agent.Result, error)
}

// TenantPolicy is the per-tenant execution policy.
type TenantPolicy struct {
	AllowedRoots []string
}

// Request is one submitted run.
type Request struct {
	Principal run.Principal
	TenantID  string
	Question  string
}

// Failure is the terminal, client-facing failure of a run.
type Failure struct {
	Code    string
	Message string
}

// Record is the immutable snapshot of one run.
type Record struct {
	ID         string
	TenantID   string
	State      run.State
	Question   string
	Principal  run.Principal
	CreatedAt  time.Time
	StartedAt  time.Time
	FinishedAt time.Time
	Result     agent.Result
	Failure    *Failure
}

// Event is one fan-out event with its per-run sequence number.
type Event struct {
	Seq   int64
	Time  time.Time
	Agent agent.Event
}

// Config configures a Manager.
type Config struct {
	MaxConcurrent int
	QueueSize     int
	RunTimeout    time.Duration
	EventBuffer   int
	SubBuffer     int
	Tenants       map[string]TenantPolicy
	Now           func() time.Time
	// Store persists runs and their events. Required.
	Store store.Store
	// Logger receives store failures; nil means slog.Default.
	Logger *slog.Logger
}

type record struct {
	mu sync.Mutex
	Record
	events       []Event
	subs         map[chan Event]struct{}
	cancel       context.CancelFunc
	cancelReason string
}

// Manager is concurrency-safe.
type Manager struct {
	cfg        Config
	runner     Runner
	store      store.Store
	logger     *slog.Logger
	now        func() time.Time
	baseCtx    context.Context
	baseCancel context.CancelFunc
	queue      chan *record
	wg         sync.WaitGroup

	mu     sync.Mutex
	runs   map[string]*record
	closed bool
}

// New starts the worker pool and returns a ready Manager.
func New(cfg Config, runner Runner, st store.Store) (*Manager, error) {
	if runner == nil {
		return nil, errors.New("runmgr: runner is nil")
	}
	if st == nil {
		return nil, errors.New("runmgr: store is nil")
	}
	if cfg.MaxConcurrent <= 0 {
		return nil, errors.New("runmgr: max_concurrent must be > 0")
	}
	if cfg.QueueSize < 0 {
		return nil, errors.New("runmgr: queue size must be >= 0")
	}
	if cfg.RunTimeout <= 0 {
		cfg.RunTimeout = 120 * time.Second
	}
	if cfg.EventBuffer <= 0 {
		cfg.EventBuffer = 256
	}
	if cfg.SubBuffer <= 0 {
		cfg.SubBuffer = 64
	}
	if len(cfg.Tenants) == 0 {
		return nil, errors.New("runmgr: at least one tenant is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	ctx, cancel := context.WithCancel(context.Background())
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	m := &Manager{
		cfg:        cfg,
		runner:     runner,
		store:      st,
		logger:     logger,
		now:        cfg.Now,
		baseCtx:    ctx,
		baseCancel: cancel,
		queue:      make(chan *record, cfg.QueueSize),
		runs:       make(map[string]*record),
	}
	m.wg.Add(cfg.MaxConcurrent)
	for i := 0; i < cfg.MaxConcurrent; i++ {
		go m.worker()
	}
	return m, nil
}

// Start validates and queues one run.
func (m *Manager) Start(ctx context.Context, req Request) (*Record, error) {
	if m == nil {
		return nil, ErrClosed
	}
	if strings.TrimSpace(req.Question) == "" {
		return nil, ErrEmptyQuestion
	}
	if _, ok := m.cfg.Tenants[req.TenantID]; !ok {
		return nil, ErrUnknownTenant
	}
	id, err := run.NewID()
	if err != nil {
		return nil, err
	}

	rec := &record{
		Record: Record{
			ID:        id,
			TenantID:  req.TenantID,
			State:     run.StateQueued,
			Question:  req.Question,
			Principal: req.Principal,
			CreatedAt: m.now(),
		},
		subs: make(map[chan Event]struct{}),
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	if _, err := m.store.CreateRun(ctx, store.NewRun{
		ID:        rec.ID,
		TenantID:  rec.TenantID,
		Principal: rec.Principal,
		Question:  rec.Question,
		CreatedAt: rec.CreatedAt,
	}); err != nil {
		return nil, err
	}
	m.runs[id] = rec
	select {
	case m.queue <- rec:
		return rec.snapshot(), nil
	case <-ctx.Done():
		m.abandon(rec, ctx.Err())
		return nil, ctx.Err()
	default:
		m.abandon(rec, ErrQueueFull)
		return nil, ErrQueueFull
	}
}

// abandon removes a run that never made it into the queue. The row is closed
// as canceled instead of left queued, because nothing will ever run it.
func (m *Manager) abandon(rec *record, cause error) {
	delete(m.runs, rec.ID)
	out := store.Outcome{
		State:      run.StateCanceled,
		Failure:    &store.Failure{Code: "CANCELED", Message: "run was not queued: " + cause.Error()},
		FinishedAt: m.now(),
	}
	if err := m.store.FinishRun(m.baseCtx, rec.ID, out); err != nil {
		m.logger.Error("runmgr: abandon run", "run_id", rec.ID, "error", err)
	}
}

// Get returns a snapshot of one run, scoped to its tenant.
func (m *Manager) Get(tenantID, id string) (*Record, bool) {
	rec, ok := m.lookup(tenantID, id)
	if !ok {
		return nil, false
	}
	return rec.snapshot(), true
}

// List returns runs of one tenant, newest first. cursor is the last ID of the
// previous page; an empty cursor starts at the beginning.
func (m *Manager) List(tenantID string, limit int, cursor string) ([]*Record, string) {
	if limit <= 0 {
		limit = 50
	}
	m.mu.Lock()
	recs := make([]*record, 0, len(m.runs))
	for _, rec := range m.runs {
		if rec.TenantID == tenantID {
			recs = append(recs, rec)
		}
	}
	m.mu.Unlock()

	snaps := make([]*Record, 0, len(recs))
	for _, rec := range recs {
		snaps = append(snaps, rec.snapshot())
	}
	sort.Slice(snaps, func(i, j int) bool {
		if snaps[i].CreatedAt.Equal(snaps[j].CreatedAt) {
			return snaps[i].ID > snaps[j].ID
		}
		return snaps[i].CreatedAt.After(snaps[j].CreatedAt)
	})

	start := 0
	if cursor != "" {
		for i, snap := range snaps {
			if snap.ID == cursor {
				start = i + 1
				break
			}
		}
	}
	end := start + limit
	if end > len(snaps) {
		end = len(snaps)
	}
	page := snaps[start:end]
	next := ""
	if end < len(snaps) && len(page) > 0 {
		next = page[len(page)-1].ID
	}
	return page, next
}

// Cancel asks a queued or running run to stop. Terminal runs return
// ErrNotCancelable.
func (m *Manager) Cancel(tenantID, id string) error {
	rec, ok := m.lookup(tenantID, id)
	if !ok {
		return ErrNotFound
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.State.Terminal() {
		return ErrNotCancelable
	}
	rec.cancelReason = "client"
	if rec.cancel != nil {
		rec.cancel()
		return nil
	}
	// Still queued: mark it terminal now; the worker skips canceled records.
	rec.State = run.StateCanceled
	rec.FinishedAt = m.now()
	rec.Failure = &Failure{Code: "CANCELED", Message: "run canceled"}
	out := store.Outcome{
		State:      run.StateCanceled,
		Failure:    &store.Failure{Code: "CANCELED", Message: "run canceled"},
		FinishedAt: rec.FinishedAt,
	}
	if err := m.store.FinishRun(m.baseCtx, rec.ID, out); err != nil {
		m.logger.Error("runmgr: cancel queued run", "run_id", rec.ID, "error", err)
	}
	m.closeSubsLocked(rec)
	return nil
}

// Subscribe replays buffered events after afterSeq and then streams live ones.
// The channel closes when the run reaches a terminal state or the subscriber
// falls too far behind.
func (m *Manager) Subscribe(tenantID, id string, afterSeq int64) (<-chan Event, func(), error) {
	rec, ok := m.lookup(tenantID, id)
	if !ok {
		return nil, nil, ErrNotFound
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()

	backlog := make([]Event, 0, len(rec.events))
	for _, ev := range rec.events {
		if ev.Seq > afterSeq {
			backlog = append(backlog, ev)
		}
	}
	ch := make(chan Event, len(backlog)+m.cfg.SubBuffer)
	for _, ev := range backlog {
		ch <- ev
	}
	if rec.State.Terminal() {
		close(ch)
		return ch, func() {}, nil
	}
	rec.subs[ch] = struct{}{}
	unsubscribe := func() {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if _, ok := rec.subs[ch]; ok {
			delete(rec.subs, ch)
			close(ch)
		}
	}
	return ch, unsubscribe, nil
}

// Close stops intake and waits for in-flight runs, cancelling them when ctx
// expires.
func (m *Manager) Close(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.queue)
	}
	m.mu.Unlock()

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()

	var err error
	select {
	case <-done:
	case <-ctx.Done():
		err = ctx.Err()
		m.baseCancel()
		<-done
	}
	m.baseCancel()
	return err
}

// Draining reports whether Close has been called.
func (m *Manager) Draining() bool {
	if m == nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

func (m *Manager) worker() {
	defer m.wg.Done()
	for rec := range m.queue {
		m.execute(rec)
	}
}

func (m *Manager) execute(rec *record) {
	rec.mu.Lock()
	if rec.State.Terminal() {
		rec.mu.Unlock()
		return
	}
	rec.State = run.StateRunning
	rec.StartedAt = m.now()
	deadline := rec.StartedAt.Add(m.cfg.RunTimeout)
	policy := m.cfg.Tenants[rec.TenantID]
	spec := run.Spec{
		AllowedRoots: append([]string(nil), policy.AllowedRoots...),
		Deadline:     deadline,
	}
	ctx, cancel := context.WithDeadline(m.baseCtx, deadline)
	rec.cancel = cancel
	rc := agent.RunContext{
		Context: run.Context{
			RunID:     rec.ID,
			Principal: rec.Principal,
			Spec:      spec,
		},
		Events: func(ev agent.Event) { m.publish(rec, ev) },
	}
	started := rec.StartedAt
	rec.mu.Unlock()

	if err := m.store.StartRun(m.baseCtx, rec.ID, started); err != nil {
		m.logger.Error("runmgr: start run", "run_id", rec.ID, "error", err)
	}
	res, err := m.runner.RunWith(ctx, rc, rec.Question)
	m.finish(rec, res, err)
	cancel()
}

func (m *Manager) finish(rec *record, res agent.Result, err error) {
	rec.mu.Lock()
	defer rec.mu.Unlock()

	rec.FinishedAt = m.now()
	rec.Result = res
	rec.cancel = nil
	switch {
	case err == nil:
		rec.State = run.StateSucceeded
	case errors.Is(err, context.Canceled):
		rec.State = run.StateCanceled
		rec.Failure = &Failure{Code: "CANCELED", Message: "run canceled"}
	case errors.Is(err, context.DeadlineExceeded):
		rec.State = run.StateFailed
		rec.Failure = &Failure{Code: "TIMEOUT", Message: "run timed out"}
	default:
		rec.State = run.StateFailed
		rec.Failure = &Failure{Code: failureCode(res.Reason), Message: err.Error()}
	}
	if serr := m.store.FinishRun(m.baseCtx, rec.ID, outcomeOf(rec)); serr != nil {
		m.logger.Error("runmgr: finish run", "run_id", rec.ID, "error", serr)
	}
	m.closeSubsLocked(rec)
}

func (m *Manager) publish(rec *record, ev agent.Event) {
	// The store owns the sequence numbers, so a replay from the database and a
	// live subscriber see the same ids.
	seq, err := m.store.AppendEvent(m.baseCtx, rec.ID, storeEvent(ev))
	if err != nil {
		// Losing an event breaks replay. Drop it loudly instead of inventing a
		// sequence number the store never assigned.
		m.logger.Error("runmgr: append event", "run_id", rec.ID, "error", err)
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	out := Event{Seq: seq, Time: m.now(), Agent: ev}
	rec.events = append(rec.events, out)
	if len(rec.events) > m.cfg.EventBuffer {
		rec.events = append([]Event(nil), rec.events[len(rec.events)-m.cfg.EventBuffer:]...)
	}
	for ch := range rec.subs {
		select {
		case ch <- out:
		default:
			delete(rec.subs, ch)
			close(ch)
		}
	}
}

func (m *Manager) closeSubsLocked(rec *record) {
	for ch := range rec.subs {
		delete(rec.subs, ch)
		close(ch)
	}
}

func (m *Manager) lookup(tenantID, id string) (*record, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.runs[id]
	if !ok || rec.TenantID != tenantID {
		return nil, false
	}
	return rec, true
}

func (r *record) snapshot() *Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.Record
	if r.Failure != nil {
		failure := *r.Failure
		out.Failure = &failure
	}
	return &out
}

// storeEvent flattens one trace event for persistence; the store never sees
// agent.Event, so a database row is plain JSON.
func storeEvent(ev agent.Event) store.Event {
	out := store.Event{
		Kind:        string(ev.Kind),
		Step:        ev.Step,
		Thought:     ev.Thought,
		Action:      ev.Action,
		ActionInput: ev.ActionInput,
		Final:       ev.Final,
		Status:      ev.Status,
		Observation: ev.Observation,
		Control:     ev.Control,
		StopReason:  string(ev.StopReason),
	}
	if ev.Err != nil {
		out.Error = ev.Err.Error()
	}
	return out
}

// outcomeOf maps the live record onto the persisted terminal state.
func outcomeOf(rec *record) store.Outcome {
	out := store.Outcome{
		State:      rec.State,
		Answer:     rec.Result.Answer,
		StopReason: string(rec.Result.Reason),
		Steps:      rec.Result.Steps,
		Duration:   rec.Result.Duration,
		FinishedAt: rec.FinishedAt,
	}
	if rec.Failure != nil {
		out.Failure = &store.Failure{Code: rec.Failure.Code, Message: rec.Failure.Message}
	}
	return out
}

func failureCode(reason agent.StopReason) string {
	switch reason {
	case agent.StopLLMError:
		return "LLM_ERROR"
	case agent.StopInvalidOutput:
		return "INVALID_RESPONSE"
	case agent.StopTimeout:
		return "TIMEOUT"
	case agent.StopCanceled:
		return "CANCELED"
	case agent.StopHistoryBudget:
		return "CONTEXT_BUDGET"
	default:
		return "AGENT_LIMIT"
	}
}

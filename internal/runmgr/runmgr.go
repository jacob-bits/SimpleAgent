// Package runmgr owns the lifecycle of managed runs: admission, execution,
// event fan-out, cancellation and shutdown. It depends on the agent through a
// small Runner interface so tests can script behavior.
package runmgr

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"simpleagent/internal/agent"
	"simpleagent/internal/llm"
	"simpleagent/internal/metrics"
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
	// ErrStoreUnavailable wraps a store failure the client is waiting on, so
	// the API can answer 503 instead of blaming the request.
	ErrStoreUnavailable = errors.New("runmgr: store is unavailable")
)

// storeFailure marks a store error as an availability problem while keeping
// the original error in the chain for the logs.
func storeFailure(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
}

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
	// SweptAt is set once retention removed the run's events and prose.
	SweptAt time.Time
	Result  agent.Result
	Failure *Failure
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
	// PollInterval is how long an idle worker waits before polling the queue
	// again. Default 500ms.
	PollInterval time.Duration
	// Heartbeat is how often running runs refresh their lease. Default 10s.
	Heartbeat time.Duration
	// QueueTTL bounds how long a run may wait in the queue before it is closed
	// instead of executed. Default 10m.
	QueueTTL time.Duration
	// StaleAfter is how old a lease may be before the reaper closes the run as
	// interrupted. Default 3 * Heartbeat.
	StaleAfter time.Duration
	// ReapInterval is how often the reaper runs. Default Heartbeat.
	ReapInterval time.Duration
	// Metrics receives the run, queue and store signals. Nil disables
	// instrumentation and the queue sampler.
	Metrics *metrics.Metrics
	// SweepRetention is how old a finished run must be before the sweeper
	// removes its events and prose. Zero disables sweeping.
	SweepRetention time.Duration
	// SweepInterval is how often the sweeper runs. Default one hour.
	SweepInterval time.Duration
}

type record struct {
	mu sync.Mutex
	Record
	subs         map[chan Event]struct{}
	cancel       context.CancelFunc
	cancelReason string
}

// Manager is concurrency-safe.
type Manager struct {
	cfg        Config
	runner     Runner
	store      store.Store
	metrics    *metrics.Metrics
	logger     *slog.Logger
	now        func() time.Time
	baseCtx    context.Context
	baseCancel context.CancelFunc
	workerID   string
	wake       chan struct{}
	stop       chan struct{}
	wg         sync.WaitGroup

	mu     sync.Mutex
	runs   map[string]*record
	queued int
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
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 500 * time.Millisecond
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = 10 * time.Second
	}
	if cfg.QueueTTL <= 0 {
		cfg.QueueTTL = 10 * time.Minute
	}
	if cfg.StaleAfter <= 0 {
		cfg.StaleAfter = 3 * cfg.Heartbeat
	}
	if cfg.ReapInterval <= 0 {
		cfg.ReapInterval = cfg.Heartbeat
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = time.Hour
	}

	ctx, cancel := context.WithCancel(context.Background())
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	// Every store failure is one bounded counter increment; the wrapper keeps
	// the reporting in one place instead of at each call site.
	st = store.Observe(st, cfg.Metrics)
	// Reconcile the admission counter with the rows a previous process left
	// behind; from here on the counter is the source of truth for this process.
	queued, err := st.CountQueued(ctx)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("runmgr: count queued: %w", err)
	}
	workerID, err := run.NewID()
	if err != nil {
		cancel()
		return nil, err
	}
	m := &Manager{
		cfg:        cfg,
		runner:     runner,
		store:      st,
		metrics:    cfg.Metrics,
		logger:     logger,
		now:        cfg.Now,
		baseCtx:    ctx,
		baseCancel: cancel,
		workerID:   workerID,
		wake:       make(chan struct{}, 1),
		stop:       make(chan struct{}),
		runs:       make(map[string]*record),
		queued:     queued,
	}
	m.wg.Add(cfg.MaxConcurrent + 2)
	for i := 0; i < cfg.MaxConcurrent; i++ {
		go m.worker()
	}
	go m.heartbeatLoop()
	go m.reaperLoop()
	if cfg.Metrics != nil {
		m.wg.Add(1)
		go m.statsLoop()
		m.metrics.QueueDepth(queued)
	}
	if cfg.SweepRetention > 0 {
		m.wg.Add(1)
		go m.sweepLoop()
	}
	logger.Info("runmgr: ready", "worker_id", workerID, "queued", queued)
	return m, nil
}

// Start validates and creates one run, then wakes an idle worker to claim it.
func (m *Manager) Start(ctx context.Context, req Request) (*Record, error) {
	rec, _, err := m.StartKeyed(ctx, req, "", "")
	return rec, err
}

// StartKeyed is Start with an idempotency key. Repeated requests with the same
// key and hash return the original run and replayed=true; a different hash
// returns store.ErrIdempotencyConflict.
func (m *Manager) StartKeyed(ctx context.Context, req Request, key, hash string) (*Record, bool, error) {
	if m == nil {
		return nil, false, ErrClosed
	}
	if strings.TrimSpace(req.Question) == "" {
		m.metrics.AdmissionRejected("empty_question")
		return nil, false, ErrEmptyQuestion
	}
	if _, ok := m.cfg.Tenants[req.TenantID]; !ok {
		m.metrics.AdmissionRejected("unknown_tenant")
		return nil, false, ErrUnknownTenant
	}
	if err := m.reserve(); err != nil {
		m.metrics.AdmissionRejected(rejectionReason(err))
		return nil, false, err
	}

	id, err := run.NewID()
	if err != nil {
		m.release()
		return nil, false, err
	}
	now := m.now()
	rec := &record{
		Record: Record{
			ID:        id,
			TenantID:  req.TenantID,
			State:     run.StateQueued,
			Question:  req.Question,
			Principal: req.Principal,
			CreatedAt: now,
		},
		subs: make(map[chan Event]struct{}),
	}
	created, replayed, err := m.store.CreateRun(ctx, store.NewRun{
		ID:             rec.ID,
		TenantID:       rec.TenantID,
		Principal:      rec.Principal,
		Question:       rec.Question,
		CreatedAt:      rec.CreatedAt,
		Deadline:       now.Add(m.cfg.QueueTTL),
		IdempotencyKey: key,
		RequestHash:    hash,
	})
	if err != nil {
		m.release()
		if errors.Is(err, store.ErrIdempotencyConflict) || errors.Is(err, store.ErrConflict) {
			return nil, false, err
		}
		return nil, false, storeFailure(err)
	}
	if replayed {
		// The original run already occupies (or occupied) an admission slot.
		m.release()
		return recordFromStore(created), true, nil
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.release()
		if _, cerr := m.store.CancelQueued(context.WithoutCancel(ctx), req.TenantID, rec.ID); cerr != nil {
			m.logger.Error("runmgr: close rejected run", "run_id", rec.ID, "error", cerr)
		}
		return nil, false, ErrClosed
	}
	m.runs[id] = rec
	m.mu.Unlock()
	m.notify()
	return rec.snapshot(), false, nil
}

// rejectionReason maps an admission error to the bounded metric label.
func rejectionReason(err error) string {
	switch {
	case errors.Is(err, ErrQueueFull):
		return "queue_full"
	case errors.Is(err, ErrClosed):
		return "closed"
	default:
		return "other"
	}
}

// reserve takes one admission slot or reports why it cannot.
func (m *Manager) reserve() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	if m.queued >= m.cfg.QueueSize {
		return ErrQueueFull
	}
	m.queued++
	return nil
}

// release returns an admission slot: the run was claimed or closed.
func (m *Manager) release() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.queued > 0 {
		m.queued--
	}
}

// notify wakes one idle worker after a run is queued.
func (m *Manager) notify() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// claim takes the oldest queued run from the store. An expired run is closed
// instead of executed, so a long outage never starts stale work.
func (m *Manager) claim() (*record, bool, error) {
	claimed, ok, err := m.store.Claim(m.baseCtx, m.workerID)
	if err != nil || !ok {
		return nil, false, err
	}
	m.release()
	if !claimed.Deadline.IsZero() && m.now().After(claimed.Deadline) {
		m.expire(claimed)
		return nil, false, nil
	}

	m.mu.Lock()
	rec, ok := m.runs[claimed.ID]
	if !ok {
		rec = &record{Record: *recordFromStore(claimed), subs: make(map[chan Event]struct{})}
		m.runs[claimed.ID] = rec
	}
	rec.mu.Lock()
	rec.State = run.StateRunning
	rec.StartedAt = claimed.StartedAt
	rec.mu.Unlock()
	m.mu.Unlock()
	return rec, true, nil
}

// expire closes a run that waited past its queue deadline.
func (m *Manager) expire(r store.Run) {
	now := m.now()
	if _, err := m.store.AppendEvent(m.baseCtx, r.ID, store.Event{
		Kind:       "stop",
		StopReason: "expired",
		Error:      "run expired in the queue",
	}); err != nil {
		m.logger.Error("runmgr: expire event", "run_id", r.ID, "error", err)
	}
	out := store.Outcome{
		State:      run.StateFailed,
		Failure:    &store.Failure{Code: "EXPIRED", Message: "run expired in the queue"},
		FinishedAt: now,
	}
	if err := m.store.FinishRun(m.baseCtx, r.ID, out); err != nil {
		m.logger.Error("runmgr: expire run", "run_id", r.ID, "error", err)
	}
}

// Get returns one run, scoped to its tenant. The store is authoritative, so a
// run created by a previous process is visible too.
func (m *Manager) Get(ctx context.Context, tenantID, id string) (*Record, bool) {
	if m == nil {
		return nil, false
	}
	stored, err := m.store.GetRun(ctx, tenantID, id)
	if err != nil {
		return nil, false
	}
	return recordFromStore(stored), true
}

// List returns runs of one tenant, newest first. cursor is the last ID of the
// previous page; an empty cursor starts at the beginning.
func (m *Manager) List(ctx context.Context, tenantID string, limit int, cursor string) ([]*Record, string) {
	if m == nil {
		return nil, ""
	}
	rows, next, err := m.store.ListRuns(ctx, tenantID, store.ListQuery{Limit: limit, Cursor: cursor})
	if err != nil {
		m.logger.Error("runmgr: list runs", "error", err)
		return nil, ""
	}
	out := make([]*Record, 0, len(rows))
	for _, row := range rows {
		out = append(out, recordFromStore(row))
	}
	return out, next
}

// recordFromStore maps the persisted shape back to a snapshot.
func recordFromStore(r store.Run) *Record {
	rec := &Record{
		ID:         r.ID,
		TenantID:   r.TenantID,
		State:      r.State,
		Question:   r.Question,
		Principal:  r.Principal,
		CreatedAt:  r.CreatedAt,
		StartedAt:  r.StartedAt,
		FinishedAt: r.FinishedAt,
		SweptAt:    r.SweptAt,
	}
	rec.Result = agent.Result{
		Answer:   r.Answer,
		Reason:   agent.StopReason(r.StopReason),
		Steps:    r.Steps,
		Duration: r.Duration,
		Usage: llm.Usage{
			PromptTokens:          r.Usage.Prompt,
			CompletionTokens:      r.Usage.Completion,
			TotalTokens:           r.Usage.Total,
			PromptCacheHitTokens:  r.Usage.CacheHit,
			PromptCacheMissTokens: r.Usage.CacheMiss,
		},
	}
	if r.Failure != nil {
		rec.Failure = &Failure{Code: r.Failure.Code, Message: r.Failure.Message}
	}
	return rec
}

// Cancel asks a queued or running run to stop. Terminal runs return
// ErrNotCancelable.
func (m *Manager) Cancel(tenantID, id string) error {
	ctx := context.WithoutCancel(m.baseCtx)

	// A local record tells us whether the run is being executed here.
	if rec, ok := m.lookup(tenantID, id); ok {
		rec.mu.Lock()
		if rec.State.Terminal() {
			rec.mu.Unlock()
			return ErrNotCancelable
		}
		if rec.cancel != nil {
			rec.cancelReason = "client"
			rec.cancel()
			rec.mu.Unlock()
			return nil
		}
		rec.mu.Unlock()
	}

	// Still queued in the store: the conditional update decides the race with
	// a concurrent claim, and only a real transition frees the admission slot.
	done, err := m.store.CancelQueued(ctx, tenantID, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return storeFailure(err)
	}
	if done {
		m.release()
		if rec, ok := m.lookup(tenantID, id); ok {
			rec.mu.Lock()
			rec.State = run.StateCanceled
			rec.FinishedAt = m.now()
			rec.Failure = &Failure{Code: "CANCELED", Message: "run canceled"}
			m.closeSubsLocked(rec)
			rec.mu.Unlock()
		}
		return nil
	}

	// It was claimed between the two steps; cancel the local execution.
	if rec, ok := m.lookup(tenantID, id); ok {
		rec.mu.Lock()
		if rec.cancel != nil {
			rec.cancelReason = "client"
			rec.cancel()
			rec.mu.Unlock()
			return nil
		}
		terminal := rec.State.Terminal()
		rec.mu.Unlock()
		if terminal {
			return ErrNotCancelable
		}
	}
	if _, err := m.store.GetRun(ctx, tenantID, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return storeFailure(err)
	}
	return ErrNotCancelable
}

// Subscribe replays the run's events from the store after afterSeq and then
// streams live ones. The live subscription is registered before the backlog is
// read, so nothing published in between is lost; events already in the backlog
// are dropped by sequence number. The channel closes when the run reaches a
// terminal state or the subscriber falls too far behind.
func (m *Manager) Subscribe(tenantID, id string, afterSeq int64) (<-chan Event, func(), error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(m.baseCtx), 2*time.Second)
	defer cancel()
	stored, err := m.store.GetRun(ctx, tenantID, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, err
	}
	rec := m.recordFor(stored)

	live := make(chan Event, m.cfg.SubBuffer)
	rec.mu.Lock()
	terminal := rec.State.Terminal()
	if !terminal {
		rec.subs[live] = struct{}{}
	}
	rec.mu.Unlock()

	backlog, err := m.store.Events(ctx, tenantID, id, afterSeq)
	if err != nil {
		if !terminal {
			rec.mu.Lock()
			delete(rec.subs, live)
			rec.mu.Unlock()
			close(live)
		}
		return nil, nil, err
	}

	out := make(chan Event, len(backlog)+m.cfg.SubBuffer)
	last := afterSeq
	for _, ev := range backlog {
		out <- Event{Seq: ev.Seq, Time: ev.At, Agent: agentEvent(ev)}
		if ev.Seq > last {
			last = ev.Seq
		}
	}
	if terminal {
		close(out)
		return out, func() {}, nil
	}

	go func() {
		defer close(out)
		// A subscriber that stops reading is dropped instead of blocking the
		// publisher; publish then stops fanning out when its buffer fills.
		defer func() {
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if _, ok := rec.subs[live]; ok {
				delete(rec.subs, live)
				close(live)
			}
		}()
		for ev := range live {
			if ev.Seq <= last {
				continue
			}
			select {
			case out <- ev:
			default:
				return
			}
		}
	}()
	unsubscribe := func() {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if _, ok := rec.subs[live]; ok {
			delete(rec.subs, live)
			close(live)
		}
	}
	return out, unsubscribe, nil
}

// recordFor returns the local record for a stored run, creating a placeholder
// for runs this process did not create (for example after a restart).
func (m *Manager) recordFor(r store.Run) *record {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec, ok := m.runs[r.ID]; ok {
		return rec
	}
	rec := &record{Record: *recordFromStore(r), subs: make(map[chan Event]struct{})}
	m.runs[r.ID] = rec
	return rec
}

// agentEvent turns a persisted event back into the live shape.
func agentEvent(rec store.RecordedEvent) agent.Event {
	out := agent.Event{
		Kind:        agent.EventKind(rec.Kind),
		Step:        rec.Step,
		Thought:     rec.Thought,
		Action:      rec.Action,
		ActionInput: rec.ActionInput,
		Final:       rec.Final,
		Status:      rec.Status,
		Observation: rec.Observation,
		Control:     rec.Control,
		StopReason:  agent.StopReason(rec.StopReason),
	}
	if rec.Error != "" {
		out.Err = errors.New(rec.Error)
	}
	return out
}

// Close stops intake and waits for in-flight runs, cancelling them when ctx
// expires. Runs still queued stay queued: the next process claims them.
func (m *Manager) Close(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.stop)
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
	for {
		select {
		case <-m.stop:
			return
		default:
		}
		rec, ok, err := m.claim()
		if err != nil {
			m.logger.Error("runmgr: claim", "error", err)
			if !m.wait(m.cfg.PollInterval) {
				return
			}
			continue
		}
		if !ok {
			if !m.wait(m.cfg.PollInterval) {
				return
			}
			continue
		}
		m.execute(rec)
	}
}

// wait sleeps for d unless a run is queued or shutdown starts.
func (m *Manager) wait(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-m.stop:
		return false
	case <-m.wake:
		return true
	case <-timer.C:
		return true
	}
}

// heartbeatLoop refreshes the lease of every locally running run.
func (m *Manager) heartbeatLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(m.cfg.Heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-ticker.C:
			m.heartbeat()
		}
	}
}

// sweepLoop applies the retention policy on a timer. Sweeping is best effort:
// a failed pass is logged and the next tick retries, because nothing in the
// request path depends on it.
func (m *Manager) sweepLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(m.cfg.SweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-ticker.C:
			m.sweep()
		}
	}
}

func (m *Manager) sweep() {
	before := m.now().Add(-m.cfg.SweepRetention)
	swept, err := m.store.Sweep(m.baseCtx, before)
	if err != nil {
		m.logger.Error("runmgr: sweep", "error", err)
		return
	}
	if swept > 0 {
		m.logger.Info("runmgr: swept expired runs", "count", swept)
	}
}

// statsLoop samples the store queue so the depth and age gauges stay current
// even while every worker is busy: the claim loop only runs when a worker is
// free, which is exactly when the queue is empty.
func (m *Manager) statsLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(m.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-ticker.C:
			m.sampleQueue()
		}
	}
}

func (m *Manager) sampleQueue() {
	ctx := context.WithoutCancel(m.baseCtx)
	depth, err := m.store.CountQueued(ctx)
	if err != nil {
		m.logger.Warn("runmgr: count queued", "error", err)
		return
	}
	m.metrics.QueueDepth(depth)
	oldest, ok, err := m.store.OldestQueued(ctx)
	if err != nil {
		m.logger.Warn("runmgr: oldest queued", "error", err)
		return
	}
	if !ok {
		m.metrics.QueueOldest(0)
		return
	}
	m.metrics.QueueOldest(m.now().Sub(oldest))
}

// Ready reports whether the manager can reach its store. /readyz turns a dead
// database into a failed probe instead of a failed request.
func (m *Manager) Ready(ctx context.Context) error {
	if m == nil {
		return ErrClosed
	}
	return m.store.Ping(ctx)
}

// reaperLoop closes runs whose worker stopped heartbeating.
func (m *Manager) reaperLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(m.cfg.ReapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-ticker.C:
			reaped, err := m.store.Reap(m.baseCtx, m.cfg.StaleAfter)
			if err != nil {
				m.logger.Error("runmgr: reap", "error", err)
				continue
			}
			if reaped > 0 {
				m.metrics.RunsInterrupted(reaped)
				m.logger.Warn("runmgr: interrupted runs", "count", reaped)
			}
		}
	}
}

func (m *Manager) heartbeat() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.runs))
	for id, rec := range m.runs {
		rec.mu.Lock()
		if rec.State == run.StateRunning {
			ids = append(ids, id)
		}
		rec.mu.Unlock()
	}
	m.mu.Unlock()
	ctx := context.WithoutCancel(m.baseCtx)
	for _, id := range ids {
		if err := m.store.Heartbeat(ctx, id, m.workerID); err != nil {
			m.logger.Warn("runmgr: heartbeat", "run_id", id, "error", err)
		}
	}
}

func (m *Manager) execute(rec *record) {
	rec.mu.Lock()
	if rec.State.Terminal() {
		rec.mu.Unlock()
		return
	}
	m.metrics.Inflight(1)
	defer m.metrics.Inflight(-1)
	if rec.StartedAt.IsZero() {
		rec.StartedAt = m.now()
	}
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
	rec.mu.Unlock()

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
		// Another path (the reaper) may have closed the run first. The store
		// wins: adopt its terminal state so GET and the live record agree.
		if errors.Is(serr, store.ErrConflict) {
			if stored, gerr := m.store.GetRun(m.baseCtx, rec.TenantID, rec.ID); gerr == nil {
				rec.State = stored.State
				rec.FinishedAt = stored.FinishedAt
				rec.Failure = nil
				if stored.Failure != nil {
					rec.Failure = &Failure{Code: stored.Failure.Code, Message: stored.Failure.Message}
				}
				m.closeSubsLocked(rec)
				return
			}
		}
		m.logger.Error("runmgr: finish run", "run_id", rec.ID, "error", serr)
	} else {
		// Only the transition that actually landed is a finished run; a
		// rejected one was already counted by whoever closed it first.
		m.metrics.RunFinished(string(rec.State), rec.FinishedAt.Sub(rec.StartedAt), rec.Result.Steps)
		m.metrics.Tokens(res.Usage.PromptTokens, res.Usage.CompletionTokens)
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
		Usage: store.Usage{
			Prompt:     rec.Result.Usage.PromptTokens,
			Completion: rec.Result.Usage.CompletionTokens,
			Total:      rec.Result.Usage.TotalTokens,
			CacheHit:   rec.Result.Usage.PromptCacheHitTokens,
			CacheMiss:  rec.Result.Usage.PromptCacheMissTokens,
		},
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

// Package memory is the in-process store.Store. It backs tests and, until a
// database is configured, the dev-local server.
package memory

import (
	"context"
	"sort"
	"sync"
	"time"

	"simpleagent/internal/run"
	"simpleagent/internal/store"
)

// Store is concurrency-safe.
type lease struct {
	workerID string
	at       time.Time
}

type Store struct {
	mu     sync.Mutex
	now    func() time.Time
	runs   map[string]*store.Run
	events map[string][]store.RecordedEvent
	ledger map[string][]store.LedgerEntry
	leases map[string]lease
	idem   map[string]idemEntry
}

type idemEntry struct {
	hash  string
	runID string
}

// New returns an empty store that timestamps events with time.Now.
func New() *Store { return NewWithClock(time.Now) }

// NewWithClock is New with an injectable clock.
func NewWithClock(now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{
		now:    now,
		runs:   make(map[string]*store.Run),
		events: make(map[string][]store.RecordedEvent),
		ledger: make(map[string][]store.LedgerEntry),
		leases: make(map[string]lease),
		idem:   make(map[string]idemEntry),
	}
}

// CreateRun implements store.Store.
func (s *Store) CreateRun(ctx context.Context, in store.NewRun) (store.Run, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.Run{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := in.TenantID + "\x00" + in.IdempotencyKey
	if in.IdempotencyKey != "" {
		if entry, ok := s.idem[key]; ok {
			if entry.hash != in.RequestHash {
				return store.Run{}, false, store.ErrIdempotencyConflict
			}
			rec, ok := s.runs[entry.runID]
			if !ok {
				return store.Run{}, false, store.ErrNotFound
			}
			return cloneRun(rec), true, nil
		}
	}
	if _, exists := s.runs[in.ID]; exists {
		return store.Run{}, false, store.ErrConflict
	}
	rec := store.Run{
		ID:        in.ID,
		TenantID:  in.TenantID,
		Principal: clonePrincipal(in.Principal),
		State:     run.StateQueued,
		Question:  in.Question,
		CreatedAt: in.CreatedAt,
		Deadline:  in.Deadline,
	}
	s.runs[in.ID] = &rec
	if in.IdempotencyKey != "" {
		s.idem[key] = idemEntry{hash: in.RequestHash, runID: in.ID}
	}
	return cloneRun(&rec), false, nil
}

// GetRun implements store.Store. A run of another tenant is reported as
// missing rather than forbidden, so ids cannot be probed across tenants.
func (s *Store) GetRun(ctx context.Context, tenantID, id string) (store.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.runs[id]
	if !ok || rec.TenantID != tenantID {
		return store.Run{}, store.ErrNotFound
	}
	return cloneRun(rec), nil
}

// StartRun implements store.Store. Claim is the queue-aware successor; this
// transition stays until the runmgr switch lands.
func (s *Store) StartRun(_ context.Context, id string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.runs[id]
	if !ok {
		return store.ErrNotFound
	}
	if rec.State != run.StateQueued {
		return store.ErrConflict
	}
	rec.State = run.StateRunning
	rec.StartedAt = at
	return nil
}

// Claim implements store.Store. One process owns the queue, so the mutex is
// the whole "SKIP LOCKED" story: pick the oldest queued run and take it.
func (s *Store) Claim(ctx context.Context, workerID string) (store.Run, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var best *store.Run
	for _, rec := range s.runs {
		if rec.State != run.StateQueued {
			continue
		}
		if best == nil || rec.CreatedAt.Before(best.CreatedAt) ||
			(rec.CreatedAt.Equal(best.CreatedAt) && rec.ID < best.ID) {
			best = rec
		}
	}
	if best == nil {
		return store.Run{}, false, nil
	}
	at := s.now()
	best.State = run.StateRunning
	best.StartedAt = at
	s.leases[best.ID] = lease{workerID: workerID, at: at}
	return cloneRun(best), true, nil
}

// Heartbeat implements store.Store. Only the worker that claimed the run may
// refresh it.
func (s *Store) Heartbeat(_ context.Context, id, workerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.runs[id]
	if !ok {
		return store.ErrNotFound
	}
	held, ok := s.leases[id]
	if !ok || held.workerID != workerID || rec.State != run.StateRunning {
		return store.ErrConflict
	}
	held.at = s.now()
	s.leases[id] = held
	return nil
}

// Reap implements store.Store.
func (s *Store) Reap(_ context.Context, staleAfter time.Duration) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	reaped := 0
	for id, rec := range s.runs {
		if rec.State != run.StateRunning {
			continue
		}
		held, ok := s.leases[id]
		if !ok || now.Sub(held.at) < staleAfter {
			continue
		}
		rec.State = run.StateInterrupted
		rec.FinishedAt = now
		rec.Failure = &store.Failure{Code: "INTERRUPTED", Message: "worker stopped heartbeating"}
		delete(s.leases, id)
		seq := int64(len(s.events[id]) + 1)
		s.events[id] = append(s.events[id], store.RecordedEvent{
			Seq: seq,
			At:  now,
			Event: store.Event{
				Kind:       "stop",
				StopReason: "interrupted",
				Error:      "worker stopped heartbeating",
			},
		})
		reaped++
	}
	return reaped, nil
}

// Sweep implements store.Store. Only terminal runs finished before the cutoff
// lose their events and prose; the run row itself stays.
func (s *Store) Sweep(_ context.Context, before time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	swept := 0
	for id, rec := range s.runs {
		if !rec.State.Terminal() || !rec.SweptAt.IsZero() || rec.FinishedAt.IsZero() {
			continue
		}
		if !rec.FinishedAt.Before(before) {
			continue
		}
		rec.SweptAt = s.now()
		rec.Question = ""
		rec.Answer = ""
		delete(s.events, id)
		swept++
	}
	return swept, nil
}

// CountQueued implements store.Store.
func (s *Store) CountQueued(context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := 0
	for _, rec := range s.runs {
		if rec.State == run.StateQueued {
			queued++
		}
	}
	return queued, nil
}

// OldestQueued implements store.Store.
func (s *Store) OldestQueued(context.Context) (time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldest time.Time
	found := false
	for _, rec := range s.runs {
		if rec.State != run.StateQueued {
			continue
		}
		if !found || rec.CreatedAt.Before(oldest) {
			oldest = rec.CreatedAt
			found = true
		}
	}
	return oldest, found, nil
}

// CancelQueued implements store.Store. It reports whether this call closed a
// queued run, which is what keeps the admission counter exact.
func (s *Store) CancelQueued(_ context.Context, tenantID, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.runs[id]
	if !ok || rec.TenantID != tenantID {
		return false, store.ErrNotFound
	}
	if rec.State != run.StateQueued {
		return false, nil
	}
	now := s.now()
	rec.State = run.StateCanceled
	rec.FinishedAt = now
	rec.Failure = &store.Failure{Code: "CANCELED", Message: "run canceled"}
	delete(s.leases, id)
	return true, nil
}

// ListRuns implements store.Store.
func (s *Store) ListRuns(_ context.Context, tenantID string, q store.ListQuery) ([]store.Run, string, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	s.mu.Lock()
	recs := make([]store.Run, 0, len(s.runs))
	for _, rec := range s.runs {
		if rec.TenantID == tenantID {
			recs = append(recs, cloneRun(rec))
		}
	}
	s.mu.Unlock()

	sort.Slice(recs, func(i, j int) bool {
		if recs[i].CreatedAt.Equal(recs[j].CreatedAt) {
			return recs[i].ID > recs[j].ID
		}
		return recs[i].CreatedAt.After(recs[j].CreatedAt)
	})

	start := 0
	if q.Cursor != "" {
		for i, rec := range recs {
			if rec.ID == q.Cursor {
				start = i + 1
				break
			}
		}
	}
	end := start + limit
	if end > len(recs) {
		end = len(recs)
	}
	page := recs[start:end]
	next := ""
	if end < len(recs) && len(page) > 0 {
		next = page[len(page)-1].ID
	}
	return page, next, nil
}

// FinishRun implements store.Store. Only a non-terminal run can be finished.
func (s *Store) FinishRun(ctx context.Context, id string, out store.Outcome) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.runs[id]
	if !ok {
		return store.ErrNotFound
	}
	if rec.State.Terminal() {
		return store.ErrConflict
	}
	if !out.State.Terminal() {
		return store.ErrConflict
	}
	rec.State = out.State
	rec.Answer = out.Answer
	rec.StopReason = out.StopReason
	rec.Steps = out.Steps
	rec.Duration = out.Duration
	rec.Usage = out.Usage
	rec.FinishedAt = out.FinishedAt
	delete(s.leases, id)
	if entry, ok := out.Settlement(); ok {
		s.ledger[id] = append(s.ledger[id], entry)
	}
	if out.Failure != nil {
		failure := *out.Failure
		rec.Failure = &failure
	}
	return nil
}

// AppendEvent implements store.Store. Sequence numbers are per run and start
// at 1; the store assigns them so callers cannot invent duplicates.
func (s *Store) AppendEvent(ctx context.Context, id string, ev store.Event) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.runs[id]
	if !ok {
		return 0, store.ErrNotFound
	}
	if rec.State.Terminal() {
		return 0, store.ErrConflict
	}
	seq := int64(len(s.events[id]) + 1)
	s.events[id] = append(s.events[id], store.RecordedEvent{Seq: seq, At: s.now(), Event: ev})
	return seq, nil
}

// Events implements store.Store.
func (s *Store) Events(ctx context.Context, tenantID, id string, after int64) ([]store.RecordedEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.runs[id]
	if !ok || rec.TenantID != tenantID {
		return nil, store.ErrNotFound
	}
	stored := s.events[id]
	out := make([]store.RecordedEvent, 0, len(stored))
	for _, ev := range stored {
		if ev.Seq > after {
			out = append(out, ev)
		}
	}
	return out, nil
}

// Ledger implements store.Store.
func (s *Store) Ledger(ctx context.Context, tenantID, id string) ([]store.LedgerEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.runs[id]
	if !ok || rec.TenantID != tenantID {
		return nil, store.ErrNotFound
	}
	return append([]store.LedgerEntry(nil), s.ledger[id]...), nil
}

// Ping implements store.Store.
func (s *Store) Ping(context.Context) error { return nil }

// Close implements store.Store. The in-process store holds no resources.
func (s *Store) Close(context.Context) error { return nil }

func cloneRun(rec *store.Run) store.Run {
	out := *rec
	out.Principal = clonePrincipal(rec.Principal)
	if rec.Failure != nil {
		failure := *rec.Failure
		out.Failure = &failure
	}
	return out
}

func clonePrincipal(p run.Principal) run.Principal {
	out := p
	if p.Scopes != nil {
		out.Scopes = append([]string(nil), p.Scopes...)
	}
	return out
}

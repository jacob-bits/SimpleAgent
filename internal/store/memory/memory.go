// Package memory is the in-process store.Store. It backs tests and, until a
// database is configured, the dev-local server.
package memory

import (
	"context"
	"sync"
	"time"

	"simpleagent/internal/run"
	"simpleagent/internal/store"
)

// Store is concurrency-safe.
type Store struct {
	mu     sync.Mutex
	now    func() time.Time
	runs   map[string]*store.Run
	events map[string][]store.RecordedEvent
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
	}
}

// CreateRun implements store.Store.
func (s *Store) CreateRun(ctx context.Context, in store.NewRun) (store.Run, error) {
	if err := ctx.Err(); err != nil {
		return store.Run{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.runs[in.ID]; exists {
		return store.Run{}, store.ErrConflict
	}
	rec := store.Run{
		ID:        in.ID,
		TenantID:  in.TenantID,
		Principal: clonePrincipal(in.Principal),
		State:     run.StateQueued,
		Question:  in.Question,
		CreatedAt: in.CreatedAt,
	}
	s.runs[in.ID] = &rec
	return cloneRun(&rec), nil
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

// StartRun implements store.Store.
func (s *Store) StartRun(ctx context.Context, id string, at time.Time) error {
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
	rec.FinishedAt = out.FinishedAt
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

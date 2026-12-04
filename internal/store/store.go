// Package store is the persistence boundary between run orchestration and
// whatever keeps runs and their events.
//
// It deliberately knows nothing about internal/agent: trace events arrive as
// flattened records, so a Postgres implementation can store them as JSON and
// the orchestration layer keeps owning their meaning.
package store

import (
	"context"
	"errors"
	"time"

	"simpleagent/internal/run"
)

var (
	// ErrNotFound is returned when a run does not exist for that tenant.
	ErrNotFound = errors.New("store: run not found")
	// ErrConflict is returned when the run is not in the state a transition
	// expects (for example starting a run that already finished).
	ErrConflict = errors.New("store: unexpected run state")
	// ErrIdempotencyConflict is returned when the same key is reused with a
	// different request.
	ErrIdempotencyConflict = errors.New("store: idempotency key reused with a different request")
)

// Failure is the terminal, client-facing failure of a run.
type Failure struct {
	Code    string
	Message string
}

// Run is one persisted run. Times are zero until the transition that sets them.
type Run struct {
	ID         string
	TenantID   string
	Principal  run.Principal
	State      run.State
	Question   string
	CreatedAt  time.Time
	StartedAt  time.Time
	FinishedAt time.Time
	// Deadline is the queue deadline copied from NewRun.
	Deadline   time.Time
	Answer     string
	StopReason string
	Steps      int
	Duration   time.Duration
	Usage      Usage
	Failure    *Failure
	// SweptAt marks a run whose events and prose the retention sweeper
	// removed. Zero means the run still has its content.
	SweptAt time.Time
}

// NewRun is the input of CreateRun. The state is always queued.
type NewRun struct {
	ID        string
	TenantID  string
	Principal run.Principal
	Question  string
	CreatedAt time.Time
	// Deadline bounds how long the run may wait in the queue. Zero means no
	// deadline.
	Deadline time.Time
	// IdempotencyKey and RequestHash deduplicate retries. Empty key means no
	// deduplication.
	IdempotencyKey string
	RequestHash    string
}

// Outcome is the terminal result written by FinishRun.
// Usage is the token accounting settled with a terminal transition.
type Usage struct {
	Prompt     int
	Completion int
	Total      int
	CacheHit   int
	CacheMiss  int
}

type Outcome struct {
	State      run.State
	Usage      Usage
	Answer     string
	StopReason string
	Steps      int
	Duration   time.Duration
	Failure    *Failure
	FinishedAt time.Time
}

// LedgerEntry is one billing row. Phase 2 only settles, so it writes one row
// per terminal run that used tokens and leaves CostFen at zero until a pricing
// table exists. Holds and quota are Phase 3.
type LedgerEntry struct {
	Kind      string
	EntryType string
	Quantity  int64
	Unit      string
	CostFen   int64
	At        time.Time
}

// Settlement returns the ledger row this outcome settles, if any. Stores
// persist exactly this row, so billing cannot drift between them.
func (o Outcome) Settlement() (LedgerEntry, bool) {
	if o.Usage.Total <= 0 {
		return LedgerEntry{}, false
	}
	return LedgerEntry{
		Kind:      "llm",
		EntryType: "settle",
		Quantity:  int64(o.Usage.Total),
		Unit:      "token",
		At:        o.FinishedAt,
	}, true
}

// ListQuery selects a page of runs. Cursor is the last run ID of the previous
// page; an empty cursor starts at the newest run.
type ListQuery struct {
	Limit  int
	Cursor string
}

// Event is one flattened trace event. It mirrors agent.Event with the error
// reduced to a string, which is what a JSON column needs.
type Event struct {
	Kind        string `json:"kind"`
	Step        int    `json:"step"`
	Thought     string `json:"thought,omitempty"`
	Action      string `json:"action,omitempty"`
	ActionInput string `json:"action_input,omitempty"`
	Final       bool   `json:"final,omitempty"`
	Status      string `json:"status,omitempty"`
	Observation string `json:"observation,omitempty"`
	Control     string `json:"control,omitempty"`
	StopReason  string `json:"stop_reason,omitempty"`
	Error       string `json:"error,omitempty"`
}

// RecordedEvent is an Event with the sequence number and time the store
// assigned to it.
type RecordedEvent struct {
	Seq int64
	At  time.Time
	Event
}

// Store is the persistence contract. Every method is one complete intent; the
// implementation owns its transaction boundaries, so callers cannot commit
// half a transition.
type Store interface {
	// CreateRun persists a queued run. The bool reports that an existing run
	// was returned for a repeated idempotency key; the same key with a
	// different request returns ErrIdempotencyConflict.
	CreateRun(ctx context.Context, in NewRun) (Run, bool, error)
	// GetRun returns one run, scoped to its tenant.
	GetRun(ctx context.Context, tenantID, id string) (Run, error)
	// ListRuns returns one page of runs for a tenant, newest first, plus the
	// cursor of the next page (empty when there is none).
	ListRuns(ctx context.Context, tenantID string, q ListQuery) ([]Run, string, error)

	// StartRun moves a queued run to running. It stays until the runmgr
	// switch lands; Claim is its queue-aware successor.
	StartRun(ctx context.Context, id string, at time.Time) error
	// Claim moves the oldest queued run to running for workerID and returns
	// it. The second result is false when nothing is queued.
	Claim(ctx context.Context, workerID string) (Run, bool, error)
	// Heartbeat refreshes the lease of a run the caller still owns.
	Heartbeat(ctx context.Context, id, workerID string) error
	// Sweep applies the retention policy to runs finished before the cutoff:
	// it deletes their events, clears question and answer, and stamps
	// SweptAt. The run header and the billing ledger stay. It returns how many
	// runs it swept.
	Sweep(ctx context.Context, before time.Time) (int, error)
	// Reap moves running runs whose lease is older than staleAfter to
	// interrupted and appends a terminal event for each. It returns how many
	// runs it closed.
	Reap(ctx context.Context, staleAfter time.Duration) (int, error)
	// CountQueued reports how many runs are waiting, for admission control.
	CountQueued(ctx context.Context) (int, error)
	// OldestQueued reports when the oldest waiting run was created. The bool
	// is false when the queue is empty.
	OldestQueued(ctx context.Context) (time.Time, bool, error)
	// CancelQueued moves a still-queued run to canceled. The bool reports
	// whether this call made the transition, so admission accounting stays
	// exact when a worker claims the run concurrently.
	CancelQueued(ctx context.Context, tenantID, id string) (bool, error)

	// FinishRun writes the terminal state.
	FinishRun(ctx context.Context, id string, out Outcome) error
	// AppendEvent stores one event and returns the sequence number it was
	// assigned. Sequence numbers are per run, start at 1 and never repeat.
	AppendEvent(ctx context.Context, id string, ev Event) (int64, error)
	// Events returns the events of one run with Seq > after, oldest first.
	Events(ctx context.Context, tenantID, id string, after int64) ([]RecordedEvent, error)
	// Ledger returns the billing rows of one run, oldest first. It is empty
	// for a run that settled nothing.
	Ledger(ctx context.Context, tenantID, id string) ([]LedgerEntry, error)

	// Ping reports whether the store is reachable.
	Ping(ctx context.Context) error
	// Close releases the store's resources. The memory store has nothing to do.
	Close(ctx context.Context) error
}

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
	Answer     string
	StopReason string
	Steps      int
	Duration   time.Duration
	Failure    *Failure
}

// NewRun is the input of CreateRun. The state is always queued.
type NewRun struct {
	ID        string
	TenantID  string
	Principal run.Principal
	Question  string
	CreatedAt time.Time
}

// Outcome is the terminal result written by FinishRun.
type Outcome struct {
	State      run.State
	Answer     string
	StopReason string
	Steps      int
	Duration   time.Duration
	Failure    *Failure
	FinishedAt time.Time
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
	// CreateRun persists a queued run.
	CreateRun(ctx context.Context, in NewRun) (Run, error)
	// GetRun returns one run, scoped to its tenant.
	GetRun(ctx context.Context, tenantID, id string) (Run, error)
	// StartRun moves a queued run to running and records the start time.
	StartRun(ctx context.Context, id string, at time.Time) error
	// FinishRun writes the terminal state.
	FinishRun(ctx context.Context, id string, out Outcome) error
	// AppendEvent stores one event and returns the sequence number it was
	// assigned. Sequence numbers are per run, start at 1 and never repeat.
	AppendEvent(ctx context.Context, id string, ev Event) (int64, error)
	// Events returns the events of one run with Seq > after, oldest first.
	Events(ctx context.Context, tenantID, id string, after int64) ([]RecordedEvent, error)
	// Ping reports whether the store is reachable.
	Ping(ctx context.Context) error
	// Close releases the store's resources. The memory store has nothing to do.
	Close(ctx context.Context) error
}

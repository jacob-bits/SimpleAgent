// Package run defines the per-run vocabulary shared by the agent and the
// tools: who a run acts for, what it may do, and which run an invocation
// belongs to. The server layer will populate Principal; the CLI leaves it
// empty and only uses RunID and Spec.
package run

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

// Principal identifies the caller a run acts for.
type Principal struct {
	TenantID string
	UserID   string
	Scopes   []string
}

// Spec carries per-run limits and allowlists. A zero value means "use the
// component's configured default".
type Spec struct {
	// MaxSteps overrides the agent step limit; 0 keeps the configured value.
	MaxSteps int
	// MaxHistoryChars overrides the history budget; 0 keeps the configured value.
	MaxHistoryChars int
	// Deadline caps the run. Zero means "use the configured timeout".
	Deadline time.Time
	// ToolAllowlist restricts callable tools; nil means "no restriction".
	ToolAllowlist []string
	// AllowedRoots are the directories tools may read from. Tools that need a
	// filesystem boundary must reject calls when this is empty.
	AllowedRoots []string
}

// Context identifies one run and carries its principal and spec.
type Context struct {
	RunID     string
	Principal Principal
	Spec      Spec
}

// Call is the subset of Context handed to a tool invocation.
type Call struct {
	RunID     string
	Principal Principal
	Roots     []string
}

// Call returns the tool-facing view of the run context.
func (c Context) Call() Call {
	return Call{RunID: c.RunID, Principal: c.Principal, Roots: c.Spec.AllowedRoots}
}

// State is the lifecycle state of one managed run.
type State string

const (
	StateQueued    State = "queued"
	StateRunning   State = "running"
	StateSucceeded State = "succeeded"
	StateFailed    State = "failed"
	StateCanceled  State = "canceled"
	// StateInterrupted is a terminal state written by the reaper when a worker
	// stopped heartbeating: the infrastructure failed, not the run itself.
	StateInterrupted State = "interrupted"
)

// Terminal reports whether the run has reached a final state.
func (s State) Terminal() bool {
	switch s {
	case StateSucceeded, StateFailed, StateCanceled, StateInterrupted:
		return true
	default:
		return false
	}
}

// NewID returns a random 128-bit run identifier as 32 hex characters.
func NewID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

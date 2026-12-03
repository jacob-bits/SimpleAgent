package agent

import "simpleagent/internal/run"

// RunContext is the per-run context handed to RunWith. The embedded run.Context
// carries the run id, principal and spec that tools receive through Call.
type RunContext struct {
	run.Context
	// Events receives this run's trace events. A nil sink falls back to the
	// Agent-level trace configured with WithTrace.
	Events TraceFunc
}

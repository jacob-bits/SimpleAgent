package agent

// EventKind identifies one structured Agent trace event.
type EventKind string

const (
	EventStep    EventKind = "step"
	EventTool    EventKind = "tool"
	EventControl EventKind = "control"
	EventStop    EventKind = "stop"
)

const (
	traceThoughtRunes     = 200
	traceInputRunes       = 256
	traceObservationRunes = 256
	traceControlRunes     = 256
)

// Event is a structured, already-truncated trace record.
//
// Err is non-nil only for EventStop events that end the run with an error.
type Event struct {
	// RunID identifies the run that emitted the event. Empty when the Agent
	// runs without a RunContext.
	RunID       string
	Kind        EventKind
	Step        int
	Thought     string
	Action      string
	ActionInput string
	Final       bool
	Status      string
	Observation string
	Control     string
	StopReason  StopReason
	Err         error
}

// EventSink consumes one trace event. The CLI may format it to stderr when
// agent.verbose is enabled. Implementations must be concurrency-safe if the
// same Agent is used from multiple goroutines.
type EventSink func(Event)

// WithTrace installs a trace sink. A nil function disables tracing.
func WithTrace(fn EventSink) Option {
	return func(a *Agent) {
		a.trace = fn
	}
}

package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"simpleagent/internal/config"
	"simpleagent/internal/llm"
	"simpleagent/internal/tool"
)

// StopReason describes why an Agent run ended.
type StopReason string

const (
	StopFinalAnswer   StopReason = "final_answer"
	StopMaxSteps      StopReason = "max_steps"
	StopRepeated      StopReason = "repeated_action"
	StopNoProgress    StopReason = "no_progress"
	StopHistoryBudget StopReason = "context_budget"
	StopTimeout       StopReason = "timeout"
	StopCanceled      StopReason = "canceled"
	StopInvalidOutput StopReason = "invalid_response"
	StopLLMError      StopReason = "llm_error"
)

// Result is the terminal result of one Agent.Run call.
type Result struct {
	Answer   string
	Steps    int
	Reason   StopReason
	Usage    llm.Usage     // summed across every LLM call in the run
	Duration time.Duration // wall time of the whole run
}

// Completer is the minimal LLM dependency of the Agent loop. It returns the
// full completion result so the loop can account for token usage.
type Completer interface {
	CompleteResult(ctx context.Context, messages []llm.Message) (llm.Result, error)
}

// Agent executes a bounded ReAct loop over a tool registry.
type Agent struct {
	cfg          config.AgentConfig
	llm          Completer
	tools        tool.Registry
	systemPrompt string
	trace        EventSink
	runID        string
}

// Option customizes an Agent.
type Option func(*Agent)

// ErrEmptyQuestion is returned before a run starts when the question is blank.
var ErrEmptyQuestion = errors.New("agent: question is empty")

// ErrMaxSteps is returned when the loop reaches its step limit.
var ErrMaxSteps = errors.New("max steps reached")

// ErrRepeatedAction is returned when the same action exceeds its repeat limit.
var ErrRepeatedAction = errors.New("repeated action limit reached")

// ErrNoProgress is returned when consecutive observations are too similar.
var ErrNoProgress = errors.New("no observable progress")

// ErrContextBudget is returned when the history byte budget is exceeded.
var ErrContextBudget = errors.New("context budget exceeded")

// ErrTimeout is returned when the run deadline or an upstream deadline expires.
var ErrTimeout = errors.New("agent timeout")

// ErrCanceled is returned when the parent context is canceled.
var ErrCanceled = errors.New("agent canceled")

// New validates its inputs and builds an Agent. It performs no network or tool
// execution; the system prompt is built once from the registry definitions.
func New(
	cfg config.AgentConfig,
	completer Completer,
	registry tool.Registry,
	opts ...Option,
) (*Agent, error) {
	if err := validateAgentConfig(cfg); err != nil {
		return nil, err
	}
	if completer == nil {
		return nil, errors.New("agent: completer is nil")
	}
	if registry == nil {
		return nil, errors.New("agent: registry is nil")
	}

	systemPrompt, err := buildSystemPrompt(registry.Definitions())
	if err != nil {
		return nil, fmt.Errorf("%w: build system prompt: %w", config.ErrInvalidConfig, err)
	}

	a := &Agent{
		cfg:          cfg,
		llm:          completer,
		tools:        registry,
		systemPrompt: systemPrompt,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	return a, nil
}

func validateAgentConfig(cfg config.AgentConfig) error {
	problems := make([]string, 0)
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	if cfg.MinSteps < 1 {
		add("min_steps must be >= 1, got %d", cfg.MinSteps)
	}
	if cfg.MaxSteps < 1 {
		add("max_steps must be >= 1, got %d", cfg.MaxSteps)
	}
	if cfg.MinSteps >= 1 && cfg.MaxSteps >= 1 && cfg.MinSteps > cfg.MaxSteps {
		add("min_steps (%d) must be <= max_steps (%d)", cfg.MinSteps, cfg.MaxSteps)
	}
	if cfg.MaxRepeatedActions < 1 {
		add("max_repeated_actions must be >= 1, got %d", cfg.MaxRepeatedActions)
	}
	if t := cfg.NoProgressThreshold; !(t >= 0 && t <= 1) {
		add("no_progress_threshold must be within [0,1], got %v", cfg.NoProgressThreshold)
	}
	if cfg.NoProgressMinChars < 0 {
		add("no_progress_min_chars must be >= 0, got %d", cfg.NoProgressMinChars)
	}
	if cfg.MaxHistoryChars <= 0 {
		add("max_history_chars must be > 0, got %d", cfg.MaxHistoryChars)
	}
	if cfg.TimeoutSeconds <= 0 {
		add("timeout_seconds must be > 0, got %d", cfg.TimeoutSeconds)
	}

	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%w: invalid agent config: %s", config.ErrInvalidConfig, strings.Join(problems, "; "))
}

// Run executes one question with the Agent's configured defaults. It is
// equivalent to RunWith with a zero RunContext.
func (a *Agent) Run(parent context.Context, question string) (Result, error) {
	return a.RunWith(parent, RunContext{}, question)
}

// RunWith executes one question with a per-run context. Zero-valued fields in
// rc fall back to the Agent's defaults; Events, when set, replaces the trace
// sink for this run only. The receiver is copied per call, so the override
// cannot leak into concurrent runs.
func (a Agent) RunWith(parent context.Context, rc RunContext, question string) (result Result, err error) {
	if strings.TrimSpace(question) == "" {
		return Result{}, ErrEmptyQuestion
	}
	if parent == nil {
		return Result{}, errors.New("agent: nil context")
	}

	start := time.Now()
	var usage llm.Usage
	defer func() {
		result.Usage = usage
		result.Duration = time.Since(start)
	}()

	a.runID = rc.RunID
	if rc.Events != nil {
		a.trace = rc.Events
	}
	maxSteps := a.cfg.MaxSteps
	if rc.Spec.MaxSteps > 0 {
		maxSteps = rc.Spec.MaxSteps
	}
	maxHistory := a.cfg.MaxHistoryChars
	if rc.Spec.MaxHistoryChars > 0 {
		maxHistory = rc.Spec.MaxHistoryChars
	}

	runCtx, cancel := a.runContext(parent, rc.Spec.Deadline)
	defer cancel()

	messages := []llm.Message{
		{Role: "system", Content: a.systemPrompt},
		{Role: "user", Content: question},
	}

	var lastSig string
	repeats := 0
	var prevObservation string
	hasPrevObservation := false

	for step := 1; step <= maxSteps; step++ {
		if reason, err := contextStop(parent, runCtx); err != nil {
			return a.finish(Result{Steps: step, Reason: reason}, err)
		}
		if n := historyBytes(messages); n > maxHistory {
			err := fmt.Errorf("%w: history has %d bytes, limit %d",
				ErrContextBudget, n, maxHistory)
			return a.finish(Result{Steps: step, Reason: StopHistoryBudget}, err)
		}

		completion, err := a.llm.CompleteResult(runCtx, messages)
		if err != nil {
			if reason, ctxErr := contextStop(parent, runCtx); ctxErr != nil {
				return a.finish(Result{Steps: step, Reason: reason}, ctxErr)
			}
			return a.finish(
				Result{Steps: step, Reason: StopLLMError},
				fmt.Errorf("step %d: %w", step, err),
			)
		}
		if reason, err := contextStop(parent, runCtx); err != nil {
			return a.finish(Result{Steps: step, Reason: reason}, err)
		}
		usage = addUsage(usage, completion.Usage)

		raw := completion.Content
		st, err := ParseStep(raw)
		if err != nil {
			return a.finish(
				Result{Steps: step, Reason: StopInvalidOutput},
				fmt.Errorf("step %d: %w", step, err),
			)
		}

		messages = append(messages, llm.Message{Role: "assistant", Content: raw})
		a.traceStep(step, st)

		if st.FinalAnswer != "" {
			if step >= a.cfg.MinSteps {
				return a.finish(
					Result{Answer: st.FinalAnswer, Steps: step, Reason: StopFinalAnswer},
					nil,
				)
			}
			control := minStepsControl(a.cfg.MinSteps, step)
			messages = append(messages, llm.Message{Role: "user", Content: control})
			a.traceControl(step, control)
			continue
		}

		// The final allowed step may only finish the task. Do not execute a
		// tool that can no longer be observed by another LLM decision.
		if step == maxSteps {
			err := fmt.Errorf("%w: step %d is still an action", ErrMaxSteps, step)
			return a.finish(Result{Steps: step, Reason: StopMaxSteps}, err)
		}

		sig, err := canonicalSignature(st.Action, st.ActionInput)
		if err != nil {
			return a.finish(
				Result{Steps: step, Reason: StopInvalidOutput},
				fmt.Errorf("%w: step %d: %w", ErrInvalidOutput, step, err),
			)
		}
		if sig == lastSig {
			repeats++
		} else {
			lastSig = sig
			repeats = 1
		}
		if repeats > a.cfg.MaxRepeatedActions {
			err := fmt.Errorf("%w: action %q repeated %d times (limit %d)",
				ErrRepeatedAction, st.Action, repeats, a.cfg.MaxRepeatedActions)
			return a.finish(Result{Steps: step, Reason: StopRepeated}, err)
		}

		if reason, err := contextStop(parent, runCtx); err != nil {
			return a.finish(Result{Steps: step, Reason: reason}, err)
		}

		var res tool.ToolResult
		var toolErr error
		if toolAllowed(rc.Spec.ToolAllowlist, st.Action) {
			res, toolErr = a.tools.Execute(runCtx, rc.Call(), st.Action, st.ActionInput)
		} else {
			res = tool.ToolResult{Success: false, Error: fmt.Sprintf("tool %q is not allowed", st.Action)}
		}
		if toolErr != nil {
			if reason, ctxErr := contextStop(parent, runCtx); ctxErr != nil {
				return a.finish(Result{Steps: step, Reason: reason}, ctxErr)
			}
			res = tool.ToolResult{Success: false, Error: toolErr.Error()}
		} else if reason, err := contextStop(parent, runCtx); err != nil {
			return a.finish(Result{Steps: step, Reason: reason}, err)
		}

		status, body := renderToolResult(res)
		a.traceTool(step, st.Action, status, string(body))

		bodyText := string(body)
		if hasPrevObservation {
			if isNoProgress(prevObservation, bodyText, a.cfg.NoProgressThreshold, a.cfg.NoProgressMinChars) {
				return a.finish(
					Result{Steps: step, Reason: StopNoProgress},
					fmt.Errorf("%w: previous and current observation are too similar", ErrNoProgress),
				)
			}
		}
		prevObservation, hasPrevObservation = bodyText, true

		messages = append(messages, llm.Message{
			Role:    "user",
			Content: formatObservation(st.Action, st.ActionInput, status, body),
		})
	}

	err = fmt.Errorf("%w: %d", ErrMaxSteps, maxSteps)
	return a.finish(Result{Steps: maxSteps, Reason: StopMaxSteps}, err)
}

func (a *Agent) finish(result Result, err error) (Result, error) {
	a.emit(Event{
		Kind:       EventStop,
		Step:       result.Steps,
		StopReason: result.Reason,
		Err:        err,
	})
	return result, err
}

func (a *Agent) emit(event Event) {
	if event.RunID == "" {
		event.RunID = a.runID
	}
	if a.trace != nil {
		a.trace(event)
	}
}

func (a *Agent) traceStep(step int, st Step) {
	a.emit(Event{
		Kind:        EventStep,
		Step:        step,
		Thought:     truncateRunes(st.Thought, traceThoughtRunes),
		Action:      st.Action,
		ActionInput: truncateRunes(string(st.ActionInput), traceInputRunes),
		Final:       st.FinalAnswer != "",
	})
}

func (a *Agent) traceTool(step int, action, status, body string) {
	a.emit(Event{
		Kind:        EventTool,
		Step:        step,
		Action:      action,
		Status:      status,
		Observation: truncateRunes(normalizeObservation(body), traceObservationRunes),
	})
}

func (a *Agent) traceControl(step int, control string) {
	a.emit(Event{
		Kind:    EventControl,
		Step:    step,
		Control: truncateRunes(control, traceControlRunes),
	})
}

func contextStop(parent, runCtx context.Context) (StopReason, error) {
	if err := parent.Err(); err != nil {
		return classifyContextError(err)
	}
	if err := runCtx.Err(); err != nil {
		return classifyContextError(err)
	}
	return "", nil
}

func classifyContextError(err error) (StopReason, error) {
	if errors.Is(err, context.DeadlineExceeded) {
		return StopTimeout, fmt.Errorf("%w: %w", ErrTimeout, err)
	}
	return StopCanceled, fmt.Errorf("%w: %w", ErrCanceled, err)
}

// addUsage sums token counts across LLM calls in one run.
func addUsage(total, next llm.Usage) llm.Usage {
	total.PromptTokens += next.PromptTokens
	total.CompletionTokens += next.CompletionTokens
	total.TotalTokens += next.TotalTokens
	total.PromptCacheHitTokens += next.PromptCacheHitTokens
	total.PromptCacheMissTokens += next.PromptCacheMissTokens
	if next.CompletionTokensDetails != nil {
		if total.CompletionTokensDetails == nil {
			total.CompletionTokensDetails = &llm.CompletionTokensDetails{}
		}
		total.CompletionTokensDetails.ReasoningTokens += next.CompletionTokensDetails.ReasoningTokens
	}
	return total
}

// runContext applies the configured timeout, shortened by a run deadline.
func (a *Agent) runContext(parent context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	timeout := time.Duration(a.cfg.TimeoutSeconds) * time.Second
	if !deadline.IsZero() {
		if until := time.Until(deadline); until < timeout {
			timeout = until
		}
	}
	return context.WithTimeout(parent, timeout)
}

// toolAllowed reports whether name is callable under the allowlist. A nil or
// empty allowlist means "no restriction".
func toolAllowed(allowlist []string, name string) bool {
	if len(allowlist) == 0 {
		return true
	}
	for _, allowed := range allowlist {
		if allowed == name {
			return true
		}
	}
	return false
}

func historyBytes(messages []llm.Message) int {
	total := 0
	for _, message := range messages {
		total += len(message.Content)
	}
	return total
}

func minStepsControl(minSteps, step int) string {
	return fmt.Sprintf(
		"<control reason=\"min_steps\">\n至少完成 %d 轮后才能结束（当前第 %d 轮）。请继续一步；如无需工具，请进一步核实后再次给出 final_answer。\n</control>",
		minSteps, step,
	)
}

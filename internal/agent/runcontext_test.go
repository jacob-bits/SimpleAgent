package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"simpleagent/internal/llm"
	"simpleagent/internal/run"
	"simpleagent/internal/tool"
)

func newRunWithAgent(t *testing.T, responses []string, results []tool.ToolResult, opts ...Option) (*Agent, *scriptedCompleter, *scriptedRegistry) {
	t.Helper()
	completer := &scriptedCompleter{responses: responses}
	registry := &scriptedRegistry{
		defs:    []tool.ToolDefinition{testDefinition()},
		results: results,
	}
	return newTestAgent(t, testConfig(), completer, registry, opts...), completer, registry
}

func TestRunWithMaxStepsOverride(t *testing.T) {
	a, completer, registry := newRunWithAgent(t, []string{readAction}, nil)

	result, err := a.RunWith(context.Background(), RunContext{
		Context: run.Context{Spec: run.Spec{MaxSteps: 1}},
	}, "question")
	if !errors.Is(err, ErrMaxSteps) {
		t.Fatalf("err = %v, want ErrMaxSteps", err)
	}
	if result.Steps != 1 || result.Reason != StopMaxSteps {
		t.Fatalf("result = %+v, want one step and StopMaxSteps", result)
	}
	if len(completer.calls) != 1 || len(registry.calls) != 0 {
		t.Fatalf("calls = %d/%d, want 1/0", len(completer.calls), len(registry.calls))
	}
}

func TestRunWithHistoryBudgetOverride(t *testing.T) {
	a, completer, _ := newRunWithAgent(t, []string{readAction}, nil)

	_, err := a.RunWith(context.Background(), RunContext{
		Context: run.Context{Spec: run.Spec{MaxHistoryChars: 1}},
	}, "question")
	if !errors.Is(err, ErrContextBudget) {
		t.Fatalf("err = %v, want ErrContextBudget", err)
	}
	if len(completer.calls) != 0 {
		t.Fatalf("completer calls = %d, want 0", len(completer.calls))
	}
}

func TestRunWithDeadline(t *testing.T) {
	a, completer, _ := newRunWithAgent(t, []string{finalAnswer}, nil)

	_, err := a.RunWith(context.Background(), RunContext{
		Context: run.Context{Spec: run.Spec{Deadline: time.Now().Add(-time.Second)}},
	}, "question")
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if len(completer.calls) != 0 {
		t.Fatalf("completer calls = %d, want 0", len(completer.calls))
	}
}

func TestRunWithToolAllowlist(t *testing.T) {
	a, completer, registry := newRunWithAgent(t, []string{readAction, finalAnswer}, nil)

	result, err := a.RunWith(context.Background(), RunContext{
		Context: run.Context{Spec: run.Spec{ToolAllowlist: []string{"other_tool"}}},
	}, "question")
	if err != nil {
		t.Fatalf("RunWith error = %v", err)
	}
	if result.Reason != StopFinalAnswer || result.Answer != "Orion" {
		t.Fatalf("result = %+v", result)
	}
	if len(registry.calls) != 0 {
		t.Fatalf("registry calls = %d, want 0 (tool must not run)", len(registry.calls))
	}

	second := completer.calls[1].messages
	observation := second[len(second)-1]
	if observation.Role != "user" || !strings.Contains(observation.Content, "not allowed") {
		t.Fatalf("observation = %+v, want a not-allowed tool failure", observation)
	}
}

func TestRunWithEventsOverride(t *testing.T) {
	a, _, _ := newRunWithAgent(t, []string{finalAnswer}, nil, WithTrace(func(Event) {
		t.Error("agent-level trace used despite per-run Events")
	}))

	var events []Event
	result, err := a.RunWith(context.Background(), RunContext{
		Context: run.Context{RunID: "run-42"},
		Events:  func(event Event) { events = append(events, event) },
	}, "question")
	if err != nil {
		t.Fatalf("RunWith error = %v", err)
	}
	if result.Reason != StopFinalAnswer {
		t.Fatalf("result = %+v", result)
	}
	if len(events) == 0 {
		t.Fatal("events = 0, want at least a stop event")
	}
	if last := events[len(events)-1]; last.Kind != EventStop || last.StopReason != StopFinalAnswer || last.RunID != "run-42" {
		t.Fatalf("last event = %+v, want stop/final_answer for run-42", last)
	}
}

func TestRunWithCallReachesTool(t *testing.T) {
	a, _, registry := newRunWithAgent(t, []string{readAction, finalAnswer}, []tool.ToolResult{
		{Success: true, Output: "ok"},
	})

	principal := run.Principal{TenantID: "tenant-1", UserID: "user-1"}
	roots := []string{"/srv/a", "/srv/b"}
	result, err := a.RunWith(context.Background(), RunContext{
		Context: run.Context{
			RunID:     "run-1",
			Principal: principal,
			Spec:      run.Spec{AllowedRoots: roots},
		},
	}, "question")
	if err != nil {
		t.Fatalf("RunWith error = %v", err)
	}
	if result.Reason != StopFinalAnswer {
		t.Fatalf("result = %+v", result)
	}
	if len(registry.calls) != 1 {
		t.Fatalf("registry calls = %d, want 1", len(registry.calls))
	}
	got := registry.calls[0].call
	if got.RunID != "run-1" || got.Principal.TenantID != "tenant-1" || got.Principal.UserID != "user-1" {
		t.Fatalf("call = %+v, want run id and principal", got)
	}
	if len(got.Roots) != 2 || got.Roots[1] != "/srv/b" {
		t.Fatalf("roots = %v, want the run spec roots", got.Roots)
	}
}

func TestRunUsageAndDuration(t *testing.T) {
	completer := &scriptedCompleter{
		responses: []string{readAction, finalAnswer},
		usages: []llm.Usage{
			{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
			{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10},
		},
	}
	registry := &scriptedRegistry{
		defs:    []tool.ToolDefinition{testDefinition()},
		results: []tool.ToolResult{{Success: true, Output: "ok"}},
	}
	a := newTestAgent(t, testConfig(), completer, registry)

	result, err := a.Run(context.Background(), "question")
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if result.Usage.PromptTokens != 17 || result.Usage.CompletionTokens != 8 || result.Usage.TotalTokens != 25 {
		t.Fatalf("usage = %+v, want summed tokens", result.Usage)
	}
	if result.Duration <= 0 {
		t.Fatalf("duration = %v, want > 0", result.Duration)
	}
}

package obs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"simpleagent/internal/obs"
)

func TestFromAddsContextFields(t *testing.T) {
	var buf bytes.Buffer
	logger := obs.New(slog.LevelInfo, &buf)

	ctx := obs.WithRequestID(context.Background(), "req-1")
	ctx = obs.WithRun(ctx, "acme", "run-1")
	obs.From(ctx, logger).Info("hello")

	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("decode log line: %v", err)
	}
	if line["request_id"] != "req-1" || line["tenant"] != "acme" || line["run_id"] != "run-1" {
		t.Fatalf("line = %+v", line)
	}
	if line["msg"] != "hello" {
		t.Fatalf("msg = %v", line["msg"])
	}
}

func TestFromWithoutFieldsReturnsBase(t *testing.T) {
	var buf bytes.Buffer
	base := obs.New(slog.LevelInfo, &buf)
	if got := obs.From(context.Background(), base); got != base {
		t.Fatal("From() without context fields should return the base logger")
	}
	if obs.RequestID(context.Background()) != "" {
		t.Fatal("RequestID() = non-empty")
	}
}

func TestLevelFiltering(t *testing.T) {
	var buf bytes.Buffer
	logger := obs.New(slog.LevelWarn, &buf)
	logger.Info("hidden")
	logger.Warn("shown")
	if strings.Contains(buf.String(), "hidden") || !strings.Contains(buf.String(), "shown") {
		t.Fatalf("log = %q", buf.String())
	}
}

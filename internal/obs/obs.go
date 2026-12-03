// Package obs holds the logging vocabulary shared by the HTTP server and the
// run manager: one JSON slog logger plus context-carried request and run ids.
package obs

import (
	"context"
	"io"
	"log/slog"
)

type requestIDKey struct{}

type runKey struct {
	tenantID string
	runID    string
}

// New returns a JSON logger writing to w at the given level.
func New(level slog.Level, w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level}))
}

// WithRequestID stores the request id on ctx.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID returns the request id stored on ctx, or "".
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// WithRun stores the tenant and run ids on ctx.
func WithRun(ctx context.Context, tenantID, runID string) context.Context {
	return context.WithValue(ctx, runKey{}, runKey{tenantID: tenantID, runID: runID})
}

// From returns base annotated with the context fields. A nil base falls back to
// slog.Default.
func From(ctx context.Context, base *slog.Logger) *slog.Logger {
	if base == nil {
		base = slog.Default()
	}
	attrs := make([]any, 0, 6)
	if id := RequestID(ctx); id != "" {
		attrs = append(attrs, "request_id", id)
	}
	if r, ok := ctx.Value(runKey{}).(runKey); ok {
		if r.tenantID != "" {
			attrs = append(attrs, "tenant", r.tenantID)
		}
		if r.runID != "" {
			attrs = append(attrs, "run_id", r.runID)
		}
	}
	if len(attrs) == 0 {
		return base
	}
	return base.With(attrs...)
}

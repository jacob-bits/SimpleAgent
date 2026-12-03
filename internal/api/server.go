package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"simpleagent/internal/config"
	"simpleagent/internal/obs"
	"simpleagent/internal/run"
	"simpleagent/internal/runmgr"
)

const (
	requestIDHeader  = "X-Request-ID"
	requestTimeout   = 30 * time.Second
	defaultListLimit = 50
	maxListLimit     = 200
	maxBodyBytes     = 6*config.DefaultMaxInputBytes + 8<<10
)

// Deps are the Server dependencies.
type Deps struct {
	Manager *runmgr.Manager
	Auth    Authenticator
	Logger  *slog.Logger
	Now     func() time.Time
}

// Server implements the Phase 1 HTTP API.
type Server struct {
	deps Deps
	mux  *http.ServeMux
}

// New validates deps and wires the routes.
func New(deps Deps) (*Server, error) {
	if deps.Manager == nil {
		return nil, errors.New("api: manager is nil")
	}
	if deps.Auth == nil {
		return nil, errors.New("api: authenticator is nil")
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	s := &Server{deps: deps, mux: http.NewServeMux()}
	s.routes()
	return s, nil
}

// Handler returns the middleware-wrapped handler.
func (s *Server) Handler() http.Handler {
	return requestIDMiddleware(recoverer(s.deps.Logger, accessLog(s.deps.Logger, s.mux)))
}

func (s *Server) routes() {
	s.mux.Handle("POST /v1/runs", s.authenticated(withTimeout(s.handleCreateRun)))
	s.mux.Handle("GET /v1/runs", s.authenticated(withTimeout(s.handleListRuns)))
	s.mux.Handle("GET /v1/runs/{id}", s.authenticated(withTimeout(s.handleGetRun)))
	s.mux.Handle("POST /v1/runs/{id}/cancel", s.authenticated(withTimeout(s.handleCancel)))
	// SSE streams live for the whole run, so it intentionally skips the
	// per-request timeout.
	s.mux.Handle("GET /v1/runs/{id}/events", s.authenticated(s.handleEvents))
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
}

func (s *Server) authenticated(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, err := s.deps.Auth.Authenticate(r)
		if err != nil {
			s.writeError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "authentication required", false)
			return
		}
		next(w, r.WithContext(withPrincipal(r.Context(), principal)))
	})
}

type principalKey struct{}

func withPrincipal(ctx context.Context, p run.Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

func principalFrom(ctx context.Context) (run.Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(run.Principal)
	return p, ok
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, status int, code, message string, retryable bool) {
	writeErrorJSON(w, r, status, code, message, retryable)
}

func writeErrorJSON(w http.ResponseWriter, r *http.Request, status int, code, message string, retryable bool) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody{Error: apiError{
		Code:      code,
		Message:   message,
		Retryable: retryable,
		RequestID: obs.RequestID(r.Context()),
	}})
}

func (s *Server) writeMappedError(w http.ResponseWriter, r *http.Request, err error) {
	status, code, retryable := statusFor(err)
	if errors.Is(err, runmgr.ErrQueueFull) {
		// The queue drains as workers finish; one second is a hint, not a promise.
		w.Header().Set("Retry-After", "1")
	}
	message := err.Error()
	if status == http.StatusInternalServerError {
		message = "internal error"
	}
	s.writeError(w, r, status, code, message, retryable)
}

func requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(requestIDHeader)
		if id == "" {
			id = newRequestID()
		}
		w.Header().Set(requestIDHeader, id)
		next.ServeHTTP(w, r.WithContext(obs.WithRequestID(r.Context(), id)))
	})
}

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func recoverer(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				obs.From(r.Context(), logger).Error("panic", "panic", fmt.Sprint(v))
				writeErrorJSON(w, r, http.StatusInternalServerError, "INTERNAL", "internal error", false)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func accessLog(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		status := sw.status
		if status == 0 {
			status = http.StatusOK
		}
		obs.From(r.Context(), logger).Info("http.request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"duration_ms", time.Since(start).Milliseconds(),
			"bytes", sw.bytes,
		)
	})
}

func withTimeout(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		next(w, r.WithContext(ctx))
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

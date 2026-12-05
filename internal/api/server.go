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

	"github.com/go-chi/chi/v5"

	"simpleagent/internal/config"
	"simpleagent/internal/metrics"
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
	// readyPingTimeout bounds the readiness probe's database call so a hung
	// store fails the probe instead of hanging it.
	readyPingTimeout = 500 * time.Millisecond
)

// Deps are the Server dependencies.
type Deps struct {
	Manager *runmgr.Manager
	Auth    Authenticator
	Logger  *slog.Logger
	Now     func() time.Time
	// Metrics enables /metrics and the HTTP counters. Nil leaves both off.
	Metrics *metrics.Metrics
}

// Server implements the Phase 1 HTTP API.
type Server struct {
	deps Deps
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
	return &Server{deps: deps}, nil
}

// Handler returns the middleware-wrapped handler.
func (s *Server) Handler() http.Handler {
	return requestIDMiddleware(recoverer(s.deps.Logger, s.accessLog(s.routes())))
}

// routes wires the API surface. chi owns path matching, route groups and
// per-group middleware; the request-scoped middleware above stays plain
// net/http because it has to wrap the router rather than one route.
func (s *Server) routes() http.Handler {
	r := chi.NewRouter()
	r.Route("/v1", func(r chi.Router) {
		// Every /v1 route is authenticated; the group keeps that guarantee in
		// one place instead of once per route.
		r.Use(s.authenticated)
		for _, op := range apiOperations {
			if op.Group == "/v1" {
				s.mount(r, op)
			}
		}
	})
	for _, op := range apiOperations {
		if op.Group == "" {
			s.mount(r, op)
		}
	}
	return r
}

// mount registers one operation. SSE operations deliberately skip the
// per-request timeout because they live for the whole run.
func (s *Server) mount(r chi.Router, op apiOperation) {
	handler := op.Bind(s)
	if handler == nil {
		return
	}
	if op.Timeout {
		r.With(withTimeout).Method(op.Method, op.Path, handler)
		return
	}
	r.Method(op.Method, op.Path, handler)
}

func (s *Server) authenticated(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, err := s.deps.Auth.Authenticate(r)
		if err != nil {
			s.writeError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "authentication required", false)
			return
		}
		next.ServeHTTP(w, r.WithContext(withPrincipal(r.Context(), principal)))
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
	if errors.Is(err, runmgr.ErrStoreUnavailable) {
		// The store error is for the logs; the client gets the class of
		// failure, not the driver's message.
		message = "store unavailable"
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

func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		// chi creates its routing context inside its own ServeHTTP. Seeding one
		// here is what lets this outer middleware read the matched pattern
		// afterwards; chi reuses it instead of pooling a new one.
		r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, chi.NewRouteContext()))
		next.ServeHTTP(sw, r)
		status := sw.status
		if status == 0 {
			status = http.StatusOK
		}
		// chi fills the route pattern in while matching; anything unmatched
		// collapses into one label so a scanner cannot blow up cardinality.
		route := chi.RouteContext(r.Context()).RoutePattern()
		if route == "" {
			route = "unmatched"
		}
		s.deps.Metrics.HTTPRequest(route, status, time.Since(start))
		obs.From(r.Context(), s.deps.Logger).Info("http.request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"duration_ms", time.Since(start).Milliseconds(),
			"bytes", sw.bytes,
		)
	})
}

func withTimeout(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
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

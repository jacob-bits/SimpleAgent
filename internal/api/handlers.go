package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"simpleagent/internal/config"
	"simpleagent/internal/runmgr"
	"simpleagent/internal/store"
)

const maxIdempotencyKeyBytes = 128

// requestHash fingerprints the request the key belongs to.
func requestHash(tenantID, input string) string {
	sum := sha256.Sum256([]byte(tenantID + "\x00" + input))
	return hex.EncodeToString(sum[:])
}

func (s *Server) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalFrom(r.Context())
	if !ok {
		s.writeError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "authentication required", false)
		return
	}

	var req createRunRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if isMaxBytes(err) {
			s.writeError(w, r, http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE", "request body is too large", false)
			return
		}
		s.writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid JSON body", false)
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		s.writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "unexpected trailing data", false)
		return
	}

	input := strings.TrimSpace(req.Input)
	if input == "" {
		s.writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "input is required", false)
		return
	}
	if len(input) > config.DefaultMaxInputBytes {
		s.writeError(w, r, http.StatusRequestEntityTooLarge, "INPUT_TOO_LARGE",
			"input exceeds the maximum size after trimming whitespace", false)
		return
	}

	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) > maxIdempotencyKeyBytes {
		s.writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "Idempotency-Key is too long", false)
		return
	}
	hash := requestHash(principal.TenantID, input)

	rec, replayed, err := s.deps.Manager.StartKeyed(r.Context(), runmgr.Request{
		TenantID:  principal.TenantID,
		Principal: principal,
		Question:  input,
	}, key, hash)
	if err != nil {
		if errors.Is(err, store.ErrIdempotencyConflict) {
			s.writeError(w, r, http.StatusUnprocessableEntity, "IDEMPOTENCY_CONFLICT",
				"the idempotency key was reused with a different request", false)
			return
		}
		s.writeMappedError(w, r, err)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replayed", "true")
		status := http.StatusAccepted
		if rec.State.Terminal() {
			status = http.StatusOK
		}
		s.writeJSON(w, status, runToDTO(rec))
		return
	}
	s.writeJSON(w, http.StatusAccepted, runToDTO(rec))
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFrom(r.Context())
	rec, ok := s.deps.Manager.Get(r.Context(), principal.TenantID, chi.URLParam(r, "id"))
	if !ok {
		s.writeError(w, r, http.StatusNotFound, "RUN_NOT_FOUND", "run not found", false)
		return
	}
	if !rec.SweptAt.IsZero() {
		s.writeError(w, r, http.StatusGone, "RUN_EXPIRED", "run expired after its retention period", false)
		return
	}
	s.writeJSON(w, http.StatusOK, runToDTO(rec))
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFrom(r.Context())

	limit := defaultListLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			s.writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "limit must be a positive integer", false)
			return
		}
		if n > maxListLimit {
			n = maxListLimit
		}
		limit = n
	}

	records, next := s.deps.Manager.List(r.Context(), principal.TenantID, limit, r.URL.Query().Get("cursor"))
	items := make([]runDTO, 0, len(records))
	for _, rec := range records {
		items = append(items, runToDTO(rec))
	}
	s.writeJSON(w, http.StatusOK, listDTO{Items: items, NextCursor: next})
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFrom(r.Context())
	id := chi.URLParam(r, "id")
	if err := s.deps.Manager.Cancel(principal.TenantID, id); err != nil {
		if errors.Is(err, runmgr.ErrNotCancelable) {
			s.writeError(w, r, http.StatusConflict, "RUN_TERMINAL", "run is already terminal", false)
			return
		}
		s.writeMappedError(w, r, err)
		return
	}
	if rec, ok := s.deps.Manager.Get(r.Context(), principal.TenantID, id); ok {
		s.writeJSON(w, http.StatusAccepted, runToDTO(rec))
		return
	}
	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "canceling"})
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	mode := "unknown"
	if reporter, ok := s.deps.Auth.(interface{ Mode() string }); ok {
		mode = reporter.Mode()
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "mode": mode})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.deps.Manager.Draining() {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "draining"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), readyPingTimeout)
	defer cancel()
	if err := s.deps.Manager.Ready(ctx); err != nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

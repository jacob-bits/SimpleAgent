package api

import (
	"errors"
	"net/http"
	"time"

	"simpleagent/internal/runmgr"
)

type apiError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	RequestID string `json:"request_id,omitempty"`
}

type errorBody struct {
	Error apiError `json:"error"`
}

type createRunRequest struct {
	Input string `json:"input"`
}

type runDTO struct {
	ID         string     `json:"id"`
	Status     string     `json:"status"`
	Input      string     `json:"input"`
	Answer     string     `json:"answer,omitempty"`
	StopReason string     `json:"stop_reason,omitempty"`
	Steps      int        `json:"steps,omitempty"`
	DurationMS int64      `json:"duration_ms,omitempty"`
	Usage      *usageDTO  `json:"usage,omitempty"`
	Error      *apiError  `json:"error,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// usageDTO is the token accounting a terminal run settled.
type usageDTO struct {
	Prompt     int `json:"prompt_tokens"`
	Completion int `json:"completion_tokens"`
	Total      int `json:"total_tokens"`
	CacheHit   int `json:"cache_hit_tokens,omitempty"`
	CacheMiss  int `json:"cache_miss_tokens,omitempty"`
}

type listDTO struct {
	Items      []runDTO `json:"items"`
	NextCursor string   `json:"next_cursor,omitempty"`
}

// statusResponse is shared by the probes and the cancel fallback. Mode is set
// only by /healthz.
type statusResponse struct {
	Mode   string `json:"mode,omitempty"`
	Status string `json:"status"`
}

type eventDTO struct {
	Seq         int64  `json:"seq"`
	RunID       string `json:"run_id,omitempty"`
	Type        string `json:"type"`
	Step        int    `json:"step,omitempty"`
	Thought     string `json:"thought,omitempty"`
	Action      string `json:"action,omitempty"`
	ActionInput string `json:"action_input,omitempty"`
	Status      string `json:"status,omitempty"`
	Observation string `json:"observation,omitempty"`
	Control     string `json:"control,omitempty"`
	Final       bool   `json:"final,omitempty"`
	StopReason  string `json:"stop_reason,omitempty"`
	Error       string `json:"error,omitempty"`
}

func runToDTO(rec *runmgr.Record) runDTO {
	dto := runDTO{
		ID:         rec.ID,
		Status:     string(rec.State),
		Input:      rec.Question,
		Answer:     rec.Result.Answer,
		StopReason: string(rec.Result.Reason),
		Steps:      rec.Result.Steps,
		CreatedAt:  rec.CreatedAt,
	}
	if !rec.StartedAt.IsZero() {
		started := rec.StartedAt
		dto.StartedAt = &started
	}
	if !rec.FinishedAt.IsZero() {
		finished := rec.FinishedAt
		dto.FinishedAt = &finished
	}
	switch {
	case rec.Result.Duration > 0:
		dto.DurationMS = rec.Result.Duration.Milliseconds()
	case !rec.StartedAt.IsZero() && !rec.FinishedAt.IsZero():
		dto.DurationMS = rec.FinishedAt.Sub(rec.StartedAt).Milliseconds()
	}
	if u := rec.Result.Usage; u.TotalTokens > 0 {
		dto.Usage = &usageDTO{
			Prompt:     u.PromptTokens,
			Completion: u.CompletionTokens,
			Total:      u.TotalTokens,
			CacheHit:   u.PromptCacheHitTokens,
			CacheMiss:  u.PromptCacheMissTokens,
		}
	}
	if rec.Failure != nil {
		dto.Error = &apiError{Code: rec.Failure.Code, Message: rec.Failure.Message}
	}
	return dto
}

func eventToDTO(ev runmgr.Event) eventDTO {
	a := ev.Agent
	dto := eventDTO{
		Seq:         ev.Seq,
		RunID:       a.RunID,
		Type:        string(a.Kind),
		Step:        a.Step,
		Thought:     a.Thought,
		Action:      a.Action,
		ActionInput: a.ActionInput,
		Status:      a.Status,
		Observation: a.Observation,
		Control:     a.Control,
		Final:       a.Final,
		StopReason:  string(a.StopReason),
	}
	if a.Err != nil {
		dto.Error = a.Err.Error()
	}
	return dto
}

func statusFor(err error) (status int, code string, retryable bool) {
	switch {
	case errors.Is(err, runmgr.ErrQueueFull):
		return http.StatusTooManyRequests, "TOO_MANY_RUNS", true
	case errors.Is(err, runmgr.ErrNotFound):
		return http.StatusNotFound, "RUN_NOT_FOUND", false
	case errors.Is(err, runmgr.ErrNotCancelable):
		return http.StatusConflict, "RUN_TERMINAL", false
	case errors.Is(err, runmgr.ErrStoreUnavailable):
		return http.StatusServiceUnavailable, "STORE_UNAVAILABLE", true
	case errors.Is(err, runmgr.ErrUnknownTenant):
		return http.StatusForbidden, "UNKNOWN_TENANT", false
	case errors.Is(err, runmgr.ErrEmptyQuestion):
		return http.StatusBadRequest, "INVALID_REQUEST", false
	case errors.Is(err, runmgr.ErrClosed):
		return http.StatusServiceUnavailable, "SHUTTING_DOWN", true
	case errors.Is(err, ErrUnauthenticated):
		return http.StatusUnauthorized, "UNAUTHENTICATED", false
	default:
		return http.StatusInternalServerError, "INTERNAL", false
	}
}

func isMaxBytes(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

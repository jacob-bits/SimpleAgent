package api

import (
	"errors"
	"net/http"
	"testing"

	"simpleagent/internal/runmgr"
)

func TestStatusFor(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		want      int
		wantCode  string
		retryable bool
	}{
		{
			name:      "queue full",
			err:       runmgr.ErrQueueFull,
			want:      http.StatusTooManyRequests,
			wantCode:  "TOO_MANY_RUNS",
			retryable: true,
		},
		{
			name:     "not found",
			err:      runmgr.ErrNotFound,
			want:     http.StatusNotFound,
			wantCode: "RUN_NOT_FOUND",
		},
		{
			name:     "not cancelable",
			err:      runmgr.ErrNotCancelable,
			want:     http.StatusConflict,
			wantCode: "RUN_TERMINAL",
		},
		{
			name:      "store unavailable",
			err:       runmgr.ErrStoreUnavailable,
			want:      http.StatusServiceUnavailable,
			wantCode:  "STORE_UNAVAILABLE",
			retryable: true,
		},
		{
			name:     "unknown tenant",
			err:      runmgr.ErrUnknownTenant,
			want:     http.StatusForbidden,
			wantCode: "UNKNOWN_TENANT",
		},
		{
			name:     "empty question",
			err:      runmgr.ErrEmptyQuestion,
			want:     http.StatusBadRequest,
			wantCode: "INVALID_REQUEST",
		},
		{
			name:      "closed",
			err:       runmgr.ErrClosed,
			want:      http.StatusServiceUnavailable,
			wantCode:  "SHUTTING_DOWN",
			retryable: true,
		},
		{
			name:     "unauthenticated",
			err:      ErrUnauthenticated,
			want:     http.StatusUnauthorized,
			wantCode: "UNAUTHENTICATED",
		},
		{
			name:     "unknown",
			err:      errors.New("boom"),
			want:     http.StatusInternalServerError,
			wantCode: "INTERNAL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, code, retryable := statusFor(tt.err)
			if got != tt.want || code != tt.wantCode || retryable != tt.retryable {
				t.Fatalf("statusFor(%v) = %d, %q, %v; want %d, %q, %v",
					tt.err, got, code, retryable, tt.want, tt.wantCode, tt.retryable)
			}
		})
	}
}

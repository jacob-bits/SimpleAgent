package api_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"simpleagent/internal/store"
	"simpleagent/internal/store/memory"
)

// brokenStore fails the one operation a create request needs.
type brokenStore struct{ store.Store }

func (brokenStore) CreateRun(context.Context, store.NewRun) (store.Run, bool, error) {
	return store.Run{}, false, errors.New("dial tcp 127.0.0.1:5432: connection refused")
}

func TestCreateReturnsServiceUnavailableWhenTheStoreIsDown(t *testing.T) {
	ts := newInstrumentedServer(t, brokenStore{Store: memory.New()}, nil)
	status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"q"}`)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("create = %d %s, want 503", status, body)
	}
	for _, want := range []string{"STORE_UNAVAILABLE", `"retryable":true`, "store unavailable"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("body is missing %q: %s", want, body)
		}
	}
	if strings.Contains(string(body), "connection refused") {
		t.Fatalf("store error leaked to the client: %s", body)
	}
}

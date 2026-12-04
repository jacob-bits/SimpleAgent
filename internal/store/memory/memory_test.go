package memory_test

import (
	"testing"
	"time"

	"simpleagent/internal/store"
	"simpleagent/internal/store/memory"
	"simpleagent/internal/store/storetest"
)

func TestStoreContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store {
		return memory.New()
	})
}

// TestStoreContractBehindObserver runs the same contract through the metrics
// wrapper: the decorator must be invisible, or the counters would be measuring
// a different store than the one serving requests.
func TestStoreContractBehindObserver(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store {
		return store.Observe(memory.New(), &countingReporter{})
	})
}

type countingReporter struct{ calls int }

func (c *countingReporter) StoreError(string) { c.calls++ }

func TestAppendEventUsesTheInjectedClock(t *testing.T) {
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	st := memory.NewWithClock(func() time.Time { return at })
	if _, _, err := st.CreateRun(t.Context(), store.NewRun{ID: "run-1", TenantID: "acme", Question: "q"}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := st.AppendEvent(t.Context(), "run-1", store.Event{Kind: "step"}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	events, err := st.Events(t.Context(), "acme", "run-1", 0)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(events) != 1 || !events[0].At.Equal(at) {
		t.Fatalf("events = %+v, want one stamped %v", events, at)
	}
}

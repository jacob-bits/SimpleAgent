package store_test

import (
	"testing"
	"time"

	"simpleagent/internal/store"
)

func TestSettlement(t *testing.T) {
	finishedAt := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		usage store.Usage
		want  bool
	}{
		{"no tokens", store.Usage{}, false},
		{"tokens", store.Usage{Prompt: 10, Completion: 5, Total: 15}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := store.Outcome{Usage: tt.usage, FinishedAt: finishedAt}
			entry, ok := out.Settlement()
			if ok != tt.want {
				t.Fatalf("Settlement() ok = %v, want %v", ok, tt.want)
			}
			if !ok {
				if entry != (store.LedgerEntry{}) {
					t.Fatalf("Settlement() = %+v, want the zero entry", entry)
				}
				return
			}
			if entry.Kind != "llm" || entry.EntryType != "settle" || entry.Unit != "token" || entry.CostFen != 0 {
				t.Fatalf("Settlement() = %+v", entry)
			}
			if entry.Quantity != 15 || !entry.At.Equal(finishedAt) {
				t.Fatalf("Settlement() = %+v", entry)
			}
		})
	}
}

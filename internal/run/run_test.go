package run

import (
	"strings"
	"testing"
)

func TestNewID(t *testing.T) {
	first, err := NewID()
	if err != nil {
		t.Fatalf("NewID error = %v", err)
	}
	second, err := NewID()
	if err != nil {
		t.Fatalf("NewID error = %v", err)
	}
	if len(first) != 32 {
		t.Fatalf("len(id) = %d, want 32", len(first))
	}
	if strings.Trim(first, "0123456789abcdef") != "" {
		t.Fatalf("id %q is not lowercase hex", first)
	}
	if first == second {
		t.Fatal("two ids are equal")
	}
}

func TestStateTerminal(t *testing.T) {
	tests := []struct {
		state State
		want  bool
	}{
		{StateQueued, false},
		{StateRunning, false},
		{StateSucceeded, true},
		{StateFailed, true},
		{StateCanceled, true},
		{State("unknown"), false},
	}
	for _, tt := range tests {
		if got := tt.state.Terminal(); got != tt.want {
			t.Errorf("%q.Terminal() = %v, want %v", tt.state, got, tt.want)
		}
	}
}

func TestContextCall(t *testing.T) {
	ctx := Context{
		RunID:     "run-1",
		Principal: Principal{TenantID: "tenant-1", UserID: "user-1"},
		Spec:      Spec{AllowedRoots: []string{"/srv/a"}},
	}
	call := ctx.Call()
	if call.RunID != "run-1" || call.Principal.UserID != "user-1" {
		t.Fatalf("call = %+v, want run id and principal", call)
	}
	if len(call.Roots) != 1 || call.Roots[0] != "/srv/a" {
		t.Fatalf("roots = %v, want spec roots", call.Roots)
	}
}

package runmgr_test

import (
	"context"
	"testing"
	"time"

	"simpleagent/internal/agent"
	"simpleagent/internal/run"
	"simpleagent/internal/store/memory"
)

func TestSweepLoopExpiresFinishedRuns(t *testing.T) {
	cfg := testConfig()
	cfg.SweepRetention = time.Nanosecond
	cfg.SweepInterval = 5 * time.Millisecond
	st := memory.New()
	runner := &scriptedRunner{result: agent.Result{Answer: "ok", Reason: agent.StopFinalAnswer}}
	m := newManagerWithStore(t, cfg, runner, st)

	rec := startRun(t, m, "question")
	waitState(t, m, "acme", rec.ID, run.StateSucceeded)

	deadline := time.Now().Add(2 * time.Second)
	for {
		got, err := st.GetRun(context.Background(), "acme", rec.ID)
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if !got.SweptAt.IsZero() {
			if got.Question != "" {
				t.Fatalf("swept run kept its question: %+v", got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("run was never swept: %+v", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

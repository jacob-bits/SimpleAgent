package store

import (
	"context"
	"time"
)

// ErrorReporter receives one call per failed store operation, named by the
// method it came from.
type ErrorReporter interface {
	StoreError(op string)
}

// Observe wraps next so every failed operation is reported. Successful calls
// and their results pass through unchanged, so the wrapper is invisible to
// callers and to the store contract.
func Observe(next Store, reporter ErrorReporter) Store {
	if next == nil || reporter == nil {
		return next
	}
	return observed{Store: next, report: reporter}
}

type observed struct {
	Store
	report ErrorReporter
}

func (o observed) fail(op string, err error) {
	if err != nil {
		o.report.StoreError(op)
	}
}

func (o observed) CreateRun(ctx context.Context, in NewRun) (Run, bool, error) {
	rec, replayed, err := o.Store.CreateRun(ctx, in)
	o.fail("create_run", err)
	return rec, replayed, err
}

func (o observed) GetRun(ctx context.Context, tenantID, id string) (Run, error) {
	rec, err := o.Store.GetRun(ctx, tenantID, id)
	o.fail("get_run", err)
	return rec, err
}

func (o observed) ListRuns(ctx context.Context, tenantID string, q ListQuery) ([]Run, string, error) {
	rows, next, err := o.Store.ListRuns(ctx, tenantID, q)
	o.fail("list_runs", err)
	return rows, next, err
}

func (o observed) StartRun(ctx context.Context, id string, at time.Time) error {
	err := o.Store.StartRun(ctx, id, at)
	o.fail("start_run", err)
	return err
}

func (o observed) Claim(ctx context.Context, workerID string) (Run, bool, error) {
	rec, ok, err := o.Store.Claim(ctx, workerID)
	o.fail("claim", err)
	return rec, ok, err
}

func (o observed) Heartbeat(ctx context.Context, id, workerID string) error {
	err := o.Store.Heartbeat(ctx, id, workerID)
	o.fail("heartbeat", err)
	return err
}

func (o observed) Reap(ctx context.Context, staleAfter time.Duration) (int, error) {
	n, err := o.Store.Reap(ctx, staleAfter)
	o.fail("reap", err)
	return n, err
}

func (o observed) Sweep(ctx context.Context, before time.Time) (int, error) {
	n, err := o.Store.Sweep(ctx, before)
	o.fail("sweep", err)
	return n, err
}

func (o observed) CountQueued(ctx context.Context) (int, error) {
	n, err := o.Store.CountQueued(ctx)
	o.fail("count_queued", err)
	return n, err
}

func (o observed) OldestQueued(ctx context.Context) (time.Time, bool, error) {
	at, ok, err := o.Store.OldestQueued(ctx)
	o.fail("oldest_queued", err)
	return at, ok, err
}

func (o observed) CancelQueued(ctx context.Context, tenantID, id string) (bool, error) {
	done, err := o.Store.CancelQueued(ctx, tenantID, id)
	o.fail("cancel_queued", err)
	return done, err
}

func (o observed) FinishRun(ctx context.Context, id string, out Outcome) error {
	err := o.Store.FinishRun(ctx, id, out)
	o.fail("finish_run", err)
	return err
}

func (o observed) AppendEvent(ctx context.Context, id string, ev Event) (int64, error) {
	seq, err := o.Store.AppendEvent(ctx, id, ev)
	o.fail("append_event", err)
	return seq, err
}

func (o observed) Events(ctx context.Context, tenantID, id string, after int64) ([]RecordedEvent, error) {
	events, err := o.Store.Events(ctx, tenantID, id, after)
	o.fail("events", err)
	return events, err
}

func (o observed) Ledger(ctx context.Context, tenantID, id string) ([]LedgerEntry, error) {
	entries, err := o.Store.Ledger(ctx, tenantID, id)
	o.fail("ledger", err)
	return entries, err
}

func (o observed) Ping(ctx context.Context) error {
	err := o.Store.Ping(ctx)
	o.fail("ping", err)
	return err
}

func (o observed) Close(ctx context.Context) error {
	err := o.Store.Close(ctx)
	o.fail("close", err)
	return err
}

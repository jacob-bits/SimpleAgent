// Package postgres implements store.Store on PostgreSQL.
//
// Every method owns its transaction: callers see complete intents, never half
// a transition. The event stream is the source of truth; the runs row is the
// materialised current state.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"simpleagent/internal/run"
	"simpleagent/internal/store"
	"simpleagent/migrations"
)

// migrateLockKey serialises concurrent migrations across processes. The value
// is arbitrary but must stay stable.
const migrateLockKey int64 = 0x5369_6d70_6c65 // "Simple"

// Config configures Open.
type Config struct {
	DSN            string
	MaxConns       int32
	MinConns       int32
	ConnectTimeout time.Duration
}

// Store is concurrency-safe.
type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

// Open connects and verifies the database. It does not migrate; call Migrate.
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if strings.TrimSpace(cfg.DSN) == "" {
		return nil, errors.New("postgres: dsn is required")
	}
	poolCfg, err := pgxpool.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("postgres: parse dsn: %w", err)
	}
	if cfg.MaxConns > 0 {
		poolCfg.MaxConns = cfg.MaxConns
	}
	if cfg.MinConns > 0 {
		poolCfg.MinConns = cfg.MinConns
	}
	if cfg.ConnectTimeout > 0 {
		poolCfg.ConnConfig.ConnectTimeout = cfg.ConnectTimeout
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: open: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: ping: %w", err)
	}
	return &Store{pool: pool, now: time.Now}, nil
}

// Close implements store.Store.
func (s *Store) Close(context.Context) error {
	s.pool.Close()
	return nil
}

// Ping implements store.Store.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Migrate applies the embedded migrations that are not recorded yet. An
// advisory lock serialises concurrent starters.
func (s *Store) Migrate(ctx context.Context) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("postgres: migrate: acquire: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrateLockKey); err != nil {
		return fmt.Errorf("postgres: migrate: lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", migrateLockKey)
	}()

	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    bigint PRIMARY KEY,
			name       text NOT NULL,
			applied_at timestamptz NOT NULL
		)`); err != nil {
		return fmt.Errorf("postgres: migrate: version table: %w", err)
	}
	applied, err := s.appliedVersions(ctx, conn)
	if err != nil {
		return err
	}

	entries, err := migrations.FS.ReadDir(".")
	if err != nil {
		return fmt.Errorf("postgres: migrate: read dir: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		version, err := migrationVersion(name)
		if err != nil {
			return err
		}
		if applied[version] {
			continue
		}
		sql, err := migrations.FS.ReadFile(name)
		if err != nil {
			return fmt.Errorf("postgres: migrate: read %s: %w", name, err)
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("postgres: migrate %s: begin: %w", name, err)
		}
		// The simple protocol is what allows one file to hold several
		// statements.
		if _, err := tx.Exec(ctx, string(sql), pgx.QueryExecModeSimpleProtocol); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("postgres: migrate %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx,
			"INSERT INTO schema_migrations (version, name, applied_at) VALUES ($1, $2, $3)",
			version, name, s.now()); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("postgres: migrate %s: record: %w", name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("postgres: migrate %s: commit: %w", name, err)
		}
	}
	return nil
}

func (s *Store) appliedVersions(ctx context.Context, conn *pgxpool.Conn) (map[int64]bool, error) {
	rows, err := conn.Query(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("postgres: migrate: list versions: %w", err)
	}
	defer rows.Close()
	applied := make(map[int64]bool)
	for rows.Next() {
		var version int64
		if err := rows.Scan(&version); err != nil {
			return nil, fmt.Errorf("postgres: migrate: scan version: %w", err)
		}
		applied[version] = true
	}
	return applied, rows.Err()
}

func migrationVersion(name string) (int64, error) {
	prefix, _, ok := strings.Cut(name, "_")
	if !ok {
		return 0, fmt.Errorf("postgres: migrate: %q does not start with <version>_", name)
	}
	version, err := strconv.ParseInt(prefix, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("postgres: migrate: %q has a non-numeric version: %w", name, err)
	}
	return version, nil
}

// CreateRun implements store.Store. The key row and the run row commit
// together, so a repeated key never leaves a second run behind.
func (s *Store) CreateRun(ctx context.Context, in store.NewRun) (store.Run, bool, error) {
	scopes := in.Principal.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	scopesJSON, err := json.Marshal(scopes)
	if err != nil {
		return store.Run{}, false, fmt.Errorf("postgres: create run: scopes: %w", err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.Run{}, false, fmt.Errorf("postgres: create run: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	if in.IdempotencyKey != "" {
		tag, err := tx.Exec(ctx, `
			INSERT INTO idempotency_keys (tenant_id, key, request_hash, run_id, created_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (tenant_id, key) DO NOTHING`,
			in.TenantID, in.IdempotencyKey, in.RequestHash, in.ID, in.CreatedAt)
		if err != nil {
			return store.Run{}, false, fmt.Errorf("postgres: create run: key: %w", err)
		}
		if tag.RowsAffected() == 0 {
			var hash, runID string
			err := tx.QueryRow(ctx,
				"SELECT request_hash, run_id FROM idempotency_keys WHERE tenant_id = $1 AND key = $2",
				in.TenantID, in.IdempotencyKey).Scan(&hash, &runID)
			if err != nil {
				return store.Run{}, false, fmt.Errorf("postgres: create run: read key: %w", err)
			}
			if hash != in.RequestHash {
				return store.Run{}, false, store.ErrIdempotencyConflict
			}
			_ = tx.Rollback(ctx)
			rec, err := s.GetRun(ctx, in.TenantID, runID)
			if err != nil {
				return store.Run{}, false, err
			}
			return rec, true, nil
		}
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO runs (id, tenant_id, principal_user, principal_scopes, status, question, created_at, deadline_at)
		VALUES ($1, $2, $3, $4, 'queued', $5, $6, $7)`,
		in.ID, in.TenantID, in.Principal.UserID, scopesJSON, in.Question, in.CreatedAt, in.Deadline)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return store.Run{}, false, store.ErrConflict
		}
		return store.Run{}, false, fmt.Errorf("postgres: create run: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.Run{}, false, fmt.Errorf("postgres: create run: commit: %w", err)
	}
	return store.Run{
		ID:        in.ID,
		TenantID:  in.TenantID,
		Principal: in.Principal,
		State:     run.StateQueued,
		Question:  in.Question,
		CreatedAt: in.CreatedAt,
		Deadline:  in.Deadline,
	}, false, nil
}

const runColumns = `id, tenant_id, principal_user, principal_scopes, status, question, answer,
	stop_reason, steps, duration_ms, failure_code, failure_message,
	created_at, started_at, finished_at, deadline_at, usage_json, swept_at`

// GetRun implements store.Store.
func (s *Store) GetRun(ctx context.Context, tenantID, id string) (store.Run, error) {
	row := s.pool.QueryRow(ctx,
		"SELECT "+runColumns+" FROM runs WHERE id = $1 AND tenant_id = $2", id, tenantID)
	rec, err := scanRun(row)
	if err != nil {
		return store.Run{}, err
	}
	return rec, nil
}

func scanRun(row pgx.Row) (store.Run, error) {
	var (
		rec        store.Run
		userID     string
		scopesJSON []byte
		status     string
		steps      int
		durationMS int64
		failCode   string
		failMsg    string
		started    *time.Time
		finished   *time.Time
		usageJSON  []byte
		swept      *time.Time
	)
	err := row.Scan(&rec.ID, &rec.TenantID, &userID, &scopesJSON, &status, &rec.Question,
		&rec.Answer, &rec.StopReason, &steps, &durationMS, &failCode, &failMsg,
		&rec.CreatedAt, &started, &finished, &rec.Deadline, &usageJSON, &swept)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Run{}, store.ErrNotFound
	}
	if err != nil {
		return store.Run{}, fmt.Errorf("postgres: scan run: %w", err)
	}
	rec.Principal = run.Principal{TenantID: rec.TenantID, UserID: userID}
	if len(scopesJSON) > 0 {
		if err := json.Unmarshal(scopesJSON, &rec.Principal.Scopes); err != nil {
			return store.Run{}, fmt.Errorf("postgres: scan run scopes: %w", err)
		}
	}
	rec.State = run.State(status)
	rec.Steps = steps
	rec.Duration = time.Duration(durationMS) * time.Millisecond
	if started != nil {
		rec.StartedAt = *started
	}
	if finished != nil {
		rec.FinishedAt = *finished
	}
	if failCode != "" {
		rec.Failure = &store.Failure{Code: failCode, Message: failMsg}
	}
	if len(usageJSON) > 0 {
		if err := json.Unmarshal(usageJSON, &rec.Usage); err != nil {
			return store.Run{}, fmt.Errorf("postgres: scan run usage: %w", err)
		}
	}
	if swept != nil {
		rec.SweptAt = *swept
	}
	return rec, nil
}

// StartRun implements store.Store. Claim is the queue-aware successor; this
// transition stays until the runmgr switch lands.
func (s *Store) StartRun(ctx context.Context, id string, at time.Time) error {
	tag, err := s.pool.Exec(ctx,
		"UPDATE runs SET status = 'running', started_at = $2 WHERE id = $1 AND status = 'queued'",
		id, at)
	if err != nil {
		return fmt.Errorf("postgres: start run: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	return s.missedOrConfused(ctx, s.pool, id)
}

// Claim implements store.Store. The subquery picks the oldest queued row and
// skips rows another worker already locked, so concurrent workers never take
// the same run.
func (s *Store) Claim(ctx context.Context, workerID string) (store.Run, bool, error) {
	row := s.pool.QueryRow(ctx, `
		UPDATE runs
		SET status = 'running', worker_id = $1, started_at = now(), heartbeat_at = now()
		WHERE id = (
			SELECT id FROM runs
			WHERE status = 'queued'
			ORDER BY created_at, id
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		RETURNING `+runColumns, workerID)
	rec, err := scanRun(row)
	if errors.Is(err, store.ErrNotFound) {
		return store.Run{}, false, nil
	}
	if err != nil {
		return store.Run{}, false, err
	}
	return rec, true, nil
}

// Heartbeat implements store.Store. Only the claiming worker refreshes a run.
func (s *Store) Heartbeat(ctx context.Context, id, workerID string) error {
	tag, err := s.pool.Exec(ctx,
		"UPDATE runs SET heartbeat_at = now() WHERE id = $1 AND worker_id = $2 AND status = 'running'",
		id, workerID)
	if err != nil {
		return fmt.Errorf("postgres: heartbeat: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	return s.missedOrConfused(ctx, s.pool, id)
}

// Reap implements store.Store. Rows are locked before the update so two
// reapers cannot close the same run, and the terminal event is written in the
// same transaction.
func (s *Store) Reap(ctx context.Context, staleAfter time.Duration) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("postgres: reap: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	rows, err := tx.Query(ctx, `
		WITH stale AS (
			SELECT id FROM runs
			WHERE status = 'running'
			  AND heartbeat_at < now() - ($1 * interval '1 millisecond')
			FOR UPDATE SKIP LOCKED
		)
		UPDATE runs
		SET status = 'interrupted', finished_at = now(),
		    failure_code = 'INTERRUPTED', failure_message = 'worker stopped heartbeating'
		WHERE id IN (SELECT id FROM stale)
		RETURNING id`, staleAfter.Milliseconds())
	if err != nil {
		return 0, fmt.Errorf("postgres: reap: update: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("postgres: reap: scan: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("postgres: reap: rows: %w", err)
	}
	payload, _ := json.Marshal(store.Event{
		Kind:       "stop",
		StopReason: "interrupted",
		Error:      "worker stopped heartbeating",
	})
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `
			INSERT INTO run_events (run_id, seq, at, kind, payload)
			VALUES ($1, (SELECT coalesce(max(seq), 0) + 1 FROM run_events WHERE run_id = $1), now(), 'stop', $2)`, id, payload); err != nil {
			return 0, fmt.Errorf("postgres: reap: event: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("postgres: reap: commit: %w", err)
	}
	return len(ids), nil
}

// sweepBatch bounds one retention transaction; a big table is cleared batch by
// batch instead of holding one long lock.
const sweepBatch = 500

// Sweep implements store.Store. Events go with the prose, the run header and
// its ledger rows stay.
func (s *Store) Sweep(ctx context.Context, before time.Time) (int, error) {
	total := 0
	for {
		n, err := s.sweepBatch(ctx, before)
		if err != nil {
			return total, err
		}
		total += n
		if n < sweepBatch {
			return total, nil
		}
	}
}

func (s *Store) sweepBatch(ctx context.Context, before time.Time) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("postgres: sweep: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	rows, err := tx.Query(ctx, `
		UPDATE runs SET swept_at = now(), question = '', answer = ''
		WHERE id IN (
			SELECT id FROM runs
			WHERE status IN ('succeeded', 'failed', 'canceled', 'interrupted')
			  AND finished_at IS NOT NULL
			  AND finished_at < $1
			  AND swept_at IS NULL
			ORDER BY finished_at
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id`, before, sweepBatch)
	if err != nil {
		return 0, fmt.Errorf("postgres: sweep: mark runs: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("postgres: sweep: scan: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("postgres: sweep: rows: %w", err)
	}
	if len(ids) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return 0, fmt.Errorf("postgres: sweep: commit: %w", err)
		}
		return 0, nil
	}
	if _, err := tx.Exec(ctx, "DELETE FROM run_events WHERE run_id = ANY($1)", ids); err != nil {
		return 0, fmt.Errorf("postgres: sweep: delete events: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("postgres: sweep: commit: %w", err)
	}
	return len(ids), nil
}

// CountQueued implements store.Store.
func (s *Store) CountQueued(ctx context.Context) (int, error) {
	var queued int
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM runs WHERE status = 'queued'").Scan(&queued); err != nil {
		return 0, fmt.Errorf("postgres: count queued: %w", err)
	}
	return queued, nil
}

// OldestQueued implements store.Store.
func (s *Store) OldestQueued(ctx context.Context) (time.Time, bool, error) {
	var at time.Time
	err := s.pool.QueryRow(ctx,
		"SELECT created_at FROM runs WHERE status = 'queued' ORDER BY created_at LIMIT 1").Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("postgres: oldest queued: %w", err)
	}
	return at, true, nil
}

// CancelQueued implements store.Store. The bool reports whether this call made
// the transition, so admission accounting stays exact.
func (s *Store) CancelQueued(ctx context.Context, tenantID, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE runs
		SET status = 'canceled', finished_at = now(),
		    failure_code = 'CANCELED', failure_message = 'run canceled'
		WHERE id = $1 AND tenant_id = $2 AND status = 'queued'`, id, tenantID)
	if err != nil {
		return false, fmt.Errorf("postgres: cancel queued: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return true, nil
	}
	var exists int
	err = s.pool.QueryRow(ctx, "SELECT 1 FROM runs WHERE id = $1 AND tenant_id = $2", id, tenantID).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, store.ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("postgres: cancel queued: look up run: %w", err)
	}
	return false, nil
}

// ListRuns implements store.Store.
func (s *Store) ListRuns(ctx context.Context, tenantID string, q store.ListQuery) ([]store.Run, string, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+runColumns+`
		FROM runs
		WHERE tenant_id = $1
		  AND ($2 = '' OR (created_at, id) < (SELECT created_at, id FROM runs WHERE id = $2))
		ORDER BY created_at DESC, id DESC
		LIMIT $3`, tenantID, q.Cursor, limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("postgres: list runs: %w", err)
	}
	defer rows.Close()

	out := make([]store.Run, 0, limit)
	for rows.Next() {
		rec, err := scanRun(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("postgres: list runs: rows: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = out[len(out)-1].ID
	}
	return out, next, nil
}

// FinishRun implements store.Store. The state transition and the settlement
// row commit together, so a run that finished always billed once.
func (s *Store) FinishRun(ctx context.Context, id string, out store.Outcome) error {
	if !out.State.Terminal() {
		return store.ErrConflict
	}
	var failCode, failMsg string
	if out.Failure != nil {
		failCode, failMsg = out.Failure.Code, out.Failure.Message
	}
	usageJSON, err := json.Marshal(out.Usage)
	if err != nil {
		return fmt.Errorf("postgres: finish run: usage: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: finish run: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	var tenantID string
	err = tx.QueryRow(ctx, `
		UPDATE runs
		SET status = $2, answer = $3, stop_reason = $4, steps = $5, duration_ms = $6,
		    failure_code = $7, failure_message = $8, finished_at = $9, usage_json = $10
		WHERE id = $1 AND status IN ('queued', 'running')
		RETURNING tenant_id`,
		id, string(out.State), out.Answer, out.StopReason, out.Steps,
		out.Duration.Milliseconds(), failCode, failMsg, out.FinishedAt, usageJSON).Scan(&tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.missedOrConfused(ctx, tx, id)
	}
	if err != nil {
		return fmt.Errorf("postgres: finish run: %w", err)
	}
	if entry, ok := out.Settlement(); ok {
		_, err = tx.Exec(ctx, `
			INSERT INTO usage_ledger (tenant_id, run_id, kind, entry_type, quantity, unit, cost_fen, at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			tenantID, id, entry.Kind, entry.EntryType, entry.Quantity, entry.Unit, entry.CostFen, entry.At)
		if err != nil {
			return fmt.Errorf("postgres: finish run: settle usage: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: finish run: commit: %w", err)
	}
	return nil
}

// queryer is the subset of pgxpool.Pool and pgx.Tx missedOrConfused needs.
type queryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// missedOrConfused reports ErrNotFound when the run does not exist and
// ErrConflict when it does but the transition did not apply.
func (s *Store) missedOrConfused(ctx context.Context, q queryer, id string) error {
	var exists int
	err := q.QueryRow(ctx, "SELECT 1 FROM runs WHERE id = $1", id).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("postgres: look up run: %w", err)
	}
	return store.ErrConflict
}

// AppendEvent implements store.Store. The row lock on the run serialises the
// sequence allocation for concurrent appenders.
func (s *Store) AppendEvent(ctx context.Context, id string, ev store.Event) (int64, error) {
	payload, err := json.Marshal(ev)
	if err != nil {
		return 0, fmt.Errorf("postgres: append event: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("postgres: append event: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	var status string
	err = tx.QueryRow(ctx, "SELECT status FROM runs WHERE id = $1 FOR UPDATE", id).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, store.ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("postgres: append event: lock run: %w", err)
	}
	if run.State(status).Terminal() {
		return 0, store.ErrConflict
	}

	var seq int64
	err = tx.QueryRow(ctx, `
		INSERT INTO run_events (run_id, seq, at, kind, payload)
		VALUES ($1, (SELECT coalesce(max(seq), 0) + 1 FROM run_events WHERE run_id = $1), $2, $3, $4)
		RETURNING seq`, id, s.now(), ev.Kind, payload).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("postgres: append event: insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("postgres: append event: commit: %w", err)
	}
	return seq, nil
}

// Events implements store.Store.
func (s *Store) Events(ctx context.Context, tenantID, id string, after int64) ([]store.RecordedEvent, error) {
	var exists int
	err := s.pool.QueryRow(ctx, "SELECT 1 FROM runs WHERE id = $1 AND tenant_id = $2", id, tenantID).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("postgres: events: look up run: %w", err)
	}

	rows, err := s.pool.Query(ctx,
		"SELECT seq, at, payload FROM run_events WHERE run_id = $1 AND seq > $2 ORDER BY seq", id, after)
	if err != nil {
		return nil, fmt.Errorf("postgres: events: query: %w", err)
	}
	defer rows.Close()

	var out []store.RecordedEvent
	for rows.Next() {
		var (
			seq     int64
			at      time.Time
			payload []byte
			ev      store.Event
		)
		if err := rows.Scan(&seq, &at, &payload); err != nil {
			return nil, fmt.Errorf("postgres: events: scan: %w", err)
		}
		if err := json.Unmarshal(payload, &ev); err != nil {
			return nil, fmt.Errorf("postgres: events: decode payload: %w", err)
		}
		out = append(out, store.RecordedEvent{Seq: seq, At: at, Event: ev})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: events: rows: %w", err)
	}
	return out, nil
}

// Ledger implements store.Store. The ledger has no foreign key, so the run
// lookup is what scopes billing rows to their tenant.
func (s *Store) Ledger(ctx context.Context, tenantID, id string) ([]store.LedgerEntry, error) {
	var exists int
	err := s.pool.QueryRow(ctx, "SELECT 1 FROM runs WHERE id = $1 AND tenant_id = $2", id, tenantID).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("postgres: ledger: look up run: %w", err)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT kind, entry_type, quantity, unit, cost_fen, at
		FROM usage_ledger WHERE run_id = $1 AND tenant_id = $2 ORDER BY id`, id, tenantID)
	if err != nil {
		return nil, fmt.Errorf("postgres: ledger: query: %w", err)
	}
	defer rows.Close()

	var out []store.LedgerEntry
	for rows.Next() {
		var entry store.LedgerEntry
		if err := rows.Scan(&entry.Kind, &entry.EntryType, &entry.Quantity, &entry.Unit, &entry.CostFen, &entry.At); err != nil {
			return nil, fmt.Errorf("postgres: ledger: scan: %w", err)
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: ledger: rows: %w", err)
	}
	return out, nil
}

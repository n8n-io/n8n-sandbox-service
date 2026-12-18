// Implement the sandbox record queries on Postgres.

package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

const pgSandboxCols = `id, status, created_at, last_active_at, rootfs_path, socket_path, container_ip, daemon_port, runner_id, runner_http_base_url, runner_control_grpc_addr, tenant_id, ephemeral, egress, kind, name, group_key, options_hash, idle_timeout_ms, max_age_ms, draining_since, drain_deadline, volumes`

type pgExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func (s *PostgresStore) insertSandbox(executor pgExecer, record *SandboxRecord) error {
	const query = `
		INSERT INTO sandboxes
			(` + pgSandboxCols + `)
		VALUES
			($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23)`

	_, err := executor.Exec(query,
		record.ID,
		record.Status,
		record.CreatedAt,
		record.LastActiveAt,
		record.RootfsPath,
		record.SocketPath,
		record.ContainerIP,
		record.DaemonPort,
		record.RunnerID,
		record.RunnerHTTPBase,
		record.RunnerControlGRPCAddr,
		record.TenantID,
		record.Ephemeral,
		record.Egress,
		string(record.Kind),
		record.Name,
		record.Group,
		record.OptionsHash,
		record.IdleTimeoutMs,
		record.MaxAgeMs,
		record.DrainingSince,
		record.DrainDeadline,
		cmp.Or(record.Volumes, "[]"),
	)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation && pgErr.ConstraintName == codeNameIndex {
		return ErrSandboxNameTaken
	}
	if err != nil {
		return fmt.Errorf("store: create sandbox %s: %w", record.ID, err)
	}
	return nil
}

func (s *PostgresStore) Create(record *SandboxRecord) error {
	if err := checkKind(record.Kind); err != nil {
		return err
	}
	if IsAdminTenantID(record.TenantID) {
		return s.insertSandbox(s.db, record)
	}

	// Read committed, whatever the server default: each statement then sees
	// what was committed before it started, so the count below, taken after
	// the row lock, includes every sandbox the previous holder inserted.
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("store: begin create sandbox: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Lock the tenant row so DeleteTenant cannot commit until this insert
	// finishes, and so creates for this tenant count and insert one at a time.
	maxSandboxes, ok, err := lockTenantForUpdate(tx, record.TenantID)
	if err != nil {
		return fmt.Errorf("store: lock tenant %s: %w", record.TenantID, err)
	}
	if !ok {
		return ErrTenantNotFound
	}
	if maxSandboxes > 0 {
		var sandboxCount int64
		if err := tx.QueryRow(`SELECT COUNT(*) FROM sandboxes WHERE tenant_id = $1`, record.TenantID).Scan(&sandboxCount); err != nil {
			return fmt.Errorf("store: count sandboxes by tenant: %w", err)
		}
		if sandboxCount >= int64(maxSandboxes) {
			return ErrTenantQuotaExceeded
		}
	}
	if err := s.insertSandbox(tx, record); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit create sandbox: %w", err)
	}
	return nil
}

// pgPlaceholder returns the placeholder of the nth query argument.
func pgPlaceholder(position int) string { return "$" + strconv.Itoa(position) }

func (s *PostgresStore) GetAnyKind(id string) (*SandboxRecord, error) {
	return s.getSandbox(id, sandboxkind.All()...)
}

func (s *PostgresStore) GetGeneralSandbox(id string) (*SandboxRecord, error) {
	return s.getSandbox(id, sandboxkind.General)
}

func (s *PostgresStore) GetCodeSandbox(id string) (*SandboxRecord, error) {
	return s.getSandbox(id, sandboxkind.Code)
}

// getSandbox returns the record of the sandbox with the given id when it is
// of one of kinds, or nil.
func (s *PostgresStore) getSandbox(id string, kinds ...sandboxkind.Kind) (*SandboxRecord, error) {
	cond, args, err := KindFilter(kinds...).where([]string{"id = $1"}, []any{id}, pgPlaceholder)
	if err != nil {
		return nil, err
	}
	query := `SELECT ` + pgSandboxCols + ` FROM sandboxes WHERE ` + cond
	rec, err := scanRecord(s.db.QueryRow(query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("store: get sandbox %s: %w", id, err)
	}
	return rec, nil
}

func (s *PostgresStore) GetCodeSandboxByName(tenantID, name string) (*SandboxRecord, error) {
	query := `SELECT ` + pgSandboxCols + ` FROM sandboxes
		WHERE tenant_id = $1 AND name = $2 AND kind = 'code' AND draining_since = 0`
	rec, err := scanRecord(s.db.QueryRow(query, tenantID, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get code sandbox by name: %w", err)
	}
	return rec, nil
}

func (s *PostgresStore) ListCodeSandboxesByName(tenantID, name string) ([]*SandboxRecord, error) {
	query := `SELECT ` + pgSandboxCols + ` FROM sandboxes
		WHERE tenant_id = $1 AND name = $2 AND kind = 'code'
		ORDER BY created_at, id`
	return s.querySandboxRecords(query, tenantID, name)
}

func (s *PostgresStore) ListCodeSandboxesByGroup(tenantID, group string) ([]*SandboxRecord, error) {
	query := `SELECT ` + pgSandboxCols + ` FROM sandboxes
		WHERE tenant_id = $1 AND kind = 'code' AND group_key <> '' AND group_key = $2
		ORDER BY created_at, id`
	return s.querySandboxRecords(query, tenantID, group)
}

func (s *PostgresStore) SetCodeSandboxGroupsDraining(ctx context.Context, tenantID string, groups []string, drainingSince, drainDeadline int64) ([]*SandboxRecord, error) {
	if err := checkDrainTimes(drainingSince, drainDeadline); err != nil {
		return nil, err
	}
	// The row locks are in id order, as in RecordActivity, so the two
	// statements cannot deadlock.
	query := `
		WITH locked AS (
			SELECT id
			  FROM sandboxes
			 WHERE tenant_id = $3 AND kind = 'code' AND draining_since = 0
			   AND group_key <> '' AND group_key = ANY($4::text[])
			 ORDER BY id
			   FOR UPDATE
		)
		UPDATE sandboxes SET draining_since = $1, drain_deadline = $2
		 WHERE sandboxes.id IN (SELECT locked.id FROM locked)
		RETURNING ` + pgSandboxCols
	// The transaction is READ COMMITTED, whatever the server default. So a
	// call that waits for the row locks of another call skips the rows that
	// call made draining, and does not fail.
	return newPostgresDialect(s).changedSandboxes(ctx, query, drainingSince, drainDeadline, tenantID, groups)
}

func (s *PostgresStore) SetCodeSandboxDraining(ctx context.Context, id string, drainingSince, drainDeadline int64) ([]*SandboxRecord, error) {
	if err := checkDrainTimes(drainingSince, drainDeadline); err != nil {
		return nil, err
	}
	// The transaction is READ COMMITTED, as in SetCodeSandboxGroupsDraining.
	// So a call that waits for the row lock of another call changes nothing,
	// and does not fail.
	query := `UPDATE sandboxes SET draining_since = $1, drain_deadline = $2
		 WHERE id = $3 AND kind = 'code' AND draining_since = 0
		RETURNING ` + pgSandboxCols
	return newPostgresDialect(s).changedSandboxes(ctx, query, drainingSince, drainDeadline, id)
}

func (s *PostgresStore) SetCodeSandboxDrainingByName(ctx context.Context, tenantID, name string, drainingSince, drainDeadline int64) ([]*SandboxRecord, error) {
	if err := checkDrainTimes(drainingSince, drainDeadline); err != nil {
		return nil, err
	}
	// The transaction is READ COMMITTED, as in SetCodeSandboxDraining. A
	// name has at most one sandbox that is not draining, so the statement
	// locks at most one row.
	query := `UPDATE sandboxes SET draining_since = $1, drain_deadline = $2
		 WHERE tenant_id = $3 AND name = $4 AND kind = 'code' AND draining_since = 0
		RETURNING ` + pgSandboxCols
	return newPostgresDialect(s).changedSandboxes(ctx, query, drainingSince, drainDeadline, tenantID, name)
}

func (s *PostgresStore) UpdateStatus(id, status string) error {
	const query = `UPDATE sandboxes SET status = $1 WHERE id = $2`
	if _, err := s.db.Exec(query, status, id); err != nil {
		return fmt.Errorf("store: update status for %s: %w", id, err)
	}
	return nil
}

func (s *PostgresStore) RecordActivity(ctx context.Context, lastActiveAt map[string]int64) error {
	if len(lastActiveAt) == 0 {
		return nil
	}
	ids := make([]string, 0, len(lastActiveAt))
	ats := make([]int64, 0, len(lastActiveAt))
	for id, at := range lastActiveAt {
		ids = append(ids, id)
		ats = append(ats, at)
	}
	// Rows that another API pod already moved past the given time are left
	// alone. Each API pod writes a batch like this, so the rows are locked in id
	// order: two batches that share sandboxes then cannot deadlock.
	const query = `
		WITH batch AS (
			SELECT * FROM unnest($1::text[], $2::bigint[]) AS b(id, at)
		), locked AS (
			SELECT s.id, b.at
			  FROM sandboxes s JOIN batch b ON b.id = s.id
			 WHERE s.last_active_at < b.at OR s.status <> 'running'
			 ORDER BY s.id
			   FOR UPDATE OF s
		)
		UPDATE sandboxes s
		   SET last_active_at = GREATEST(s.last_active_at, locked.at), status = 'running'
		  FROM locked
		 WHERE s.id = locked.id`
	if _, err := s.db.ExecContext(ctx, query, ids, ats); err != nil {
		return fmt.Errorf("store: record activity for %d sandboxes: %w", len(ids), err)
	}
	return nil
}

func (s *PostgresStore) Delete(id string) error {
	const query = `DELETE FROM sandboxes WHERE id = $1`
	if _, err := s.db.Exec(query, id); err != nil {
		return fmt.Errorf("store: delete sandbox %s: %w", id, err)
	}
	return nil
}

func (s *PostgresStore) LockSandbox(ctx context.Context, id string) (func(), error) {
	conn, err := s.lockDB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("store: acquire conn for sandbox lock: %w", err)
	}
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("store: begin sandbox lock transaction: %w", err)
	}
	unlock := func() {
		_ = tx.Rollback()
		_ = conn.Close()
	}
	lockID := "sandbox:" + id
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockID); err != nil {
		unlock()
		return nil, fmt.Errorf("store: lock sandbox %s: %w", id, err)
	}
	return unlock, nil
}

func (s *PostgresStore) ListForIdleReapDelete(cutoff int64) ([]*SandboxRecord, error) {
	query := `SELECT ` + pgSandboxCols + `
		FROM sandboxes
		WHERE status = 'stopped'
		  AND last_active_at <= $1`
	return s.querySandboxRecords(query, cutoff)
}

func (s *PostgresStore) ListForIdleReapStop(cutoff int64, ephemeral bool) ([]*SandboxRecord, error) {
	query := `SELECT ` + pgSandboxCols + `
		FROM sandboxes
		WHERE status = 'running'
		  AND last_active_at <= $1
		  AND ephemeral = $2
		  AND kind <> 'code'`
	return s.querySandboxRecords(query, cutoff, ephemeral)
}

func (s *PostgresStore) ListCodeSandboxesPastDrainDeadline(now int64) ([]*SandboxRecord, error) {
	query := `SELECT ` + pgSandboxCols + `
		FROM sandboxes
		WHERE sandboxes.kind = 'code'
		  AND sandboxes.drain_deadline <> 0
		  AND sandboxes.drain_deadline <= $1`
	return s.querySandboxRecords(query, now)
}

func (s *PostgresStore) ListForIdleCodeDelete(cutoff, fallbackSeconds int64) ([]*SandboxRecord, error) {
	query := `SELECT ` + pgSandboxCols + `
		FROM sandboxes
		WHERE status = 'running' AND kind = 'code'
		  AND last_active_at <= $1 - (CASE
		      WHEN idle_timeout_ms > 0 THEN (idle_timeout_ms - 1) / 1000 + 1
		      ELSE NULLIF($2::bigint, 0)
		  END)`
	return s.querySandboxRecords(query, cutoff, fallbackSeconds)
}

func (s *PostgresStore) querySandboxRecords(query string, args ...any) ([]*SandboxRecord, error) {
	return scanSandboxRecords(s.db.Query(query, args...))
}

func (s *PostgresStore) Count(filter SandboxFilter) (int64, error) {
	cond, args, err := filter.where(nil, nil, pgPlaceholder)
	if err != nil {
		return 0, err
	}
	query := `SELECT COUNT(*) FROM sandboxes`
	if cond != "" {
		query += ` WHERE ` + cond
	}
	var count int64
	if err := s.db.QueryRow(query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: count sandboxes: %w", err)
	}
	return count, nil
}

func (s *PostgresStore) List(filter SandboxFilter) ([]*SandboxRecord, error) {
	cond, args, err := filter.where(nil, nil, pgPlaceholder)
	if err != nil {
		return nil, err
	}
	query := `SELECT ` + pgSandboxCols + ` FROM sandboxes`
	if cond != "" {
		query += ` WHERE ` + cond
	}
	query += ` ORDER BY created_at DESC`
	return s.querySandboxRecords(query, args...)
}

// Implement the sandbox record queries on SQLite.

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"

	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const sqliteSandboxCols = `id, status, created_at, last_active_at, rootfs_path, socket_path, container_ip, daemon_port, runner_id, runner_http_base_url, runner_control_grpc_addr, tenant_id, ephemeral, egress, kind, name, group_key, options_hash, idle_timeout_ms, max_age_ms, draining_since, drain_deadline, volumes`

type sqliteExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *SQLiteStore) insertSandbox(executor sqliteExecer, record *SandboxRecord) error {
	const query = `
		INSERT INTO sandboxes
			(` + sqliteSandboxCols + `)
		VALUES
			(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	_, err := executor.ExecContext(context.Background(), query,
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
		record.Volumes,
	)
	if isSQLiteCodeNameConflict(err) {
		return ErrSandboxNameTaken
	}
	if err != nil {
		return fmt.Errorf("store: create sandbox %s: %w", record.ID, err)
	}
	return nil
}

// isSQLiteCodeNameConflict reports whether err is a violation of the code
// name index. SQLite names the columns, not the index, of a partial index.
func isSQLiteCodeNameConflict(err error) bool {
	var serr *sqlite.Error
	return errors.As(err, &serr) &&
		serr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE &&
		strings.Contains(serr.Error(), "sandboxes.tenant_id, sandboxes.name")
}

func (s *SQLiteStore) Create(record *SandboxRecord) error {
	if err := checkKind(record.Kind); err != nil {
		return err
	}
	if IsAdminTenantID(record.TenantID) {
		return s.insertSandbox(s.db, record)
	}

	// BEGIN IMMEDIATE write-locks the DB so DeleteTenant cannot interleave
	// after its emptiness check, and so creates count and insert one at a time.
	conn, err := s.beginImmediate()
	if err != nil {
		return fmt.Errorf("store: begin create sandbox: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			rollbackConn(conn)
		}
	}()

	var maxSandboxes int
	err = conn.QueryRowContext(context.Background(), `SELECT max_sandboxes FROM tenants WHERE id = ?`, record.TenantID).Scan(&maxSandboxes)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTenantNotFound
	}
	if err != nil {
		return fmt.Errorf("store: get tenant %s: %w", record.TenantID, err)
	}
	if maxSandboxes > 0 {
		var sandboxCount int64
		if err := conn.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM sandboxes WHERE tenant_id = ?`, record.TenantID).Scan(&sandboxCount); err != nil {
			return fmt.Errorf("store: count sandboxes by tenant: %w", err)
		}
		if sandboxCount >= int64(maxSandboxes) {
			return ErrTenantQuotaExceeded
		}
	}
	if err := s.insertSandbox(conn, record); err != nil {
		return err
	}
	if err := commitConn(conn); err != nil {
		return fmt.Errorf("store: commit create sandbox: %w", err)
	}
	committed = true
	return nil
}

// sqlitePlaceholder returns the placeholder of a query argument.
func sqlitePlaceholder(int) string { return "?" }

func (s *SQLiteStore) GetAnyKind(id string) (*SandboxRecord, error) {
	return s.getSandbox(id, sandboxkind.All()...)
}

func (s *SQLiteStore) GetGeneralSandbox(id string) (*SandboxRecord, error) {
	return s.getSandbox(id, sandboxkind.General)
}

func (s *SQLiteStore) GetCodeSandbox(id string) (*SandboxRecord, error) {
	return s.getSandbox(id, sandboxkind.Code)
}

// getSandbox returns the record of the sandbox with the given id when it is
// of one of kinds, or nil.
func (s *SQLiteStore) getSandbox(id string, kinds ...sandboxkind.Kind) (*SandboxRecord, error) {
	cond, args, err := KindFilter(kinds...).where([]string{"id = ?"}, []any{id}, sqlitePlaceholder)
	if err != nil {
		return nil, err
	}
	query := `SELECT ` + sqliteSandboxCols + ` FROM sandboxes WHERE ` + cond
	rec, err := scanRecord(s.db.QueryRow(query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("store: get sandbox %s: %w", id, err)
	}
	return rec, nil
}

func (s *SQLiteStore) GetCodeSandboxByName(tenantID, name string) (*SandboxRecord, error) {
	query := `SELECT ` + sqliteSandboxCols + ` FROM sandboxes
		WHERE tenant_id = ? AND name = ? AND kind = 'code' AND draining_since = 0`
	rec, err := scanRecord(s.db.QueryRow(query, tenantID, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get code sandbox by name: %w", err)
	}
	return rec, nil
}

func (s *SQLiteStore) ListCodeSandboxesByName(tenantID, name string) ([]*SandboxRecord, error) {
	query := `SELECT ` + sqliteSandboxCols + ` FROM sandboxes
		WHERE tenant_id = ? AND name = ? AND kind = 'code'
		ORDER BY created_at, id`
	return s.querySandboxRecords(query, tenantID, name)
}

func (s *SQLiteStore) ListCodeSandboxesByGroup(tenantID, group string) ([]*SandboxRecord, error) {
	query := `SELECT ` + sqliteSandboxCols + ` FROM sandboxes
		WHERE tenant_id = ? AND kind = 'code' AND group_key <> '' AND group_key = ?
		ORDER BY created_at, id`
	return s.querySandboxRecords(query, tenantID, group)
}

func (s *SQLiteStore) SetCodeSandboxGroupsDraining(ctx context.Context, tenantID string, groups []string, drainingSince, drainDeadline int64) ([]*SandboxRecord, error) {
	if err := checkDrainTimes(drainingSince, drainDeadline); err != nil {
		return nil, err
	}
	groupList, err := json.Marshal(groups)
	if err != nil {
		return nil, fmt.Errorf("store: set code sandbox groups draining: %w", err)
	}
	query := `UPDATE sandboxes SET draining_since = ?, drain_deadline = ?
		WHERE tenant_id = ? AND kind = 'code' AND draining_since = 0
		  AND group_key <> '' AND group_key IN (SELECT value FROM json_each(?))
		RETURNING ` + sqliteSandboxCols
	return newSQLiteDialect(s).changedSandboxes(ctx, query, drainingSince, drainDeadline, tenantID, string(groupList))
}

func (s *SQLiteStore) SetCodeSandboxDraining(ctx context.Context, id string, drainingSince, drainDeadline int64) ([]*SandboxRecord, error) {
	if err := checkDrainTimes(drainingSince, drainDeadline); err != nil {
		return nil, err
	}
	query := `UPDATE sandboxes SET draining_since = ?, drain_deadline = ?
		WHERE id = ? AND kind = 'code' AND draining_since = 0
		RETURNING ` + sqliteSandboxCols
	return newSQLiteDialect(s).changedSandboxes(ctx, query, drainingSince, drainDeadline, id)
}

func (s *SQLiteStore) SetCodeSandboxDrainingByName(ctx context.Context, tenantID, name string, drainingSince, drainDeadline int64) ([]*SandboxRecord, error) {
	if err := checkDrainTimes(drainingSince, drainDeadline); err != nil {
		return nil, err
	}
	query := `UPDATE sandboxes SET draining_since = ?, drain_deadline = ?
		WHERE tenant_id = ? AND name = ? AND kind = 'code' AND draining_since = 0
		RETURNING ` + sqliteSandboxCols
	return newSQLiteDialect(s).changedSandboxes(ctx, query, drainingSince, drainDeadline, tenantID, name)
}

func (s *SQLiteStore) UpdateStatus(id, status string) error {
	const query = `UPDATE sandboxes SET status = ? WHERE id = ?`
	if _, err := s.db.Exec(query, status, id); err != nil {
		return fmt.Errorf("store: update status for %s: %w", id, err)
	}
	return nil
}

func (s *SQLiteStore) RecordActivity(ctx context.Context, lastActiveAt map[string]int64) error {
	if len(lastActiveAt) == 0 {
		return nil
	}
	batch, err := json.Marshal(lastActiveAt)
	if err != nil {
		return fmt.Errorf("store: record activity: %w", err)
	}
	const query = `
		UPDATE sandboxes
		   SET last_active_at = MAX(sandboxes.last_active_at, b.at), status = 'running'
		  FROM (SELECT key AS id, value AS at FROM json_each(?)) AS b
		 WHERE sandboxes.id = b.id
		   AND (sandboxes.last_active_at < b.at OR sandboxes.status <> 'running')`
	if _, err := s.db.ExecContext(ctx, query, string(batch)); err != nil {
		return fmt.Errorf("store: record activity for %d sandboxes: %w", len(lastActiveAt), err)
	}
	return nil
}

func (s *SQLiteStore) Delete(id string) error {
	const query = `DELETE FROM sandboxes WHERE id = ?`
	if _, err := s.db.Exec(query, id); err != nil {
		return fmt.Errorf("store: delete sandbox %s: %w", id, err)
	}
	return nil
}

func (s *SQLiteStore) LockSandbox(ctx context.Context, id string) (func(), error) {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(id))
	lock := s.sandboxLocks[hash.Sum32()%uint32(len(s.sandboxLocks))]
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *SQLiteStore) ListForIdleReapDelete(cutoff int64) ([]*SandboxRecord, error) {
	query := `SELECT ` + sqliteSandboxCols + `
		FROM sandboxes
		WHERE status = 'stopped'
		  AND last_active_at <= ?`
	return s.querySandboxRecords(query, cutoff)
}

func (s *SQLiteStore) ListForIdleReapStop(cutoff int64, ephemeral bool) ([]*SandboxRecord, error) {
	query := `SELECT ` + sqliteSandboxCols + `
		FROM sandboxes
		WHERE status = 'running'
		  AND last_active_at <= ?
		  AND ephemeral = ?
		  AND kind <> 'code'`
	return s.querySandboxRecords(query, cutoff, ephemeral)
}

func (s *SQLiteStore) ListCodeSandboxesPastDrainDeadline(now int64) ([]*SandboxRecord, error) {
	query := `SELECT ` + sqliteSandboxCols + `
		FROM sandboxes
		WHERE sandboxes.kind = 'code'
		  AND sandboxes.drain_deadline <> 0
		  AND sandboxes.drain_deadline <= ?`
	return s.querySandboxRecords(query, now)
}

func (s *SQLiteStore) ListForIdleCodeDelete(cutoff, fallbackSeconds int64) ([]*SandboxRecord, error) {
	query := `SELECT ` + sqliteSandboxCols + `
		FROM sandboxes
		WHERE status = 'running' AND kind = 'code'
		  AND last_active_at <= ? - (CASE
		      WHEN idle_timeout_ms > 0 THEN (idle_timeout_ms - 1) / 1000 + 1
		      ELSE NULLIF(?, 0)
		  END)`
	return s.querySandboxRecords(query, cutoff, fallbackSeconds)
}

func (s *SQLiteStore) querySandboxRecords(query string, args ...any) ([]*SandboxRecord, error) {
	return scanSandboxRecords(s.db.Query(query, args...))
}

func (s *SQLiteStore) Count(filter SandboxFilter) (int64, error) {
	cond, args, err := filter.where(nil, nil, sqlitePlaceholder)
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

func (s *SQLiteStore) List(filter SandboxFilter) ([]*SandboxRecord, error) {
	cond, args, err := filter.where(nil, nil, sqlitePlaceholder)
	if err != nil {
		return nil, err
	}
	query := `SELECT ` + sqliteSandboxCols + ` FROM sandboxes`
	if cond != "" {
		query += ` WHERE ` + cond
	}
	query += ` ORDER BY created_at DESC`
	return s.querySandboxRecords(query, args...)
}

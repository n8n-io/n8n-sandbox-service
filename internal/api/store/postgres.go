// Open and migrate the Postgres store and coordinate idle sweeps across API pods.

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/n8n-io/sandbox-service/internal/api/config"
)

// pgUniqueViolation is the SQLSTATE of a unique constraint violation.
const pgUniqueViolation = "23505"

// PostgresStore wraps a *sql.DB backed by Postgres.
type PostgresStore struct {
	db     *sql.DB
	lockDB *sql.DB
}

// openPostgres returns a pool that connects with cfg. It parses cfg for each
// connection, so that a replaced TLS file is read.
func openPostgres(cfg config.PostgresConfig) *sql.DB {
	return stdlib.OpenDB(pgx.ConnConfig{}, stdlib.OptionBeforeConnect(func(_ context.Context, connConfig *pgx.ConnConfig) error {
		parsed, err := cfg.ConnConfig()
		if err != nil {
			return err
		}
		*connConfig = *parsed
		return nil
	}))
}

// NewPostgres opens Postgres using cfg, runs schema migrations, and returns a ready store.
func NewPostgres(cfg config.PostgresConfig) (*PostgresStore, error) {
	db := openPostgres(cfg)
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping postgres: %w", err)
	}

	if _, err := db.Exec(postgresSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: run sandboxes schema: %w", err)
	}
	if _, err := db.Exec(postgresAddTenantIDCol); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: add tenant_id column: %w", err)
	}
	if _, err := db.Exec(postgresBackfillAdminTenantID); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: backfill admin tenant_id: %w", err)
	}
	if _, err := db.Exec(postgresAddEphemeralCol); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: add ephemeral column: %w", err)
	}
	if _, err := db.Exec(postgresAddEgressCol); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: add egress column: %w", err)
	}
	if _, err := db.Exec(postgresAddCodeSandboxCols); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: add code sandbox columns: %w", err)
	}
	if _, err := db.Exec(postgresCommentCodeSandboxCols); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: comment code sandbox columns: %w", err)
	}
	if _, err := db.Exec(postgresSandboxCodeNameIndex); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: sandboxes code name index: %w", err)
	}
	if _, err := db.Exec(postgresSandboxGroupIndex); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: sandboxes group index: %w", err)
	}
	if _, err := db.Exec(postgresSandboxDrainDeadlineIndex); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: sandboxes drain deadline index: %w", err)
	}
	if _, err := db.Exec(postgresSandboxTenantIndex); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: sandboxes tenant index: %w", err)
	}
	if _, err := db.Exec(postgresRunnersSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: run runners schema: %w", err)
	}
	if _, err := db.Exec(postgresAddRunnerCordonCols); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: add runners cordon columns: %w", err)
	}
	if _, err := db.Exec(postgresTenantsSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: run tenants schema: %w", err)
	}
	for _, statement := range postgresSharedVolumesSchema {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("store: run shared volumes schema: %w", err)
		}
	}

	lockDB := openPostgres(cfg)
	lockPoolSize := cfg.LockPoolSize
	if lockPoolSize <= 0 {
		lockPoolSize = config.SandboxLockPoolSize(0)
	}
	lockDB.SetMaxOpenConns(lockPoolSize)
	lockDB.SetMaxIdleConns(1)
	lockDB.SetConnMaxLifetime(30 * time.Minute)
	if err := lockDB.Ping(); err != nil {
		_ = lockDB.Close()
		_ = db.Close()
		return nil, fmt.Errorf("store: ping postgres lock pool: %w", err)
	}

	slog.Debug("store: opened postgres database", "host", cfg.Host, "db", cfg.Database)
	return &PostgresStore{db: db, lockDB: lockDB}, nil
}

// DB returns the underlying database handle (for registry and sweeper lock).
func (s *PostgresStore) DB() *sql.DB { return s.db }

func (s *PostgresStore) Backend() Backend { return BackendPostgres }

func (s *PostgresStore) Close() error { return errors.Join(s.db.Close(), s.lockDB.Close()) }

// SweepLockKey identifies a Postgres advisory lock for one idle sweep.
type SweepLockKey int64

const (
	// Keep the original key so older API pods still exclude general sweeps.
	GeneralIdleSweepLock SweepLockKey = 8675309
	CodeIdleSweepLock    SweepLockKey = 8675310
)

// TryRun acquires a session advisory lock on a dedicated connection, runs fn if the
// lock is granted, then releases the lock. Returns (false, nil) when another holder
// has the lock.
func TryRun(ctx context.Context, db *sql.DB, key SweepLockKey, fn func() error) (ran bool, err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("store: acquire conn for advisory lock: %w", err)
	}
	defer conn.Close()

	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil {
		return false, fmt.Errorf("store: try advisory lock: %w", err)
	}
	if !locked {
		return false, nil
	}

	defer func() {
		_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, key)
	}()

	if err := fn(); err != nil {
		return true, err
	}
	return true, nil
}

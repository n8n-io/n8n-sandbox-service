// Keep the runner registry in Postgres, so that all API pods see the same
// runners.

package registry

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PostgresRegistry tracks runners in Postgres (multi API pod mode).
type PostgresRegistry struct {
	db             *sql.DB
	heartbeatGrace time.Duration
}

// NewPostgres returns a registry backed by the runners table in Postgres.
func NewPostgres(db *sql.DB, heartbeatGrace time.Duration) *PostgresRegistry {
	if heartbeatGrace <= 0 {
		heartbeatGrace = 45 * time.Second
	}
	return &PostgresRegistry{db: db, heartbeatGrace: heartbeatGrace}
}

func (r *PostgresRegistry) Upsert(id, httpBaseURL, controlGRPCAddr string, healthy, cordoned bool, capTotal, capUsed, capStopped int32) {
	if id == "" || httpBaseURL == "" {
		return
	}
	httpBaseURL = strings.TrimRight(httpBaseURL, "/")
	controlGRPCAddr = strings.TrimSpace(controlGRPCAddr)
	const query = `
		INSERT INTO runners
			(id, http_base_url, control_grpc_addr, healthy, cordoned, capacity_total, capacity_used, capacity_stopped, last_seen)
		VALUES
			($1, $2, $3, $4, $5, $6, $7, $8, now())
		ON CONFLICT (id) DO UPDATE SET
			http_base_url = EXCLUDED.http_base_url,
			control_grpc_addr = EXCLUDED.control_grpc_addr,
			healthy = EXCLUDED.healthy,
			cordoned = EXCLUDED.cordoned,
			cordoned_by = CASE WHEN EXCLUDED.cordoned OR runners.cordoned_at > now() - ($9 * interval '1 second')
				THEN runners.cordoned_by ELSE '' END,
			cordoned_at = CASE WHEN EXCLUDED.cordoned OR runners.cordoned_at > now() - ($9 * interval '1 second')
				THEN runners.cordoned_at ELSE NULL END,
			capacity_total = EXCLUDED.capacity_total,
			capacity_used = EXCLUDED.capacity_used,
			capacity_stopped = EXCLUDED.capacity_stopped,
			last_seen = now()`
	_, _ = r.db.Exec(query, id, httpBaseURL, controlGRPCAddr, healthy, cordoned, capTotal, capUsed, capStopped, int64(cordonOwnerSettle.Seconds()))
}

func (r *PostgresRegistry) ClaimCordon(id string, claimant CordonClaimant) (bool, error) {
	const query = `
		UPDATE runners SET
			cordoned_by = $2,
			cordoned_at = CASE WHEN cordoned_by = $2 AND cordoned_at IS NOT NULL THEN cordoned_at ELSE now() END
		WHERE id = $1
		  AND ($3 OR cordoned_by = $2 OR (cordoned_by = '' AND NOT cordoned))`
	res, err := r.db.Exec(query, id, claimant.Name, claimant.MayTakeOver)
	if err != nil {
		return false, fmt.Errorf("registry: claim cordon of %s: %w", id, err)
	}
	updated, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("registry: claim cordon of %s: %w", id, err)
	}
	return updated == 1, nil
}

func (r *PostgresRegistry) ReleaseCordon(id string, claimant CordonClaimant) (bool, error) {
	const query = `
		UPDATE runners SET
			cordoned_by = CASE WHEN $3 OR cordoned_by IN ('', $2) THEN '' ELSE cordoned_by END,
			cordoned_at = CASE WHEN $3 OR cordoned_by IN ('', $2) THEN NULL ELSE cordoned_at END
		WHERE id = $1
		RETURNING cordoned_by = ''`
	var released bool
	err := r.db.QueryRow(query, id, claimant.Name, claimant.MayTakeOver).Scan(&released)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("registry: release cordon of %s: %w", id, err)
	}
	return released, nil
}

// Remove is a no-op for Postgres; stale runners are detected via last_seen.
func (r *PostgresRegistry) Remove(id string) {}

func (r *PostgresRegistry) Get(id string) (*Runner, bool) {
	const query = `
		SELECT id, http_base_url, control_grpc_addr, healthy, cordoned, cordoned_by, cordoned_at, capacity_total, capacity_used, capacity_stopped, last_seen
		FROM runners
		WHERE id = $1`
	row := r.db.QueryRow(query, id)
	run, err := scanRunner(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false
		}
		return nil, false
	}
	return run, true
}

func (r *PostgresRegistry) GoneLongEnough(runnerID string, buffer time.Duration, now time.Time) bool {
	if runnerID == "" || buffer <= 0 {
		return false
	}
	const query = `SELECT last_seen FROM runners WHERE id = $1`
	var lastSeen time.Time
	err := r.db.QueryRow(query, runnerID).Scan(&lastSeen)
	if err != nil {
		return errors.Is(err, sql.ErrNoRows)
	}
	return !now.Before(lastSeen.Add(buffer))
}

func (r *PostgresRegistry) Len() int {
	graceSec := int64(r.heartbeatGrace.Seconds())
	const query = `
		SELECT COUNT(*)
		FROM runners
		WHERE last_seen >= now() - ($1 * interval '1 second')`
	var count int
	if err := r.db.QueryRow(query, graceSec).Scan(&count); err != nil {
		return 0
	}
	return count
}

func (r *PostgresRegistry) List() ([]Runner, error) {
	const query = `
		SELECT id, http_base_url, control_grpc_addr, healthy, cordoned, cordoned_by, cordoned_at, capacity_total, capacity_used, capacity_stopped, last_seen
		FROM runners
		ORDER BY id COLLATE "C"`
	rows, err := r.db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("registry: list runners: %w", err)
	}
	defer rows.Close()

	out := []Runner{}
	for rows.Next() {
		run, err := scanRunner(rows)
		if err != nil {
			return nil, fmt.Errorf("registry: scan runner: %w", err)
		}
		out = append(out, *run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("registry: list runners: %w", err)
	}
	return out, nil
}

// PickWeightedByFreeSlots takes no row lock: a lock would hide runners with
// room from the picks and heartbeats that overlap this one.
func (r *PostgresRegistry) PickWeightedByFreeSlots(exclude ...string) (*Runner, error) {
	graceSec := int64(r.heartbeatGrace.Seconds())
	// Never nil: pgx sends a nil slice as NULL, and NOT (id = ANY(NULL)) would
	// exclude every runner.
	excluded := append([]string{}, exclude...)

	const query = `
		SELECT id, http_base_url, control_grpc_addr, healthy, cordoned, cordoned_by, cordoned_at, capacity_total, capacity_used, capacity_stopped, last_seen
		FROM runners
		WHERE healthy = true
		  AND cordoned = false
		  AND last_seen >= now() - ($1 * interval '1 second')
		  AND (capacity_total <= 0 OR capacity_used < capacity_total)
		  AND NOT (id = ANY($2))`

	rows, err := r.db.Query(query, graceSec, excluded)
	if err != nil {
		return nil, fmt.Errorf("registry: pick runner: %w", err)
	}
	defer rows.Close()

	var candidates []*Runner
	for rows.Next() {
		run, err := scanRunner(rows)
		if err != nil {
			return nil, fmt.Errorf("registry: scan runner: %w", err)
		}
		candidates = append(candidates, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("registry: pick runner: %w", err)
	}
	return pickWeightedByFreeSlots(candidates)
}

type runnerScanner interface {
	Scan(dest ...any) error
}

func scanRunner(row runnerScanner) (*Runner, error) {
	var run Runner
	var cordonedAt sql.NullTime
	err := row.Scan(
		&run.ID,
		&run.HTTPBaseURL,
		&run.ControlGRPCAddr,
		&run.Healthy,
		&run.Cordoned,
		&run.CordonedBy,
		&cordonedAt,
		&run.CapacityTotal,
		&run.CapacityUsed,
		&run.CapacityStopped,
		&run.LastSeen,
	)
	if err != nil {
		return nil, err
	}
	run.CordonedAt = cordonedAt.Time
	return &run, nil
}

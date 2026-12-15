// This file implements the tenant queries on Postgres.

package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// lockTenantForUpdate takes a row lock on tenants.id until tx ends and returns
// the tenant's max_sandboxes. ok is false when the tenant row does not exist.
func lockTenantForUpdate(tx *sql.Tx, id string) (maxSandboxes int, ok bool, err error) {
	err = tx.QueryRow(`SELECT max_sandboxes FROM tenants WHERE id = $1 FOR UPDATE`, id).Scan(&maxSandboxes)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return maxSandboxes, true, nil
}

func (s *PostgresStore) CreateTenant(tenant *Tenant) error {
	const query = `INSERT INTO tenants (id, name, external_ref, max_sandboxes, created_at) VALUES ($1, $2, $3, $4, $5)`
	_, err := s.db.Exec(query, tenant.ID, tenant.Name, tenant.ExternalRef, tenant.MaxSandboxes, tenant.CreatedAt)
	if err != nil {
		return fmt.Errorf("store: create tenant %s: %w", tenant.ID, err)
	}
	return nil
}

func (s *PostgresStore) CreateTenantWithAPIKey(tenant *Tenant, apiKey *APIKey) error {
	if apiKey.TenantID != tenant.ID {
		return ErrAPIKeyTenantMismatch
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin tenant+key: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const tenantQ = `INSERT INTO tenants (id, name, external_ref, max_sandboxes, created_at) VALUES ($1, $2, $3, $4, $5)`
	if _, err := tx.Exec(tenantQ, tenant.ID, tenant.Name, tenant.ExternalRef, tenant.MaxSandboxes, tenant.CreatedAt); err != nil {
		return fmt.Errorf("store: create tenant %s: %w", tenant.ID, err)
	}
	var revoked any
	if apiKey.RevokedAt > 0 {
		revoked = apiKey.RevokedAt
	}
	const keyQ = `INSERT INTO api_keys (id, tenant_id, key_hash, prefix, created_at, revoked_at) VALUES ($1, $2, $3, $4, $5, $6)`
	if _, err := tx.Exec(keyQ, apiKey.ID, apiKey.TenantID, apiKey.KeyHash, apiKey.Prefix, apiKey.CreatedAt, revoked); err != nil {
		return fmt.Errorf("store: create api key %s: %w", apiKey.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit tenant+key: %w", err)
	}
	return nil
}

func (s *PostgresStore) GetTenant(id string) (*Tenant, error) {
	row := s.db.QueryRow(`SELECT id, name, external_ref, max_sandboxes, created_at FROM tenants WHERE id = $1`, id)
	tenant, err := scanTenant(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("store: get tenant %s: %w", id, err)
	}
	return tenant, nil
}

func (s *PostgresStore) ListTenants() ([]*Tenant, error) {
	rows, err := s.db.Query(`SELECT id, name, external_ref, max_sandboxes, created_at FROM tenants ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("store: list tenants: %w", err)
	}
	defer rows.Close()
	var out []*Tenant
	for rows.Next() {
		tenant, err := scanTenant(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list tenants scan: %w", err)
		}
		out = append(out, tenant)
	}
	return out, rows.Err()
}

func (s *PostgresStore) UpdateTenantLimits(id string, maxSandboxes int) error {
	res, err := s.db.Exec(`UPDATE tenants SET max_sandboxes = $1 WHERE id = $2`, maxSandboxes, id)
	if err != nil {
		return fmt.Errorf("store: update tenant %s limits: %w", id, err)
	}
	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update tenant %s limits: %w", id, err)
	}
	if rowsAffected == 0 {
		return ErrTenantNotFound
	}
	return nil
}

func (s *PostgresStore) DeleteTenant(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin delete tenant: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Lock the tenant row so a concurrent Create cannot insert a sandbox after
	// the emptiness check and before this delete commits.
	_, ok, err := lockTenantForUpdate(tx, id)
	if err != nil {
		return fmt.Errorf("store: lock tenant %s: %w", id, err)
	}
	if !ok {
		return nil
	}

	var sandboxCount int64
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sandboxes WHERE tenant_id = $1`, id).Scan(&sandboxCount); err != nil {
		return fmt.Errorf("store: count sandboxes by tenant: %w", err)
	}
	if sandboxCount > 0 {
		return ErrTenantHasSandboxes
	}
	// api_keys cascade via ON DELETE CASCADE
	if _, err := tx.Exec(`DELETE FROM tenants WHERE id = $1`, id); err != nil {
		return fmt.Errorf("store: delete tenant %s: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit delete tenant: %w", err)
	}
	return nil
}

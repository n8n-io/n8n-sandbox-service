// Count code sandboxes by scope type and drain state for metrics.

package store

import (
	"database/sql"
	"fmt"
)

type CodeSandboxGroup struct {
	ScopeType string
	State     string // ready or draining
}

// CodeScopeType returns a bounded label, never the caller's group key.
func CodeScopeType(group string) string {
	if len(group) >= 2 {
		switch group[:2] {
		case "e:":
			return "execution"
		case "w:":
			return "workflow"
		case "p:":
			return "project"
		case "r:":
			return "single_use"
		}
	}
	return "unknown"
}

func (s *SQLiteStore) CodeSandboxCounts() (map[CodeSandboxGroup]int, error) {
	return codeSandboxCounts(s.db)
}

func (s *PostgresStore) CodeSandboxCounts() (map[CodeSandboxGroup]int, error) {
	return codeSandboxCounts(s.db)
}

func codeSandboxCounts(db *sql.DB) (map[CodeSandboxGroup]int, error) {
	// Collapse unknown prefixes before grouping to limit the result to ten rows.
	rows, err := db.Query(`SELECT
		CASE substr(group_key, 1, 2)
			WHEN 'e:' THEN 'execution'
			WHEN 'w:' THEN 'workflow'
			WHEN 'p:' THEN 'project'
			WHEN 'r:' THEN 'single_use'
			ELSE 'unknown' END AS scope_type,
		CASE WHEN draining_since = 0 THEN 'ready' ELSE 'draining' END,
		COUNT(*)
		FROM sandboxes WHERE kind = 'code' GROUP BY 1, 2`)
	if err != nil {
		return nil, fmt.Errorf("store: count code sandboxes: %w", err)
	}
	defer rows.Close()

	countsByGroup := make(map[CodeSandboxGroup]int)
	for rows.Next() {
		var group CodeSandboxGroup
		var count int
		if err := rows.Scan(&group.ScopeType, &group.State, &count); err != nil {
			return nil, fmt.Errorf("store: count code sandboxes scan: %w", err)
		}
		countsByGroup[group] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: count code sandboxes rows: %w", err)
	}
	return countsByGroup, nil
}

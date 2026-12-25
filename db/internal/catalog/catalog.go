// Package catalog reads which tables a live schema has. The checks that
// must agree on what counts as a table share it.
package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/lowaa/go-server-kit/db/engine"
)

// tablesQuery lists every ordinary and partitioned table in the public schema
// (excluding goose's own goose_db_version bookkeeping table, which is
// neither global_-prefixed nor tenant data) alongside its actual, live RLS
// state.
const tablesQuery = `
SELECT
	c.relname,
	c.relkind = 'p',
	c.relrowsecurity,
	c.relforcerowsecurity,
	EXISTS (
		SELECT 1 FROM pg_policies p
		WHERE p.schemaname = n.nspname AND p.tablename = c.relname
	)
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND c.relname <> 'goose_db_version'
ORDER BY c.relname
`

// Table is one table and its row-level security.
type Table struct {
	Name string
	// Partitioned marks the parent of a partitioned table, not its partitions.
	Partitioned                bool
	Enabled, Forced, HasPolicy bool
}

// Global reports whether the table's name says it belongs to no tenant.
func (t *Table) Global() bool { return strings.HasPrefix(t.Name, "global_") }

// Tables returns the schema's tables, by name.
func Tables(ctx context.Context, q engine.Querier) ([]*Table, error) {
	rows, err := q.QueryContext(ctx, tablesQuery)
	tables, err := engine.CollectRows(rows, err, func(row engine.Row) (*Table, error) {
		t := &Table{}
		return t, row.Scan(&t.Name, &t.Partitioned, &t.Enabled, &t.Forced, &t.HasPolicy)
	})
	if err != nil {
		return nil, fmt.Errorf("list the schema's tables: %w", err)
	}
	return tables, nil
}

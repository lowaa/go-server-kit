package migrations

import (
	"context"
	"fmt"

	"github.com/lowaa/go-server-kit/db/engine"
	"github.com/lowaa/go-server-kit/db/internal/catalog"
)

// CheckLiveTenantInvariants queries the live schema behind q (after
// migrations have been applied) and asserts that every table's actual RLS
// state matches what the global_ naming convention says it should be:
// global_-prefixed tables carry no RLS at all, and every other table has
// ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY, and at least one
// policy. A partitioned table and each of its partitions are separate tables
// here: a query applies the row security of the table it names, so secured
// partitions don't protect a query through their parent, nor the reverse.
//
// This complements LintGlobalTenantInvariants rather than replacing it: the
// static lint proves a single migration file is internally consistent by
// itself; this proves the database's actual end state -- after every
// migration in the chain -- still matches the convention, which is the only
// way to catch a later migration that ALTERs a table's RLS or DROPs its
// policy (the static, per-file lint has no visibility across files). It
// also needs no hand-maintained table list: every table in the schema is
// discovered and checked automatically, so a new table is covered the
// moment it exists rather than the moment someone remembers to list it.
func CheckLiveTenantInvariants(ctx context.Context, q engine.Querier) []error {
	tables, err := catalog.Tables(ctx, q)
	if err != nil {
		return []error{fmt.Errorf("migrations: check live tenant invariants: %w", err)}
	}

	var errs []error
	for _, table := range tables {
		if table.Global() {
			if table.Enabled || table.Forced || table.HasPolicy {
				errs = append(errs, fmt.Errorf("global table %q has row-level security applied", table.Name))
			}
			continue
		}

		if !table.Enabled {
			errs = append(errs, fmt.Errorf("tenant-scoped table %q is missing ENABLE ROW LEVEL SECURITY", table.Name))
		}
		if !table.Forced {
			errs = append(errs, fmt.Errorf("tenant-scoped table %q is missing FORCE ROW LEVEL SECURITY", table.Name))
		}
		if !table.HasPolicy {
			errs = append(errs, fmt.Errorf("tenant-scoped table %q has no RLS policy", table.Name))
		}
	}
	return errs
}

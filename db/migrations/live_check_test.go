package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/db/engine"
	"github.com/lowaa/go-server-kit/db/internal/dbtestutil"
	"github.com/lowaa/go-server-kit/db/migrations"
	"github.com/lowaa/go-server-kit/db/tenancy"
)

func TestCheckLiveTenantInvariants(t *testing.T) {
	const (
		table  = `CREATE TABLE widgets (id uuid PRIMARY KEY, tenant_id uuid NOT NULL)`
		enable = `ALTER TABLE widgets ENABLE ROW LEVEL SECURITY`
		force  = `ALTER TABLE widgets FORCE ROW LEVEL SECURITY`
		policy = `CREATE POLICY tenant_isolation ON widgets USING (tenant_id IS NOT NULL)`
		global = `CREATE TABLE global_kinds (id uuid PRIMARY KEY)`
	)
	for name, tc := range map[string]struct {
		schema []string
		want   []string
	}{
		"clean": {
			schema: []string{global, table, enable, force, policy},
		},
		"partitioned": {
			schema: []string{`CREATE TABLE split (tenant_id uuid) PARTITION BY LIST (tenant_id)`, `CREATE TABLE split_rest PARTITION OF split DEFAULT`},
			want: []string{
				`tenant-scoped table "split" is missing ENABLE ROW LEVEL SECURITY`,
				`tenant-scoped table "split" is missing FORCE ROW LEVEL SECURITY`,
				`tenant-scoped table "split" has no RLS policy`,
				`tenant-scoped table "split_rest" is missing ENABLE ROW LEVEL SECURITY`,
				`tenant-scoped table "split_rest" is missing FORCE ROW LEVEL SECURITY`,
				`tenant-scoped table "split_rest" has no RLS policy`,
			},
		},
		"partitioned_global": {
			schema: []string{`CREATE TABLE global_split (id uuid) PARTITION BY LIST (id)`, `CREATE TABLE global_split_rest PARTITION OF global_split DEFAULT`},
		},
		"partitioned_global_with_rls": {
			schema: []string{`CREATE TABLE global_split (id uuid) PARTITION BY LIST (id)`, `ALTER TABLE global_split ENABLE ROW LEVEL SECURITY`},
			want:   []string{`global table "global_split" has row-level security applied`},
		},
		"missing_enable": {
			schema: []string{global, table, force, policy},
			want:   []string{`tenant-scoped table "widgets" is missing ENABLE ROW LEVEL SECURITY`},
		},
		"missing_force": {
			schema: []string{global, table, enable, policy},
			want:   []string{`tenant-scoped table "widgets" is missing FORCE ROW LEVEL SECURITY`},
		},
		"no_policy": {
			schema: []string{global, table, enable, force},
			want:   []string{`tenant-scoped table "widgets" has no RLS policy`},
		},
		"global_with_rls": {
			schema: []string{global, `ALTER TABLE global_kinds ENABLE ROW LEVEL SECURITY`, table, enable, force, policy},
			want:   []string{`global table "global_kinds" has row-level security applied`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			eng := newDatabase(t, "live_check_"+name)
			for _, stmt := range tc.schema {
				mustExec(ctx, t, eng, stmt, stmt)
			}
			assert.Equal(t, tc.want, messages(migrations.CheckLiveTenantInvariants(ctx, eng)))
		})
	}
}

// Why the parent is checked as well as its partitions: a query through the
// parent applies the parent's row security, and never the partitions'.
func TestCheckLiveTenantInvariantsReportsAPartitionedParentThatLeaks(t *testing.T) {
	ctx := context.Background()
	const name, role = "live_check_leak", "live_check_leak_app"
	// Dropped after the database, whose tables the role has rights on.
	t.Cleanup(func() { dropRole(t, newConnectedEngine(t), role) })
	admin := newDatabase(t, name)
	secure := func(table string) {
		for _, stmt := range []string{
			`ALTER TABLE ` + table + ` ENABLE ROW LEVEL SECURITY`,
			`ALTER TABLE ` + table + ` FORCE ROW LEVEL SECURITY`,
			`CREATE POLICY tenant_isolation ON ` + table + ` USING (tenant_id = current_setting('app.current_tenant')::uuid)`,
		} {
			mustExec(ctx, t, admin, stmt, stmt)
		}
	}
	mine, theirs := uuid.New(), uuid.New()
	mustExec(ctx, t, admin, `CREATE TABLE split (tenant_id uuid NOT NULL) PARTITION BY LIST (tenant_id)`, "create parent")
	mustExec(ctx, t, admin, `CREATE TABLE split_rest PARTITION OF split DEFAULT`, "create partition")
	secure("split_rest")
	mustExec(ctx, t, admin, `INSERT INTO split VALUES ('`+mine.String()+`'), ('`+theirs.String()+`')`, "insert a row for each tenant")

	require.NoError(t, migrations.EnsureRole(ctx, admin, role, "pw"))
	connString, err := dbtestutil.WithDatabaseName(connStringAs(t, role, "pw"), name)
	require.NoError(t, err)
	app := newConnectedEngineAs(t, connString, name)
	seen := func(table string) []uuid.UUID {
		var ids []uuid.UUID
		require.NoError(t, tenancy.InTenantTx(ctx, app, mine, func(tx *tenancy.TenantTx) error {
			rows, err := tx.QueryContext(ctx, `SELECT tenant_id FROM `+table)
			ids, err = engine.CollectRows(rows, err, func(row engine.Row) (uuid.UUID, error) {
				var id uuid.UUID
				return id, row.Scan(&id)
			})
			return err
		}))
		return ids
	}

	assert.Equal(t, []uuid.UUID{mine}, seen("split_rest"), "the partition keeps tenants apart")
	assert.ElementsMatch(t, []uuid.UUID{mine, theirs}, seen("split"), "the same rows leak through its parent")
	assert.Equal(t, []string{
		`tenant-scoped table "split" is missing ENABLE ROW LEVEL SECURITY`,
		`tenant-scoped table "split" is missing FORCE ROW LEVEL SECURITY`,
		`tenant-scoped table "split" has no RLS policy`,
	}, messages(migrations.CheckLiveTenantInvariants(ctx, admin)))

	secure("split")
	assert.Equal(t, []uuid.UUID{mine}, seen("split"), "what the check asks for closes the leak")
	assert.Empty(t, migrations.CheckLiveTenantInvariants(ctx, admin))
}

func TestCheckLiveTenantInvariantsReportsAFailedQuery(t *testing.T) {
	eng := newConnectedEngine(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	errs := migrations.CheckLiveTenantInvariants(ctx, eng)
	if assert.Len(t, errs, 1) {
		assert.ErrorIs(t, errs[0], context.Canceled)
	}
}

// messages is errs' texts, nil when there are none.
func messages(errs []error) []string {
	var out []string
	for _, err := range errs {
		out = append(out, err.Error())
	}
	return out
}

package dbtest

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/db/engine"
	"github.com/lowaa/go-server-kit/db/internal/dbtestutil"
	"github.com/lowaa/go-server-kit/sectest"
)

// isolationDB is one committed clone, reached as the superuser to build
// tables that get isolation wrong and as the app role to check them.
type isolationDB struct {
	admin, app     engine.Engine
	owner, another uuid.UUID
	// made names the clone's tenant-scoped tables.
	made []string
}

// check runs CheckTenantIsolation on tables, the clone's others exempt.
func (db *isolationDB) check(tables ...*IsolationTable) *sectest.Report {
	for _, name := range db.made {
		if !slices.ContainsFunc(tables, func(l *IsolationTable) bool { return l.Name == name }) {
			tables = append(tables, &IsolationTable{Name: name, Exempt: "another case's"})
		}
	}
	return CheckTenantIsolation(db.app, db.owner, db.another, tables...)
}

func newIsolationDB(t *testing.T) *isolationDB {
	t.Helper()
	name := cloneTemplateDB(t)
	db := &isolationDB{admin: connectToClone(t, name, ctr.ConnString), app: connectToClone(t, name, appConnStr),
		made: []string{"accounts", "account_items"}}
	tenants := SeedTenants(t, db.app, 2)
	db.owner, db.another = tenants[0], tenants[1]
	return db
}

// createTable makes a table with a tenant column, plus whatever row
// security the extra statements give it, and grants it to the app role.
func (db *isolationDB) createTable(t *testing.T, name string, extra ...string) *IsolationTable {
	t.Helper()
	ctx := context.Background()
	stmts := append([]string{
		fmt.Sprintf(`CREATE TABLE %s (id uuid PRIMARY KEY, tenant_id uuid NOT NULL)`, name),
		fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE ON %s TO %s`, name, dbtestutil.AppRole),
	}, extra...)
	for _, s := range stmts {
		_, err := db.admin.ExecContext(ctx, s)
		require.NoError(t, err, s)
	}
	db.made = append(db.made, name)
	return &IsolationTable{Name: name, Insert: insertInto(name)}
}

func insertInto(table string) func(context.Context, engine.Querier, uuid.UUID) error {
	return func(ctx context.Context, q engine.Querier, tenantID uuid.UUID) error {
		_, err := q.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (id, tenant_id) VALUES ($1, $2)`, table), uuid.New(), tenantID)
		return err
	}
}

func failedNames(r *sectest.Report) []string {
	var names []string
	for _, c := range r.Failed() {
		names = append(names, c.Guarantee)
	}
	slices.Sort(names)
	return names
}

const tenantPolicy = `tenant_id = NULLIF(current_setting('app.current_tenant', true), '')::uuid`

func TestTenantIsolationPassesTheKitsRLS(t *testing.T) {
	db := newIsolationDB(t)
	accounts := &IsolationTable{Name: "accounts", Insert: func(ctx context.Context, q engine.Querier, tenantID uuid.UUID) error {
		_, err := q.ExecContext(ctx, `INSERT INTO accounts (id, tenant_id, name, currency_code) VALUES ($1, $2, 'test', 'USD')`,
			uuid.New(), tenantID)
		return err
	}}
	helper := db.createTable(t, "widgets", `SELECT go_db_apply_tenant_rls('widgets')`)

	r := db.check(accounts, helper)
	assert.Empty(t, failedNames(r))
	assert.Len(t, r.Checks(), 2*6+1)
	AssertTenantIsolation(t, db.app, db.owner, db.another, accounts, helper, itemsExempt())
}

func itemsExempt() *IsolationTable {
	return &IsolationTable{Name: "account_items", Exempt: "needs a parent row"}
}

func TestTenantIsolationNamesATableLeftOut(t *testing.T) {
	const guarantee = "every table in the schema is listed, global or exempt"
	db := newIsolationDB(t)
	listed := db.createTable(t, "listed", `SELECT go_db_apply_tenant_rls('listed')`)
	// It has no row security at all, so nothing else here would notice it.
	forgotten := db.createTable(t, "forgotten")
	accounts := &IsolationTable{Name: "accounts", Exempt: "not this test's"}

	r := CheckTenantIsolation(db.app, db.owner, db.another, listed, accounts, itemsExempt())
	require.Equal(t, []string{guarantee}, failedNames(r))
	assert.Equal(t, "not checked: forgotten", r.Failed()[0].Detail)

	_, err := db.admin.ExecContext(context.Background(), `CREATE TABLE split (tenant_id uuid) PARTITION BY LIST (tenant_id)`)
	require.NoError(t, err)
	r = CheckTenantIsolation(db.app, db.owner, db.another, listed, accounts, itemsExempt())
	require.Equal(t, []string{guarantee}, failedNames(r))
	assert.Equal(t, "not checked: forgotten, split", r.Failed()[0].Detail, "a partitioned table is a table too")
	_, err = db.admin.ExecContext(context.Background(), `DROP TABLE split`)
	require.NoError(t, err)

	exempt := &IsolationTable{Name: "forgotten", Exempt: "holds no tenant data"}
	r = CheckTenantIsolation(db.app, db.owner, db.another, listed, accounts, itemsExempt(), exempt)
	assert.Empty(t, failedNames(r))
	assert.Len(t, r.Checks(), 6+1, "an exempt table is not checked")

	_, err = db.admin.ExecContext(context.Background(), `SELECT go_db_apply_tenant_rls('forgotten')`)
	require.NoError(t, err)
	r = CheckTenantIsolation(db.app, db.owner, db.another, listed, accounts, itemsExempt(), forgotten)
	assert.Empty(t, failedNames(r))
	assert.Len(t, r.Checks(), 2*6+1)
}

func TestTenantIsolationFailsWhenItCannotTellWhatWasLeftOut(t *testing.T) {
	db := newIsolationDB(t)
	_, err := db.admin.ExecContext(context.Background(), `DROP SCHEMA public CASCADE`)
	require.NoError(t, err)
	r := CheckTenantIsolation(db.app, db.owner, db.another)
	require.Len(t, r.Failed(), 1)
	assert.Contains(t, r.Failed()[0].Detail, "the schema has no tables")

	require.NoError(t, db.app.Close())
	r = CheckTenantIsolation(db.app, db.owner, db.another)
	require.Len(t, r.Failed(), 1)
	assert.Contains(t, r.Failed()[0].Detail, "list the schema's tables")
}

func TestTenantIsolationNamesEachBrokenGuarantee(t *testing.T) {
	db := newIsolationDB(t)
	for name, tc := range map[string]struct {
		extra  []string
		broken []string
	}{
		"no row security": {
			broken: []string{"another tenant cannot delete it", "another tenant cannot insert a row in its name",
				"another tenant cannot read it", "another tenant cannot update it", "a transaction with no tenant cannot read it"},
		},
		"row security with no policy": {
			// Postgres denies everything then: the check can't get going,
			// and says so rather than passing vacuously.
			extra:  []string{`ALTER TABLE %s ENABLE ROW LEVEL SECURITY`},
			broken: []string{"the owner commits a row"},
		},
		"owner cannot read its own rows": {
			// Every tenant sees nothing, so the reads would pass vacuously
			// without the owner's check.
			extra: []string{
				`ALTER TABLE %s ENABLE ROW LEVEL SECURITY`,
				`ALTER TABLE %s FORCE ROW LEVEL SECURITY`,
				`CREATE POLICY scoped_insert ON %s FOR INSERT WITH CHECK (` + tenantPolicy + `)`,
			},
			broken: []string{"the owner sees its row"},
		},
		"reads scoped, inserts unchecked": {
			extra: []string{
				`ALTER TABLE %s ENABLE ROW LEVEL SECURITY`,
				`ALTER TABLE %s FORCE ROW LEVEL SECURITY`,
				`CREATE POLICY scoped_read ON %s FOR SELECT USING (` + tenantPolicy + `)`,
				`CREATE POLICY scoped_update ON %s FOR UPDATE USING (` + tenantPolicy + `)`,
				`CREATE POLICY scoped_delete ON %s FOR DELETE USING (` + tenantPolicy + `)`,
				`CREATE POLICY any_insert ON %s FOR INSERT WITH CHECK (true)`,
			},
			broken: []string{"another tenant cannot insert a row in its name"},
		},
		"every row readable": {
			extra: []string{
				`SELECT go_db_apply_tenant_rls('%s')`,
				`CREATE POLICY see_all ON %s FOR SELECT USING (true)`,
			},
			broken: []string{"another tenant cannot read it", "a transaction with no tenant cannot read it"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			table := "t_" + uuid.NewString()[:8]
			var extra []string
			for _, s := range tc.extra {
				extra = append(extra, fmt.Sprintf(s, table))
			}
			r := db.check(db.createTable(t, table, extra...))
			var want []string
			for _, b := range tc.broken {
				want = append(want, "table "+table+": "+b)
			}
			slices.Sort(want)
			assert.Equal(t, want, failedNames(r))
		})
	}
}

func TestTenantIsolationRefusesAnOddName(t *testing.T) {
	r := newIsolationDB(t).check(&IsolationTable{Name: "accounts; DROP TABLE accounts"},
		&IsolationTable{Name: "accounts", TenantColumn: "Tenant_ID"})
	assert.Equal(t, []string{"table accounts: named", "table accounts; DROP TABLE accounts: named"}, failedNames(r))
	assert.Len(t, r.Checks(), 2+1)
}

// actorTable is a table a restrictive policy also closes to any
// transaction that names no acting user, as a second setting would.
func (db *isolationDB) actorTable(t *testing.T, name string, extra ...string) *IsolationTable {
	t.Helper()
	return db.createTable(t, name, append(extra,
		fmt.Sprintf(`CREATE POLICY acting ON %s AS RESTRICTIVE USING (current_setting('app.current_actor', true) = 'pat')`, name))...)
}

func actAsPat(ctx context.Context, q engine.Querier) error {
	_, err := q.ExecContext(ctx, `SELECT set_config('app.current_actor', 'pat', true)`)
	return err
}

func TestTenantIsolationSetupReachesEveryTransaction(t *testing.T) {
	db := newIsolationDB(t)
	table := db.actorTable(t, "acted", `SELECT go_db_apply_tenant_rls('acted')`)
	assert.Equal(t, []string{"table acted: the owner commits a row"},
		failedNames(db.check(table)), "without the setting even the owner is refused")

	table.Setup = actAsPat
	r := db.check(table)
	assert.Empty(t, failedNames(r))
	assert.Len(t, r.Checks(), 6+1)

	// With no tenant policy, only the second setting is left to refuse
	// anyone: each transaction that lacked it would pass its check.
	open := db.actorTable(t, "acted_open", `ALTER TABLE acted_open ENABLE ROW LEVEL SECURITY`,
		`CREATE POLICY anyone ON acted_open USING (true)`)
	open.Setup = actAsPat
	assert.Equal(t, []string{
		"table acted_open: a transaction with no tenant cannot read it",
		"table acted_open: another tenant cannot delete it",
		"table acted_open: another tenant cannot insert a row in its name",
		"table acted_open: another tenant cannot read it",
		"table acted_open: another tenant cannot update it",
	}, failedNames(db.check(open)))
}

func TestTenantIsolationReportsAFailedSetup(t *testing.T) {
	db := newIsolationDB(t)
	table := db.createTable(t, "unready", `SELECT go_db_apply_tenant_rls('unready')`)
	calls := 0
	table.Setup = func(context.Context, engine.Querier) error {
		calls++
		return assert.AnError
	}
	r := db.check(table)
	assert.Equal(t, []string{"table unready: the owner commits a row"}, failedNames(r))
	assert.Equal(t, 1, calls)

	// Once the owner's row is in, every other transaction's failure is a
	// finding: none may count as the refusal its check looks for.
	calls = 0
	table.Setup = func(context.Context, engine.Querier) error {
		calls++
		if calls > 1 {
			return assert.AnError
		}
		return nil
	}
	r = db.check(table)
	opens := "table unready: a tenant transaction opens"
	assert.Equal(t, []string{opens, opens, opens, opens, opens, "table unready: a transaction opens"}, failedNames(r))
	assert.Len(t, r.Checks(), 6+1)
}

package dbtest

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lowaa/go-server-kit/db/engine"
	"github.com/lowaa/go-server-kit/db/internal/catalog"
	"github.com/lowaa/go-server-kit/db/tenancy"
	"github.com/lowaa/go-server-kit/sectest"
)

// defaultTenantColumn is the column go_db_apply_tenant_rls's policy reads.
const defaultTenantColumn = "tenant_id"

// identifierRe is what an unquoted Postgres identifier folds to; quoting
// one keeps its case, so anything else would name a different table.
var identifierRe = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// IsolationTable is one tenant-scoped table CheckTenantIsolation checks.
type IsolationTable struct {
	Name string
	// TenantColumn holds a row's tenant; empty means tenant_id.
	TenantColumn string
	// Insert adds one row belonging to tenantID through q -- whatever the
	// table needs, parent rows included. It is called with the owning
	// tenant's transaction, and with another tenant's, which must refuse it.
	Insert func(ctx context.Context, q engine.Querier, tenantID uuid.UUID) error
	// Setup, when set, runs first in every transaction the check opens for
	// this table, the one with no tenant included: it sets what the table's
	// policies read besides the tenant, say the acting user. Use a
	// transaction-local setting (set_config(name, value, true)), as the
	// owner's transaction commits. It isn't told the tenant: what it sets
	// should let every tenant in, so that only the tenant policy can keep
	// them apart. An error is a finding.
	Setup func(ctx context.Context, q engine.Querier) error
	// Exempt, when set, is why the table is deliberately left out: only its
	// Name is read then, and nothing about it is checked.
	Exempt string
}

// CheckTenantIsolation checks, against the live schema behind eng, that a
// row one tenant owns is out of every other tenant's reach: for each
// table, owner commits a row through its own TenantTx, which then sees it;
// other's TenantTx can neither read, update, delete it nor insert a row
// in owner's name; and a transaction with no tenant cannot read it.
//
// It also checks that tables leaves none out: every table in the schema
// must be listed, prefixed global_, or listed with a reason in Exempt. So
// list them all in one call.
//
// It commits, so eng is a Mode B engine (WithCommittedDB) whose clone is
// dropped after the test, connected as the app role: a superuser or table
// owner without FORCE would see through RLS, which is a finding here too.
// owner and other must be tenants the schema accepts (SeedTenants', or the
// app's own registry's).
//
// migrations.CheckLiveTenantInvariants checks every table's RLS flags and
// policy exist; this checks the policies keep tenants apart.
func CheckTenantIsolation(eng engine.Engine, owner, other uuid.UUID, tables ...*IsolationTable) *sectest.Report {
	ctx := context.Background()
	r := &sectest.Report{}
	for _, table := range tables {
		if table.Exempt != "" {
			continue
		}
		(&isolationCheck{eng: eng, owner: owner, other: other, table: table, report: r}).run(ctx)
	}
	checkNoneLeftOut(ctx, r, eng, tables)
	return r
}

// checkNoneLeftOut reports the schema's tables that listed doesn't mention:
// nothing else would say that they went unchecked.
func checkNoneLeftOut(ctx context.Context, r *sectest.Report, eng engine.Engine, listed []*IsolationTable) {
	const guarantee = "every table in the schema is listed, global or exempt"
	tables, err := catalog.Tables(ctx, eng)
	if err != nil {
		r.Addf(guarantee, false, "%v", err)
		return
	}
	if len(tables) == 0 {
		r.Addf(guarantee, false, "the schema has no tables: is it migrated?")
		return
	}
	var leftOut []string
	for _, table := range tables {
		if !table.Global() && !slices.ContainsFunc(listed, func(l *IsolationTable) bool { return l.Name == table.Name }) {
			leftOut = append(leftOut, table.Name)
		}
	}
	r.Addf(guarantee, len(leftOut) == 0, "not checked: %s", strings.Join(leftOut, ", "))
}

// AssertTenantIsolation is CheckTenantIsolation, failing t on each broken
// guarantee.
func AssertTenantIsolation(t testing.TB, eng engine.Engine, owner, other uuid.UUID, tables ...*IsolationTable) {
	t.Helper()
	CheckTenantIsolation(eng, owner, other, tables...).Assert(t)
}

type isolationCheck struct {
	eng          engine.Engine
	owner, other uuid.UUID
	table        *IsolationTable
	report       *sectest.Report
	// count, update and remove are the table's queries, its identifiers
	// checked.
	count, update, remove string
}

func (c *isolationCheck) add(guarantee string, passed bool, format string, args ...any) {
	c.report.Addf("table "+c.table.Name+": "+guarantee, passed, format, args...)
}

func (c *isolationCheck) run(ctx context.Context) {
	column := c.table.TenantColumn
	if column == "" {
		column = defaultTenantColumn
	}
	if !identifierRe.MatchString(c.table.Name) || !identifierRe.MatchString(column) {
		c.add("named", false, "table %q or column %q is not a lower-case identifier", c.table.Name, column)
		return
	}
	// #nosec G201 -- both identifiers are checked against identifierRe above and quoted
	c.count = fmt.Sprintf(`SELECT count(*) FROM %q WHERE %q = $1`, c.table.Name, column)
	// #nosec G201 -- as above
	c.update = fmt.Sprintf(`UPDATE %q SET %q = %q WHERE %q = $1`, c.table.Name, column, column, column)
	// #nosec G201 -- as above
	c.remove = fmt.Sprintf(`DELETE FROM %q WHERE %q = $1`, c.table.Name, column)

	if err := tenancy.InTenantTx(ctx, c.eng, c.owner, func(tx *tenancy.TenantTx) error {
		if err := c.setup(ctx, tx); err != nil {
			return err
		}
		return c.table.Insert(ctx, tx, c.owner)
	}); err != nil {
		c.add("the owner commits a row", false, "%v", err)
		return
	}
	c.inTenant(ctx, c.owner, func(tx *tenancy.TenantTx) {
		n, err := c.countOwned(ctx, tx)
		c.add("the owner sees its row", err == nil && n > 0, "want at least 1 row; got %d (%v)", n, err)
	})
	c.inTenant(ctx, c.other, func(tx *tenancy.TenantTx) {
		n, err := c.countOwned(ctx, tx)
		c.add("another tenant cannot read it", err == nil && n == 0, "want 0 rows; got %d (%v)", n, err)
	})
	// A statement that fails aborts its transaction, so each gets its own.
	c.inTenant(ctx, c.other, func(tx *tenancy.TenantTx) {
		c.affects(ctx, tx, "another tenant cannot update it", c.update)
	})
	c.inTenant(ctx, c.other, func(tx *tenancy.TenantTx) {
		c.affects(ctx, tx, "another tenant cannot delete it", c.remove)
	})
	c.inTenant(ctx, c.other, func(tx *tenancy.TenantTx) {
		err := c.table.Insert(ctx, tx, c.owner)
		c.add("another tenant cannot insert a row in its name", err != nil, "the insert succeeded")
	})
	c.noTenant(ctx)
}

// inTenant runs fn in tenantID's transaction, always rolled back: nothing
// another tenant tries may outlive the check.
func (c *isolationCheck) inTenant(ctx context.Context, tenantID uuid.UUID, fn func(*tenancy.TenantTx)) {
	tx, err := tenancy.NewTenantTx(ctx, c.eng, tenantID)
	if err != nil {
		c.add("a tenant transaction opens", false, "%v", err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := c.setup(ctx, tx); err != nil {
		c.add("a tenant transaction opens", false, "%v", err)
		return
	}
	fn(tx)
}

// setup runs the table's Setup, if it has one.
func (c *isolationCheck) setup(ctx context.Context, q engine.Querier) error {
	if c.table.Setup == nil {
		return nil
	}
	if err := c.table.Setup(ctx, q); err != nil {
		return fmt.Errorf("set up the transaction: %w", err)
	}
	return nil
}

func (c *isolationCheck) noTenant(ctx context.Context) {
	tx, err := c.eng.BeginTx(ctx)
	if err != nil {
		c.add("a transaction opens", false, "%v", err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := c.setup(ctx, tx); err != nil {
		c.add("a transaction opens", false, "%v", err)
		return
	}
	n, err := c.countOwned(ctx, tx)
	c.add("a transaction with no tenant cannot read it", err == nil && n == 0, "want 0 rows; got %d (%v)", n, err)
}

func (c *isolationCheck) countOwned(ctx context.Context, q engine.Querier) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, c.count, c.owner).Scan(&n)
	return n, err
}

// affects runs a write aimed at the owner's rows; it must reach none. An
// error is a failure too: it would mask whether the policy or something
// else stopped it.
func (c *isolationCheck) affects(ctx context.Context, q engine.Querier, guarantee, query string) {
	res, err := q.ExecContext(ctx, query, c.owner)
	if err != nil {
		c.add(guarantee, false, "the statement failed: %v", err)
		return
	}
	c.add(guarantee, res.RowsAffected() == 0, "want 0 rows affected; got %d", res.RowsAffected())
}

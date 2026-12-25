package migrations_test

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"

	"github.com/lowaa/go-server-kit/db/migrations"
)

// TestLintGlobalTenantInvariants dogfoods the lint check against this
// package's own real test fixture (testMigrations, declared in
// migrations_test.go). It doesn't prove much about detection logic on its
// own -- that's TestLintCatches*/TestLintPassesCleanSchema below -- but it
// does prove the fixture itself stays compliant.
func TestLintGlobalTenantInvariants(t *testing.T) {
	errs := migrations.LintGlobalTenantInvariants(testMigrations)
	for _, err := range errs {
		t.Error(err)
	}
}

func TestLintCatchesRLSOnGlobalTable(t *testing.T) {
	fsys := fstest.MapFS{
		"000001_bad.sql": &fstest.MapFile{Data: []byte(`
-- +goose Up
CREATE TABLE global_widgets (id uuid PRIMARY KEY);
ALTER TABLE global_widgets ENABLE ROW LEVEL SECURITY;
-- +goose Down
DROP TABLE global_widgets;
		`)},
	}
	errs := migrations.LintGlobalTenantInvariants(fsys)
	if len(errs) != 1 {
		t.Fatalf("got %d errs, want 1: %v", len(errs), errs)
	}
}

func TestLintCatchesTenantIDOnGlobalTable(t *testing.T) {
	fsys := fstest.MapFS{
		"000001_bad.sql": &fstest.MapFile{Data: []byte(`
-- +goose Up
CREATE TABLE global_widgets (
	id uuid PRIMARY KEY,
	tenant_id uuid NOT NULL
);
-- +goose Down
DROP TABLE global_widgets;
		`)},
	}
	errs := migrations.LintGlobalTenantInvariants(fsys)
	if len(errs) != 1 {
		t.Fatalf("got %d errs, want 1: %v", len(errs), errs)
	}
}

func TestLintPassesCleanSchema(t *testing.T) {
	fsys := fstest.MapFS{
		"000001_ok.sql": &fstest.MapFile{Data: []byte(`
-- +goose Up
CREATE TABLE global_widgets (id uuid PRIMARY KEY);

CREATE TABLE widgets (
	id uuid NOT NULL,
	tenant_id uuid NOT NULL,
	PRIMARY KEY (id)
);
ALTER TABLE widgets ENABLE ROW LEVEL SECURITY;
ALTER TABLE widgets FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON widgets
	USING (tenant_id = NULLIF(current_setting('app.current_tenant', true), '')::uuid);
-- +goose Down
DROP TABLE widgets;
DROP TABLE global_widgets;
		`)},
	}
	errs := migrations.LintGlobalTenantInvariants(fsys)
	if len(errs) != 0 {
		t.Fatalf("got %d errs, want 0: %v", len(errs), errs)
	}
}

func TestLintCatchesTenantTableMissingTenantIDColumn(t *testing.T) {
	fsys := fstest.MapFS{
		"000001_bad.sql": &fstest.MapFile{Data: []byte(`
-- +goose Up
CREATE TABLE widgets (id uuid PRIMARY KEY);
ALTER TABLE widgets ENABLE ROW LEVEL SECURITY;
ALTER TABLE widgets FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON widgets
	USING (tenant_id = NULLIF(current_setting('app.current_tenant', true), '')::uuid);
-- +goose Down
DROP TABLE widgets;
		`)},
	}
	errs := migrations.LintGlobalTenantInvariants(fsys)
	if len(errs) != 1 {
		t.Fatalf("got %d errs, want 1: %v", len(errs), errs)
	}
}

func TestLintCatchesTenantTableMissingEnableRLS(t *testing.T) {
	fsys := fstest.MapFS{
		"000001_bad.sql": &fstest.MapFile{Data: []byte(`
-- +goose Up
CREATE TABLE widgets (
	id uuid NOT NULL,
	tenant_id uuid NOT NULL,
	PRIMARY KEY (id)
);
ALTER TABLE widgets FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON widgets
	USING (tenant_id = NULLIF(current_setting('app.current_tenant', true), '')::uuid);
-- +goose Down
DROP TABLE widgets;
		`)},
	}
	errs := migrations.LintGlobalTenantInvariants(fsys)
	if len(errs) != 1 {
		t.Fatalf("got %d errs, want 1: %v", len(errs), errs)
	}
}

func TestLintCatchesTenantTableMissingForceRLS(t *testing.T) {
	fsys := fstest.MapFS{
		"000001_bad.sql": &fstest.MapFile{Data: []byte(`
-- +goose Up
CREATE TABLE widgets (
	id uuid NOT NULL,
	tenant_id uuid NOT NULL,
	PRIMARY KEY (id)
);
ALTER TABLE widgets ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON widgets
	USING (tenant_id = NULLIF(current_setting('app.current_tenant', true), '')::uuid);
-- +goose Down
DROP TABLE widgets;
		`)},
	}
	errs := migrations.LintGlobalTenantInvariants(fsys)
	if len(errs) != 1 {
		t.Fatalf("got %d errs, want 1: %v", len(errs), errs)
	}
}

func TestLintPassesTenantTableUsingHelperFunction(t *testing.T) {
	fsys := fstest.MapFS{
		"000001_ok.sql": &fstest.MapFile{Data: []byte(`
-- +goose Up
CREATE TABLE widgets (
	id uuid NOT NULL,
	tenant_id uuid NOT NULL,
	PRIMARY KEY (id)
);
SELECT go_db_apply_tenant_rls('widgets');
-- +goose Down
DROP TABLE widgets;
		`)},
	}
	errs := migrations.LintGlobalTenantInvariants(fsys)
	if len(errs) != 0 {
		t.Fatalf("got %d errs, want 0: %v", len(errs), errs)
	}
}

func TestLintCatchesTenantTableMissingPolicy(t *testing.T) {
	fsys := fstest.MapFS{
		"000001_bad.sql": &fstest.MapFile{Data: []byte(`
-- +goose Up
CREATE TABLE widgets (
	id uuid NOT NULL,
	tenant_id uuid NOT NULL,
	PRIMARY KEY (id)
);
ALTER TABLE widgets ENABLE ROW LEVEL SECURITY;
ALTER TABLE widgets FORCE ROW LEVEL SECURITY;
-- +goose Down
DROP TABLE widgets;
		`)},
	}
	errs := migrations.LintGlobalTenantInvariants(fsys)
	if len(errs) != 1 {
		t.Fatalf("got %d errs, want 1: %v", len(errs), errs)
	}
}

func lintUp(up string) []string {
	return messages(migrations.LintGlobalTenantInvariants(fstest.MapFS{
		"000001_t.sql": &fstest.MapFile{Data: []byte("-- +goose Up\n" + up + "\n-- +goose Down\n")},
	}))
}

// bareTable is what the lint says of a tenant table with nothing done to it.
func bareTable(table string) []string {
	prefix := `000001_t.sql: tenant-scoped table "` + table + `" `
	return []string{
		prefix + "has no tenant_id column",
		prefix + "is missing ENABLE ROW LEVEL SECURITY",
		prefix + "is missing FORCE ROW LEVEL SECURITY",
		prefix + "has no CREATE POLICY",
	}
}

func TestLintReadsEveryFormOfCreateTable(t *testing.T) {
	for stmt, table := range map[string]string{
		`CREATE TABLE widgets (id uuid);`:                                    "widgets",
		`create  table Widgets(id uuid);`:                                    "widgets",
		`CREATE TABLE IF NOT EXISTS widgets (id uuid);`:                      "widgets",
		`CREATE TABLE public.widgets (id uuid);`:                             "widgets",
		`CREATE TABLE audit.widgets (id uuid);`:                              "audit.widgets",
		`CREATE TABLE "widgets" (id uuid);`:                                  "widgets",
		`CREATE TABLE "public" . "Odd widgets" (id uuid);`:                   "Odd widgets",
		`CREATE UNLOGGED TABLE widgets (id uuid);`:                           "widgets",
		`CREATE TEMP TABLE widgets (id uuid);`:                               "widgets",
		`CREATE LOCAL TEMPORARY TABLE widgets (id uuid);`:                    "widgets",
		`CREATE FOREIGN TABLE widgets (id uuid) SERVER s;`:                   "widgets",
		`CREATE UNLOGGED TABLE IF NOT EXISTS public."widgets" (id uuid);`:    "widgets",
		`CREATE TABLE widgets AS SELECT 1;`:                                  "widgets",
		`CREATE TABLE widgets WITH (fillfactor = 70) AS SELECT 1;`:           "widgets",
		`DO $$ BEGIN CREATE TABLE IF NOT EXISTS widgets (id uuid); END $$;`:  "widgets",
		"CREATE /* why */ TABLE -- what\n widgets (id uuid);":                "widgets",
		`INSERT INTO global_t VALUES ('--'); CREATE TABLE widgets (id int);`: "widgets",
	} {
		t.Run(stmt, func(t *testing.T) {
			assert.Equal(t, bareTable(table), lintUp(stmt))
		})
	}
}

func TestLintReportsACreateTableItCannotRead(t *testing.T) {
	for _, stmt := range []string{
		`CREATE TABLE été (id uuid)`,
		`CREATE UNLOGGED TABLE a.b.c (id uuid)`,
		`CREATE SHINY TABLE widgets (id uuid)`,
	} {
		t.Run(stmt, func(t *testing.T) {
			errs := lintUp(stmt + ";")
			if assert.Len(t, errs, 1) {
				assert.Contains(t, errs[0], "000001_t.sql: can't read the name of the table this creates: ")
				assert.Contains(t, errs[0], stmt)
			}
		})
	}
}

func TestLintIgnoresWhatCreatesNoTable(t *testing.T) {
	for _, stmt := range []string{
		`-- CREATE TABLE widgets (id uuid);`,
		"/* CREATE TABLE widgets (\n\tid uuid\n); */",
		`CREATE VIEW v AS TABLE global_t;`,
		`COMMENT ON COLUMN global_t.a IS 'set when we create table rows';`,
	} {
		t.Run(stmt, func(t *testing.T) {
			assert.Empty(t, lintUp(stmt))
		})
	}
}

func TestLintPassesASecuredTableHoweverItIsNamed(t *testing.T) {
	const columns = "\n\tid uuid,\n\ttenant_id uuid NOT NULL\n);\n"
	for name, up := range map[string]string{
		"quoted and qualified differently": `CREATE TABLE IF NOT EXISTS public.widgets (` + columns + `
			ALTER TABLE "widgets" ENABLE ROW LEVEL SECURITY;
			ALTER TABLE IF EXISTS ONLY Widgets FORCE ROW LEVEL SECURITY;
			CREATE POLICY "by tenant" ON public."widgets" USING (true);`,
		"the helper":                      `CREATE UNLOGGED TABLE "Odd widgets" (` + columns + `SELECT go_db_apply_tenant_rls('Odd widgets');`,
		"the helper, given an apostrophe": `CREATE TABLE "pat's" (` + columns + `SELECT go_db_apply_tenant_rls('pat''s');`,
		"a partition, whose columns are its parent's": `CREATE TABLE widgets_1 PARTITION OF widgets FOR VALUES IN (1);
			SELECT go_db_apply_tenant_rls('widgets_1');`,
		"a global partition": `CREATE TABLE global_t_1 PARTITION OF global_t DEFAULT;`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, lintUp(up))
		})
	}
}

func TestLintIsNotSatisfiedByAnotherTablesRowSecurity(t *testing.T) {
	const secured = "SELECT go_db_apply_tenant_rls('widgets');"
	assert.Equal(t, bareTable("audit.widgets"), lintUp(`CREATE TABLE audit.widgets (id uuid);`+secured), "another schema's")
	assert.Equal(t, bareTable("widgets"), lintUp("CREATE TABLE widgets (id uuid);\n-- "+secured), "commented out")
}

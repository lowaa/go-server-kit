package migrations

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"
)

const (
	identPattern = `(?:"(?:[^"]|"")+"|[a-z_][\w$]*)`
	// namePattern captures a table's name, schema included.
	namePattern       = `(` + identPattern + `(?:\s*\.\s*` + identPattern + `)?)`
	alterTablePattern = `(?i)\bALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:ONLY\s+)?` + namePattern
)

var (
	// createTableRe matches a CREATE TABLE anywhere in a statement, a DO
	// block's included. What may follow the name is spelled out so that
	// prose about creating a table (in a COMMENT ON, say) isn't one.
	createTableRe = regexp.MustCompile(`(?i)\bCREATE\s+(?:(?:GLOBAL|LOCAL)\s+)?(?:(?:TEMP|TEMPORARY|UNLOGGED|FOREIGN)\s+)?TABLE\s+` +
		`(?:IF\s+NOT\s+EXISTS\s+)?` + namePattern +
		`\s*(\(|(?:PARTITION\s+OF|OF|AS|USING|WITH|WITHOUT|ON|TABLESPACE)\b)`)
	// createsTableRe matches a statement that creates a table however it is
	// written. Two words are as many as Postgres allows before TABLE; more
	// would take in CREATE VIEW v AS TABLE t.
	createsTableRe = regexp.MustCompile(`(?i)^\s*CREATE\s+(?:\w+\s+){0,2}TABLE\b`)
	enableRLSRe    = regexp.MustCompile(alterTablePattern + `\s+ENABLE\s+ROW\s+LEVEL\s+SECURITY`)
	forceRLSRe     = regexp.MustCompile(alterTablePattern + `\s+FORCE\s+ROW\s+LEVEL\s+SECURITY`)
	createPolicyRe = regexp.MustCompile(`(?i)\bCREATE\s+POLICY\s+` + identPattern + `\s+ON\s+` + namePattern)
	// go_db_apply_tenant_rls keeps the library's former name on purpose: apps
	// create it in their own migrations, already applied to their databases.
	applyTenantRLSRe = regexp.MustCompile(`(?i)go_db_apply_tenant_rls\(\s*'((?:[^']|'')+)'\s*\)`)
	tenantIDColRe    = regexp.MustCompile(`(?i)^\s*tenant_id\b`)
	identRe          = regexp.MustCompile(`(?i)` + identPattern)

	// commentRe matches a comment, or a string or quoted name, which may
	// hold what only looks like one.
	commentRe = regexp.MustCompile(`(?is)\bE'(?:[^'\\]|\\.|'')*'|'(?:[^']|'')*'|"(?:[^"]|"")*"|--[^\n]*|/\*.*?\*/`)

	// gooseUpSectionRe pulls out the "-- +goose Up" section of a migration
	// file -- everything up to (not including) "-- +goose Down" or EOF --
	// since only the up direction is meaningful to lint here (the down
	// direction is just DROPs).
	gooseUpSectionRe = regexp.MustCompile(`(?is)--\s*\+goose\s+Up\b(.*?)(?:--\s*\+goose\s+Down\b|\z)`)
)

// LintGlobalTenantInvariants statically checks the "-- +goose Up" section of
// every *.sql migration file in fsys (rooted directly at the migration
// files, same as what Up/Down/Version expect) against the global/tenant
// classification rules:
//
//  1. A table prefixed "global_" never has ENABLE ROW LEVEL SECURITY
//     applied to it (global tables are never RLS-protected).
//  2. A table prefixed "global_" never has a tenant_id column.
//  3. A table NOT prefixed "global_" (i.e. tenant-scoped) has a tenant_id
//     column, ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY, and at
//     least one CREATE POLICY, all in the same file as its CREATE TABLE. A
//     call to go_db_apply_tenant_rls(table_name) counts as satisfying the
//     ENABLE/FORCE/policy trio on its own, since that's the one-line form
//     new migrations are expected to use instead of writing the three
//     statements out by hand.
//
// A CREATE TABLE is read in any of its forms (UNLOGGED, TEMP, IF NOT EXISTS,
// AS SELECT, a quoted or schema-qualified name). A statement that creates a
// table whose name the lint can't read is an error, never skipped. Only
// tables created by SQL built at run time (EXECUTE) or by SELECT INTO are
// out of its sight; CheckLiveTenantInvariants sees those.
//
// Rule 3 is what actually catches the mistake of forgetting the tenancy
// boilerplate on a new business table: Postgres RLS has no default-deny, so
// a table missing ENABLE/FORCE/policy is silently readable across tenants
// through a correctly-scoped TenantTx (the session variable simply goes
// unused) -- a schema-level gap the Go type system can't see.
//
// It needs no live database connection, so it runs as a plain unit test
// (see lint_test.go) instead of piggybacking on the dbtest harness -- static
// parsing is strictly cheaper since it needs no database at all. Callers should run this over every migration source
// in the repo (see internal/demo's own lint test), not just this package's
// test fixture.
func LintGlobalTenantInvariants(fsys fs.FS) []error {
	names, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return []error{fmt.Errorf("migrations: lint: glob: %w", err)}
	}

	var errs []error
	for _, name := range names {
		content, err := fs.ReadFile(fsys, name)
		if err != nil {
			errs = append(errs, fmt.Errorf("migrations: lint: read %s: %w", name, err))
			continue
		}
		errs = append(errs, lintFile(name, stripComments(upSection(string(content))))...)
	}
	return errs
}

// upSection extracts the "-- +goose Up" portion of a migration file's
// content. A file with no such marker (shouldn't happen for a real
// migration, but easy to construct in a test fixture) lints as empty rather
// than erroring, since an empty Up section trivially satisfies every rule
// here.
func upSection(content string) string {
	m := gooseUpSectionRe.FindStringSubmatch(content)
	if m == nil {
		return ""
	}
	return m[1]
}

// stripComments blanks out SQL comments: a commented-out CREATE TABLE makes
// no table, and a commented-out ALTER TABLE secures none.
func stripComments(content string) string {
	return commentRe.ReplaceAllStringFunc(content, func(m string) string {
		if strings.HasPrefix(m, "--") || strings.HasPrefix(m, "/*") {
			return " "
		}
		return m
	})
}

// tableName is a table as Postgres names it: unquoted identifiers fold to
// lower case, and an empty schema is public.
type tableName struct {
	schema, name string
}

// parseTableName reads what namePattern captured.
func parseTableName(ref string) tableName {
	parts := identRe.FindAllString(ref, -1)
	for i, part := range parts {
		if strings.HasPrefix(part, `"`) {
			parts[i] = strings.ReplaceAll(part[1:len(part)-1], `""`, `"`)
		} else {
			parts[i] = strings.ToLower(part)
		}
	}
	t := tableName{name: parts[len(parts)-1]}
	if len(parts) > 1 && parts[0] != "public" {
		t.schema = parts[0]
	}
	return t
}

func (t tableName) String() string {
	if t.schema == "" {
		return t.name
	}
	return t.schema + "." + t.name
}

func (t tableName) global() bool { return strings.HasPrefix(t.name, "global_") }

type rlsState struct {
	enabled, forced, policied map[tableName]bool
}

// collectRLS gathers the tables a file applies row security to, whether
// spelled out as statements or through the go_db_apply_tenant_rls helper.
func collectRLS(content string) rlsState {
	collect := func(re *regexp.Regexp) map[tableName]bool {
		tables := map[tableName]bool{}
		for _, m := range re.FindAllStringSubmatch(content, -1) {
			tables[parseTableName(m[1])] = true
		}
		return tables
	}
	st := rlsState{
		enabled:  collect(enableRLSRe),
		forced:   collect(forceRLSRe),
		policied: collect(createPolicyRe),
	}
	for _, m := range applyTenantRLSRe.FindAllStringSubmatch(content, -1) {
		// The helper quotes its argument, so it is the name itself.
		table := tableName{name: strings.ReplaceAll(m[1], "''", "'")}
		st.enabled[table] = true
		st.forced[table] = true
		st.policied[table] = true
	}
	return st
}

func hasTenantIDColumn(stmt string) bool {
	for _, line := range strings.Split(stmt, "\n") {
		if tenantIDColRe.MatchString(line) {
			return true
		}
	}
	return false
}

func lintTable(name string, table tableName, hasTenantID bool, st rlsState) []error {
	var errs []error
	if table.global() {
		if hasTenantID {
			errs = append(errs, fmt.Errorf("%s: global table %q has a tenant_id column", name, table))
		}
		return errs
	}
	if !hasTenantID {
		errs = append(errs, fmt.Errorf("%s: tenant-scoped table %q has no tenant_id column", name, table))
	}
	if !st.enabled[table] {
		errs = append(errs, fmt.Errorf("%s: tenant-scoped table %q is missing ENABLE ROW LEVEL SECURITY", name, table))
	}
	if !st.forced[table] {
		errs = append(errs, fmt.Errorf("%s: tenant-scoped table %q is missing FORCE ROW LEVEL SECURITY", name, table))
	}
	if !st.policied[table] {
		errs = append(errs, fmt.Errorf("%s: tenant-scoped table %q has no CREATE POLICY", name, table))
	}
	return errs
}

func lintFile(name, content string) []error {
	var errs []error
	st := collectRLS(content)

	for table := range st.enabled {
		if table.global() {
			errs = append(errs, fmt.Errorf("%s: table %q is prefixed global_ but has ENABLE ROW LEVEL SECURITY applied", name, table))
		}
	}

	for _, stmt := range strings.Split(content, ";") {
		m := createTableRe.FindStringSubmatch(stmt)
		if m == nil {
			if createsTableRe.MatchString(stmt) {
				errs = append(errs, fmt.Errorf("%s: can't read the name of the table this creates: %.80q", name, strings.TrimSpace(stmt)))
			}
			continue
		}
		table := parseTableName(m[1])
		// A partition has its parent's columns and can't list them itself.
		hasTenantID := hasTenantIDColumn(stmt) ||
			(!table.global() && strings.HasPrefix(strings.ToUpper(m[2]), "PARTITION"))
		errs = append(errs, lintTable(name, table, hasTenantID, st)...)
	}
	return errs
}

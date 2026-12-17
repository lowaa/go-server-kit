package migrations

import (
	"context"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

	"github.com/lowaa/go-server-kit/db/engine"
)

// Latest is the version of the newest migration in migrationsFS, read from
// its LATEST file (LatestFileName): the version a database must be at for
// a binary embedding migrationsFS to run against it. LATEST must name a
// migration in the set; that it names the highest is SequenceLint's check,
// which runs as a test rather than at every start.
func Latest(migrationsFS fs.FS) (uint, error) {
	raw, err := fs.ReadFile(migrationsFS, LatestFileName)
	if err != nil {
		return 0, fmt.Errorf("migrations: latest: %w", err)
	}
	name := strings.TrimSpace(string(raw))
	if !hasMigration(migrationsFS, name) {
		return 0, fmt.Errorf("migrations: latest: %s does not name a migration in the set (%q)", LatestFileName, raw)
	}
	// A well-formed name starts with six digits, which always parse.
	v, _ := strconv.ParseUint(name[:6], 10, 32)
	return uint(v), nil
}

func hasMigration(fsys fs.FS, name string) bool {
	for _, ext := range []string{".sql", ".go"} {
		if !migrationFileRe.MatchString(name + ext) {
			return false
		}
		if _, err := fs.Stat(fsys, name+ext); err == nil {
			return true
		}
	}
	return false
}

// SchemaMismatchError says a database's schema is not the one a binary was
// built for.
type SchemaMismatchError struct {
	// Database is the newest migration applied to the database; 0 if none.
	Database uint
	// Binary is the newest migration the binary embeds.
	Binary uint
}

// Newer reports whether the database is ahead of the binary (a newer
// release migrated it) rather than behind (migrations haven't run).
func (e *SchemaMismatchError) Newer() bool {
	return e.Database > e.Binary
}

func (e *SchemaMismatchError) Error() string {
	if e.Newer() {
		return fmt.Sprintf("migrations: database schema version %d is newer than this binary's %d: run the release that migrated it, or a later one", e.Database, e.Binary)
	}
	return fmt.Sprintf("migrations: database schema version %d is older than this binary's %d: run the migrations first", e.Database, e.Binary)
}

// CheckSchema returns a *SchemaMismatchError unless eng's database is at
// exactly Latest(migrationsFS). It is meant for start-up, where migrations
// run as their own step before a release starts: a binary then only ever
// meets its own schema, and anything else is a deployment mistake better
// caught at start than as a failed query later.
//
// It has no side effects, so it may run as an app role that cannot create
// tables.
func CheckSchema(ctx context.Context, eng engine.Engine, migrationsFS fs.FS) error {
	binary, err := Latest(migrationsFS)
	if err != nil {
		return err
	}

	// goose creates its version table when asked the version of a database
	// that has none, so a never-migrated database is recognised here first.
	var table *string
	if err := eng.QueryRowContext(ctx, `SELECT to_regclass('goose_db_version')::text`).Scan(&table); err != nil {
		return fmt.Errorf("migrations: check schema: %w", err)
	}
	var db uint
	if table != nil {
		if db, err = Version(ctx, eng, migrationsFS); err != nil {
			return err
		}
	}
	if db != binary {
		return &SchemaMismatchError{Database: db, Binary: binary}
	}
	return nil
}

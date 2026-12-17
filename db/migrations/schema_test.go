package migrations_test

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/db/engine"
	"github.com/lowaa/go-server-kit/db/internal/dbtestutil"
	"github.com/lowaa/go-server-kit/db/migrations"
)

// newDatabase creates an empty database of the test's own, dropped after it.
func newDatabase(t *testing.T, name string) engine.Engine {
	t.Helper()
	ctx := context.Background()
	admin := newConnectedEngine(t)
	mustExec(ctx, t, admin, `CREATE DATABASE `+name, "create database")
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
	})
	connString, err := dbtestutil.WithDatabaseName(testConnString, name)
	require.NoError(t, err)
	return newConnectedEngineAs(t, connString, name)
}

func gooseTableExists(t *testing.T, eng engine.Engine) bool {
	t.Helper()
	var table *string
	require.NoError(t, eng.QueryRowContext(context.Background(), `SELECT to_regclass('goose_db_version')::text`).Scan(&table))
	return table != nil
}

// onlyFirstMigration is testMigrations as an older binary embeds it.
func onlyFirstMigration(t *testing.T) fs.FS {
	t.Helper()
	first, err := fs.ReadFile(testMigrations, "000001_global_widget_types.sql")
	require.NoError(t, err)
	return fstest.MapFS{
		"000001_global_widget_types.sql": {Data: first},
		migrations.LatestFileName:        {Data: []byte("000001_global_widget_types\n")},
	}
}

func TestLatest(t *testing.T) {
	v, err := migrations.Latest(testMigrations)
	require.NoError(t, err)
	assert.Equal(t, uint(2), v)

	v, err = migrations.Latest(fstest.MapFS{
		"000042_x.go":             {},
		migrations.LatestFileName: {Data: []byte("000042_x\n")},
	})
	require.NoError(t, err)
	assert.Equal(t, uint(42), v, "a Go migration counts too")
}

// latestFS is a set of one migration, 000001_a, with LATEST holding latest.
func latestFS(latest string) fstest.MapFS {
	return fstest.MapFS{
		"000001_a.sql":            {},
		migrations.LatestFileName: {Data: []byte(latest)},
	}
}

func TestLatestInAMalformedSet(t *testing.T) {
	for name, tc := range map[string]struct {
		fsys fs.FS
		want string
	}{
		"no LATEST":             {fstest.MapFS{}, "migrations: latest: open LATEST"},
		"LATEST not a name":     {latestFS("first_migration\n"), `migrations: latest: LATEST does not name a migration in the set ("first_migration\n")`},
		"LATEST a bare version": {latestFS("000001\n"), `("000001\n")`},
		"LATEST empty":          {latestFS(""), `("")`},
		"LATEST not in the set": {latestFS("000002_b\n"), `("000002_b\n")`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := migrations.Latest(tc.fsys)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestCheckSchemaAtTheBinarysVersion(t *testing.T) {
	ctx := context.Background()
	eng := newDatabase(t, "check_schema_equal")
	require.NoError(t, migrations.Up(ctx, eng, testMigrations))

	assert.NoError(t, migrations.CheckSchema(ctx, eng, testMigrations))
}

func TestCheckSchemaOnAnOlderDatabase(t *testing.T) {
	ctx := context.Background()
	eng := newDatabase(t, "check_schema_older")
	require.NoError(t, migrations.Up(ctx, eng, onlyFirstMigration(t)))

	var mismatch *migrations.SchemaMismatchError
	require.ErrorAs(t, migrations.CheckSchema(ctx, eng, testMigrations), &mismatch)
	assert.Equal(t, migrations.SchemaMismatchError{Database: 1, Binary: 2}, *mismatch)
	assert.False(t, mismatch.Newer())
}

func TestCheckSchemaOnANewerDatabase(t *testing.T) {
	ctx := context.Background()
	eng := newDatabase(t, "check_schema_newer")
	require.NoError(t, migrations.Up(ctx, eng, testMigrations))

	var mismatch *migrations.SchemaMismatchError
	require.ErrorAs(t, migrations.CheckSchema(ctx, eng, onlyFirstMigration(t)), &mismatch)
	assert.Equal(t, migrations.SchemaMismatchError{Database: 2, Binary: 1}, *mismatch)
	assert.True(t, mismatch.Newer())
}

// Asking goose the version of a database it has never seen creates its
// table; a check must leave the database as it found it.
func TestCheckSchemaOnANeverMigratedDatabase(t *testing.T) {
	ctx := context.Background()
	eng := newDatabase(t, "check_schema_never_migrated")

	var mismatch *migrations.SchemaMismatchError
	require.ErrorAs(t, migrations.CheckSchema(ctx, eng, testMigrations), &mismatch)
	assert.Equal(t, migrations.SchemaMismatchError{Database: 0, Binary: 2}, *mismatch)
	assert.False(t, gooseTableExists(t, eng), "the check created goose's table")
}

func TestCheckSchemaWithoutALatest(t *testing.T) {
	ctx := context.Background()
	eng := newDatabase(t, "check_schema_no_latest")

	assert.ErrorContains(t, migrations.CheckSchema(ctx, eng, fstest.MapFS{}), "migrations: latest")
}

func TestCheckSchemaOnAVersionTableItCantRead(t *testing.T) {
	ctx := context.Background()
	eng := newDatabase(t, "check_schema_bad_table")
	require.NoError(t, migrations.Up(ctx, eng, testMigrations))
	mustExec(ctx, t, eng, `ALTER TABLE goose_db_version RENAME COLUMN version_id TO renamed`, "break the version table")

	err := migrations.CheckSchema(ctx, eng, testMigrations)
	assert.ErrorContains(t, err, "migrations: version")
	var mismatch *migrations.SchemaMismatchError
	assert.NotErrorAs(t, err, &mismatch)
}

func TestCheckSchemaWithoutADatabase(t *testing.T) {
	ctx := context.Background()
	eng := engine.NewPostgres("postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	require.NoError(t, eng.Connect(ctx))
	t.Cleanup(func() { _ = eng.Close() })

	assert.ErrorContains(t, migrations.CheckSchema(ctx, eng, testMigrations), "migrations: check schema")
}

func TestSchemaMismatchSaysWhichWay(t *testing.T) {
	assert.EqualError(t, &migrations.SchemaMismatchError{Database: 3, Binary: 2},
		"migrations: database schema version 3 is newer than this binary's 2: run the release that migrated it, or a later one")
	assert.EqualError(t, &migrations.SchemaMismatchError{Database: 1, Binary: 2},
		"migrations: database schema version 1 is older than this binary's 2: run the migrations first")
	assert.False(t, (&migrations.SchemaMismatchError{Database: 2, Binary: 2}).Newer(), "the same version is not newer")
}

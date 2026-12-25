package login_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/auth/login"
	"github.com/lowaa/go-server-kit/db/dbtest"
)

// failingQuerier fails the write with execErr, or else the read with rowErr.
type failingQuerier struct{ execErr, rowErr error }

func (f *failingQuerier) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, f.execErr
}

func (f *failingQuerier) QueryRow(context.Context, string, ...any) pgx.Row {
	return failingRow{f.rowErr}
}

type failingRow struct{ err error }

func (r failingRow) Scan(...any) error { return r.err }

func TestRegisterBindsANameToItsFirstIssuer(t *testing.T) {
	eng := dbtest.WithCommittedDB(t)
	bindings := login.NewIssuerBindings(login.FromEngine(eng))
	ctx := context.Background()
	stored := func() string {
		var issuer string
		require.NoError(t, eng.QueryRowContext(ctx,
			`SELECT issuer FROM global_auth_providers WHERE name = 'dex'`).Scan(&issuer))
		return issuer
	}

	require.NoError(t, bindings.Register(ctx, "dex", "https://dex.example/"))
	assert.Equal(t, "https://dex.example", stored(), "stored without its trailing slash")
	require.NoError(t, bindings.Register(ctx, "dex", "https://dex.example"), "a restart with the same issuer")
	require.NoError(t, bindings.Register(ctx, "dex", "https://dex.example/"), "the same issuer with a trailing slash")
	require.NoError(t, bindings.Register(ctx, "github", login.GitHubIssuer), "names are independent")

	err := bindings.Register(ctx, "dex", "https://other.example")
	require.Error(t, err, "the name may never move to another issuer")
	assert.Contains(t, err.Error(), "https://dex.example")
	assert.Contains(t, err.Error(), "https://other.example")
	assert.Equal(t, "https://dex.example", stored(), "a refused issuer leaves the binding alone")
}

func TestRegisterReportsAFailedStatement(t *testing.T) {
	down := errors.New("database down")
	for name, q := range map[string]*failingQuerier{
		"write": {execErr: down},
		"read":  {rowErr: down},
	} {
		t.Run(name, func(t *testing.T) {
			err := login.NewIssuerBindings(q).Register(context.Background(), "dex", "https://dex.example")
			assert.ErrorIs(t, err, down)
		})
	}
}

func TestNormalizeIssuerIgnoresATrailingSlash(t *testing.T) {
	assert.Equal(t, "https://dex.example/dex", login.NormalizeIssuer("https://dex.example/dex/"))
	assert.Equal(t, "https://dex.example/dex", login.NormalizeIssuer("https://dex.example/dex"))
	assert.Equal(t, "https://dex.example/dex", login.NormalizeIssuer(" https://dex.example/dex/ "))
}

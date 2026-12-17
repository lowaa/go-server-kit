package engine_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/db/engine"
)

func scanInt(row engine.Row) (int, error) {
	var n int
	err := row.Scan(&n)
	return n, err
}

func TestCollectRows(t *testing.T) {
	ctx := context.Background()
	pg := newConnectedPostgres(t)

	rows, err := pg.QueryContext(ctx, `SELECT generate_series(1, 3)`)
	got, err := engine.CollectRows(rows, err, scanInt)
	require.NoError(t, err)
	assert.Equal(t, []int{1, 2, 3}, got)

	rows, err = pg.QueryContext(ctx, `SELECT 1 WHERE false`)
	got, err = engine.CollectRows(rows, err, scanInt)
	require.NoError(t, err)
	assert.NotNil(t, got, "no rows is an empty slice, not nil")
	assert.Empty(t, got)
}

func TestCollectRowsReturnsTheQuerysOwnError(t *testing.T) {
	ctx := context.Background()
	pg := newConnectedPostgres(t)

	rows, err := pg.QueryContext(ctx, `SELECT 1 FROM nowhere`)
	_, err = engine.CollectRows(rows, err, scanInt)
	assert.ErrorContains(t, err, `"nowhere" does not exist`)

	queryErr := errors.New("query failed")
	called := false
	_, err = engine.CollectRows(nil, queryErr, func(engine.Row) (int, error) {
		called = true
		return 0, nil
	})
	assert.Same(t, queryErr, err)
	assert.False(t, called, "no rows to scan when the query failed")
}

func TestCollectRowsReturnsAScanError(t *testing.T) {
	ctx := context.Background()
	pg := newConnectedPostgres(t)

	rows, err := pg.QueryContext(ctx, `SELECT 'not a number'`)
	_, err = engine.CollectRows(rows, err, scanInt)
	assert.Error(t, err)

	scanErr := errors.New("scan failed")
	rows, err = pg.QueryContext(ctx, `SELECT generate_series(1, 3)`)
	_, err = engine.CollectRows(rows, err, func(engine.Row) (int, error) { return 0, scanErr })
	assert.Same(t, scanErr, err)
}

// An error the server sends after the first rows surfaces through Err.
func TestCollectRowsReturnsAnErrorPartWayThrough(t *testing.T) {
	ctx := context.Background()
	pg := newConnectedPostgres(t)

	rows, err := pg.QueryContext(ctx, `SELECT 10 / n FROM (VALUES (1), (0)) AS v(n)`)
	_, err = engine.CollectRows(rows, err, scanInt)
	assert.ErrorContains(t, err, "division by zero")
}

func TestIsNoRows(t *testing.T) {
	ctx := context.Background()
	pg := newConnectedPostgres(t)

	_, err := scanInt(pg.QueryRowContext(ctx, `SELECT 1 WHERE false`))
	assert.True(t, engine.IsNoRows(err))
	assert.True(t, engine.IsNoRows(errors.Join(errors.New("finding it"), err)), "wrapped")

	_, err = scanInt(pg.QueryRowContext(ctx, `SELECT 1 FROM nowhere`))
	assert.False(t, engine.IsNoRows(err), "a failed query is not an empty one")
	assert.False(t, engine.IsNoRows(nil))
}

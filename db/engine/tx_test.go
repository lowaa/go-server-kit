package engine_test

import (
	"context"
	"errors"
	"net/url"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/db/engine"
	"github.com/lowaa/go-server-kit/db/pgerr"
)

// txTable is a committed table of the test's own, written through app, a
// pool of its own named after the table. admin, a separate pool, counts what
// app's transactions left behind and whether any is still open: a rolled
// back insert and a leaked, still-open one are both invisible to a count.
type txTable struct {
	t     *testing.T
	admin engine.Engine
	app   engine.Engine
	name  string
}

func newTxTable(t *testing.T, name string) *txTable {
	t.Helper()
	ctx := context.Background()
	admin := newConnectedPostgres(t)
	// The unique constraint is deferred so a test can make Commit itself fail.
	_, err := admin.ExecContext(ctx, `CREATE TABLE `+name+` (id int, CONSTRAINT `+name+`_id_key UNIQUE (id) DEFERRABLE INITIALLY DEFERRED)`)
	require.NoError(t, err)

	u, err := url.Parse(testConnString)
	require.NoError(t, err)
	q := u.Query()
	q.Set("application_name", name)
	u.RawQuery = q.Encode()
	app := engine.NewPostgres(u.String())
	require.NoError(t, app.Connect(ctx))

	tt := &txTable{t: t, admin: admin, app: app, name: name}
	t.Cleanup(func() {
		ctx := context.Background()
		// A failed test may have leaked a transaction, which holds a lock on
		// the table and its connection for good: the pool's Close would wait
		// on that connection forever, so it isn't waited for, and the
		// session is ended so the table can go.
		if t.Failed() {
			go func() { _ = app.Close() }()
		} else {
			_ = app.Close()
		}
		_, _ = admin.ExecContext(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = $1`, name)
		_, _ = admin.ExecContext(ctx, `DROP TABLE IF EXISTS `+name)
	})
	return tt
}

func (tt *txTable) insert(ctx context.Context, q engine.Querier, id int) error {
	_, err := q.ExecContext(ctx, `INSERT INTO `+tt.name+` (id) VALUES ($1)`, id)
	return err
}

func (tt *txTable) count() int {
	tt.t.Helper()
	var n int
	require.NoError(tt.t, tt.admin.QueryRowContext(context.Background(), `SELECT count(*) FROM `+tt.name).Scan(&n))
	return n
}

// openTxs counts app's sessions still inside a transaction. A backend
// reports itself idle before it answers the statement that ended its
// transaction, so this needs no waiting.
func (tt *txTable) openTxs() int {
	tt.t.Helper()
	var n int
	require.NoError(tt.t, tt.admin.QueryRowContext(context.Background(),
		`SELECT count(*) FROM pg_stat_activity WHERE application_name = $1 AND state LIKE 'idle in transaction%'`, tt.name).Scan(&n))
	return n
}

// rolledBack asserts nothing was written and no transaction was left open.
func (tt *txTable) rolledBack() {
	tt.t.Helper()
	assert.Zero(tt.t, tt.count(), "nothing written")
	assert.Zero(tt.t, tt.openTxs(), "no transaction left open")
}

func TestInTxCommitsWhenFnSucceeds(t *testing.T) {
	ctx := context.Background()
	tbl := newTxTable(t, "intx_commit")

	require.NoError(t, engine.InTx(ctx, tbl.app, func(tx engine.Tx) error {
		return tbl.insert(ctx, tx, 1)
	}))
	assert.Equal(t, 1, tbl.count())
	assert.Zero(t, tbl.openTxs())
}

func TestInTxRollsBackWhenFnFails(t *testing.T) {
	ctx := context.Background()
	tbl := newTxTable(t, "intx_fn_fails")

	failed := errors.New("failed")
	err := engine.InTx(ctx, tbl.app, func(tx engine.Tx) error {
		require.NoError(t, tbl.insert(ctx, tx, 1))
		return failed
	})
	assert.Same(t, failed, err, "fn's own error, unwrapped, when the rollback succeeds")
	tbl.rolledBack()
}

func TestInTxRollsBackWhenFnPanics(t *testing.T) {
	ctx := context.Background()
	tbl := newTxTable(t, "intx_fn_panics")

	assert.PanicsWithValue(t, "boom", func() {
		_ = engine.InTx(ctx, tbl.app, func(tx engine.Tx) error {
			require.NoError(t, tbl.insert(ctx, tx, 1))
			panic("boom")
		})
	}, "the panic carries on up")
	tbl.rolledBack()
}

// t.FailNow inside fn ends the goroutine without a panic to recover.
func TestInTxRollsBackWhenFnExitsItsGoroutine(t *testing.T) {
	ctx := context.Background()
	tbl := newTxTable(t, "intx_fn_goexit")

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = engine.InTx(ctx, tbl.app, func(tx engine.Tx) error {
			assert.NoError(t, tbl.insert(ctx, tx, 1)) // FailNow belongs to the test's goroutine
			runtime.Goexit()
			return nil
		})
	}()
	wg.Wait()
	tbl.rolledBack()
}

func TestInTxReportsAFailedCommit(t *testing.T) {
	ctx := context.Background()
	tbl := newTxTable(t, "intx_commit_fails")

	err := engine.InTx(ctx, tbl.app, func(tx engine.Tx) error {
		require.NoError(t, tbl.insert(ctx, tx, 1))
		return tbl.insert(ctx, tx, 1) // only checked at commit
	})
	require.ErrorContains(t, err, "engine: commit")
	assert.True(t, pgerr.IsUniqueViolation(err, "intx_commit_fails_id_key"), "the commit's own error stays reachable: %v", err)
	tbl.rolledBack()
}

// A rollback that fails too must not hide why fn failed.
func TestInTxJoinsAFailedRollbackToFnsError(t *testing.T) {
	ctx := context.Background()
	tbl := newTxTable(t, "intx_rollback_fails")

	failed := errors.New("failed")
	err := engine.InTx(ctx, tbl.app, func(tx engine.Tx) error {
		// Ends this transaction's own session, so its rollback cannot reach
		// the server.
		_, _ = tx.ExecContext(ctx, `SELECT pg_terminate_backend(pg_backend_pid())`)
		return failed
	})
	require.ErrorIs(t, err, failed)
	assert.ErrorContains(t, err, "engine: rollback")
}

func TestInTxReportsAFailedBegin(t *testing.T) {
	ctx := context.Background()
	pg := newConnectedPostgres(t)
	require.NoError(t, pg.Close())

	called := false
	err := engine.InTx(ctx, pg, func(engine.Tx) error {
		called = true
		return nil
	})
	assert.ErrorContains(t, err, "engine: begin tx")
	assert.False(t, called)
}

// Finish is how a transaction begun with options gets the same handling.
func TestFinishCommitsATransactionBegunWithOptions(t *testing.T) {
	ctx := context.Background()
	tbl := newTxTable(t, "finish_options")

	tx, err := tbl.app.BeginTxWithOptions(ctx, engine.TxOptions{Isolation: engine.IsolationSerializable})
	require.NoError(t, err)
	require.NoError(t, engine.Finish(ctx, tx, func(tx engine.Tx) error {
		var level string
		require.NoError(t, tx.QueryRowContext(ctx, `SHOW transaction_isolation`).Scan(&level))
		assert.Equal(t, "serializable", level)
		return tbl.insert(ctx, tx, 1)
	}))
	assert.Equal(t, 1, tbl.count())
}

package engine

import (
	"context"
	"errors"
	"fmt"
)

// InTx runs fn in a transaction on eng: committed if fn returns nil, rolled
// back otherwise. For a transaction that needs options, begin it with
// BeginTxWithOptions and hand it to Finish.
func InTx(ctx context.Context, eng Engine, fn func(Tx) error) error {
	tx, err := eng.BeginTx(ctx)
	if err != nil {
		return err
	}
	return Finish(ctx, tx, fn)
}

// Finish runs fn in tx, which the caller has begun, then commits tx if fn
// returned nil and rolls it back otherwise; fn leaves both to Finish. A failed rollback is joined to
// fn's error rather than replacing it. tx is rolled back too if fn panics
// or exits its goroutine (t.FailNow in a test): a transaction left open
// keeps its pooled connection checked out for good, and something above
// may recover and carry on.
func Finish[T Tx](ctx context.Context, tx T, fn func(T) error) error {
	finished := false
	defer func() {
		if !finished {
			_ = tx.Rollback(ctx)
		}
	}()

	err := fn(tx)
	finished = true
	if err != nil {
		if rbErr := tx.Rollback(ctx); rbErr != nil {
			return errors.Join(err, fmt.Errorf("engine: rollback: %w", rbErr))
		}
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("engine: commit: %w", err)
	}
	return nil
}

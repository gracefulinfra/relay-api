package catalog

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gracefulinfra/relay-api/internal/platform/db"
)

// atomic runs a mutating operation in a savepoint of the request transaction (or in a transaction of its
// own when called outside a request). The idempotency middleware commits the request transaction for any
// 4xx answer so that the answer can be replayed, which would also commit whatever the handler had already
// written, or fail outright after a SQL error has aborted the transaction. Rolling the savepoint back on
// any error means an operation that answers with a problem has changed nothing.
func atomic[T any](ctx context.Context, pool *pgxpool.Pool, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	var tx pgx.Tx
	var err error
	if outer, ok := db.TxFrom(ctx); ok {
		tx, err = outer.Begin(ctx)
	} else {
		tx, err = pool.Begin(ctx)
	}
	if err != nil {
		return zero, fmt.Errorf("begin: %w", err)
	}
	v, err := fn(db.WithTx(ctx, tx))
	if err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return zero, err
	}
	if err := tx.Commit(ctx); err != nil {
		return zero, fmt.Errorf("commit: %w", err)
	}
	return v, nil
}

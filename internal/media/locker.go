package media

import (
	"context"
	"hash/fnv"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tus/tusd/v2/pkg/handler"
)

// pgLocker serializes writers of one upload across API replicas with a PostgreSQL session advisory lock.
// tusd requires a lock so two PATCH requests cannot interleave offsets. A second writer does not wait: it
// gets 423 and the tus client retries, which is the protocol's own recovery.
type pgLocker struct{ pool *pgxpool.Pool }

func (l *pgLocker) NewLock(id string) (handler.Lock, error) {
	h := fnv.New64a()
	_, _ = h.Write([]byte("relay-media-upload:" + id))
	return &pgLock{pool: l.pool, key: int64(h.Sum64())}, nil //nolint:gosec // hash bits, not arithmetic
}

type pgLock struct {
	pool *pgxpool.Pool
	key  int64
	conn *pgxpool.Conn
}

// Lock takes the advisory lock on a dedicated connection that is held until Unlock.
func (l *pgLock) Lock(ctx context.Context, _ func()) error {
	conn, err := l.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, l.key).Scan(&got); err != nil {
		conn.Release()
		return err
	}
	if !got {
		conn.Release()
		return handler.ErrFileLocked
	}
	l.conn = conn
	return nil
}

// Unlock releases the lock and returns the connection to the pool.
func (l *pgLock) Unlock() error {
	if l.conn == nil {
		return nil
	}
	conn := l.conn
	l.conn = nil
	defer conn.Release()
	// A fresh context: the request context may already be cancelled, and a lock must never leak.
	_, err := conn.Exec(context.WithoutCancel(context.Background()), `SELECT pg_advisory_unlock($1)`, l.key)
	if err != nil {
		// The connection is in an unknown state; closing it drops the session lock.
		_ = conn.Conn().Close(context.Background())
	}
	return err
}

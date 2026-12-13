package pgxdriver

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/txcore"
)

type DirectOption func(*pgxpool.Config)

type DirectConfig struct {
	SQLAuthority tabula.SQLAuthority
	SessionKey   tabula.SessionKey
	Observer     *tabula.Observer
}

type DirectPool[S any] struct {
	pool *pgxpool.Pool
	core *txcore.DirectPool[S]
}

func (p *DirectPool[S]) Session(scope S) tabula.Session[S] { return p.core.Session(scope) }

func (p *DirectPool[S]) Stat() *pgxpool.Stat { return p.pool.Stat() }

func (p *DirectPool[S]) Close() error { return p.core.Close() }

func Direct[S any](ctx context.Context, dsn string, policy ScopePolicy[S], opts ...DirectOption) (*DirectPool[S], error) {
	return DirectWithConfig(ctx, dsn, policy, DirectConfig{}, opts...)
}

func DirectWithConfig[S any](ctx context.Context, dsn string, policy ScopePolicy[S], dcfg DirectConfig, opts ...DirectOption) (*DirectPool[S], error) {
	if len(policy.ManagedVars) > 0 || policy.ScopeVars != nil || policy.ContextVars != nil || len(policy.UnscopedVars) > 0 {
		return nil, errors.New("pgxdriver.Direct: transaction-local scope variables require a Runner")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	for k, v := range cfg.ConnConfig.RuntimeParams {
		if strings.EqualFold(k, "default_transaction_read_only") {
			delete(cfg.ConnConfig.RuntimeParams, k)
		}
		if strings.EqualFold(k, "options") && strings.Contains(strings.ToLower(v), "default_transaction_read_only") {
			return nil, errors.New("pgxdriver.Direct: connection options cannot override default_transaction_read_only")
		}
	}
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &DirectPool[S]{
		pool: pool,
		core: txcore.NewDirectPool(txcore.DirectPoolConfig[S]{
			Reader:       pgxDirectReader{pool: pool},
			Guard:        policy.GuardQuery,
			Hooks:        driverHooks,
			IsUnscoped:   policy.IsUnscoped,
			ScopeLog:     policy.ScopeLog,
			SessionKey:   dcfg.SessionKey,
			SQLAuthority: dcfg.SQLAuthority,
			Observer:     dcfg.Observer,
			Close:        func() error { pool.Close(); return nil },
		}),
	}, nil
}

type pgxDirectReader struct {
	pool *pgxpool.Pool
}

func finishDirectPgxTx(tx pgx.Tx, conn *pgxpool.Conn) {
	resetCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rbErr := tx.Rollback(resetCtx)
	if rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
		_ = conn.Conn().Close(resetCtx)
		conn.Release()
		return
	}
	if _, err := conn.Exec(resetCtx, "RESET ALL"); err != nil {
		_ = conn.Conn().Close(resetCtx)
	}
	conn.Release()
}

func (r pgxDirectReader) QueryRowScan(ctx context.Context, query string, args []any, dest ...any) error {
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		conn.Release()
		return err
	}
	err = tx.QueryRow(ctx, query, args...).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		err = sql.ErrNoRows
	}
	finishDirectPgxTx(tx, conn)
	return err
}

func (r pgxDirectReader) Query(ctx context.Context, query string, args []any) (txcore.Rows, error) {
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		conn.Release()
		return nil, err
	}
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		finishDirectPgxTx(tx, conn)
		return nil, err
	}
	return &directPgxRows{Rows: rows, tx: tx, conn: conn}, nil
}

type directPgxRows struct {
	pgx.Rows
	tx     pgx.Tx
	conn   *pgxpool.Conn
	closed bool
}

func (r *directPgxRows) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.Rows.Close()
	finishDirectPgxTx(r.tx, r.conn)
	return nil
}

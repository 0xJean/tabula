package stdsql

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/txcore"
)

type DirectOption func(*directConfig)

type directConfig struct {
	authority tabula.SQLAuthority
	key       tabula.SessionKey
	obs       *tabula.Observer
}

func DirectSQLAuthority(a tabula.SQLAuthority) DirectOption {
	return func(c *directConfig) { c.authority = a }
}

func DirectSessionKey(key tabula.SessionKey) DirectOption {
	return func(c *directConfig) { c.key = key }
}

func DirectObserver(obs *tabula.Observer) DirectOption {
	return func(c *directConfig) { c.obs = obs }
}

type DirectPool[S any] struct {
	db   *sql.DB
	pool *txcore.DirectPool[S]
}

func (p *DirectPool[S]) Session(scope S) tabula.Session[S] { return p.pool.Session(scope) }

func (p *DirectPool[S]) SetMaxOpenConns(n int) { p.db.SetMaxOpenConns(n) }

func (p *DirectPool[S]) SetMaxIdleConns(n int) { p.db.SetMaxIdleConns(n) }

func (p *DirectPool[S]) SetConnMaxLifetime(d time.Duration) { p.db.SetConnMaxLifetime(d) }

func (p *DirectPool[S]) SetConnMaxIdleTime(d time.Duration) { p.db.SetConnMaxIdleTime(d) }

func (p *DirectPool[S]) Stats() sql.DBStats { return p.db.Stats() }

func (p *DirectPool[S]) Close() error { return p.pool.Close() }

func Direct[S any](driverName, postgresURL string, policy ScopePolicy[S], opts ...DirectOption) (*DirectPool[S], error) {
	if len(policy.ManagedVars) > 0 || policy.ScopeVars != nil || policy.ContextVars != nil || len(policy.UnscopedVars) > 0 {
		return nil, errors.New("stdsql.Direct: transaction-local scope variables require a Runner")
	}
	u, err := url.Parse(postgresURL)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return nil, errors.New("stdsql.Direct: expected a PostgreSQL URL")
	}
	params, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errors.New("stdsql.Direct: invalid connection parameters")
	}
	for k, vals := range params {
		if strings.EqualFold(k, "default_transaction_read_only") {
			delete(params, k)
		}
		if strings.EqualFold(k, "options") {
			for _, v := range vals {
				if strings.Contains(strings.ToLower(v), "default_transaction_read_only") {
					return nil, errors.New("stdsql.Direct: connection options cannot override default_transaction_read_only")
				}
			}
		}
	}
	params.Set("default_transaction_read_only", "on")
	u.RawQuery = params.Encode()
	db, err := sql.Open(driverName, u.String())
	if err != nil {
		return nil, err
	}
	var cfg directConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &DirectPool[S]{
		db: db,
		pool: txcore.NewDirectPool(txcore.DirectPoolConfig[S]{
			Reader:       sqlDirectReader{db: db},
			Guard:        policy.GuardQuery,
			Hooks:        driverHooks,
			IsUnscoped:   policy.IsUnscoped,
			ScopeLog:     policy.ScopeLog,
			SessionKey:   cfg.key,
			SQLAuthority: cfg.authority,
			Observer:     cfg.obs,
			Close:        db.Close,
		}),
	}, nil
}

type sqlDirectReader struct {
	db *sql.DB
}

func resetDirectSQLConn(conn *sql.Conn) {
	resetCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = conn.ExecContext(resetCtx, "RESET ALL")
	_ = conn.Close()
}

func (r sqlDirectReader) QueryRowScan(ctx context.Context, query string, args []any, dest ...any) error {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		_ = conn.Close()
		return err
	}
	err = tx.QueryRowContext(ctx, query, args...).Scan(dest...)
	_ = tx.Rollback()
	resetDirectSQLConn(conn)
	return err
}

func (r sqlDirectReader) Query(ctx context.Context, query string, args []any) (txcore.Rows, error) {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	rows, err := sqlTx{tx}.Query(ctx, query, args)
	if err != nil {
		_ = tx.Rollback()
		resetDirectSQLConn(conn)
		return nil, err
	}
	return &directSQLRows{Rows: rows, tx: tx, conn: conn}, nil
}

type directSQLRows struct {
	txcore.Rows
	tx     *sql.Tx
	conn   *sql.Conn
	closed bool
}

func (r *directSQLRows) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	err := r.Rows.Close()
	_ = r.tx.Rollback()
	resetDirectSQLConn(r.conn)
	return err
}

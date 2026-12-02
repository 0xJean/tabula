package stdsql

import (
	"database/sql"
	"errors"
	"net/url"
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
			Reader:       sqlQueryer{db: db},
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

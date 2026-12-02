package pgxdriver

import (
	"context"
	"errors"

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
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &DirectPool[S]{
		pool: pool,
		core: txcore.NewDirectPool(txcore.DirectPoolConfig[S]{
			Reader:       pgxQueryer{db: pool},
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

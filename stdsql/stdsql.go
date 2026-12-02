package stdsql

import (
	"context"
	"database/sql"
	"errors"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/txcore"
)

type (
	UnscopedMode       = txcore.UnscopedMode
	Timeouts           = txcore.Timeouts
	ScopePolicy[S any] = txcore.ScopePolicy[S]
	RunnerOptions      = txcore.RunnerOptions
	RunOptions[S any]  = txcore.RunOptions[*sql.TxOptions, *Session[S]]
	Shared[S any]      = txcore.Shared[S, *Session[S]]
)

const (
	UnscopedDenied    = txcore.UnscopedDenied
	UnscopedReadOnly  = txcore.UnscopedReadOnly
	UnscopedReadWrite = txcore.UnscopedReadWrite
)

func NoScopePolicy() ScopePolicy[struct{}] { return txcore.NoScopePolicy() }

var (
	_ tabula.Session[struct{}]          = (*Session[struct{}])(nil)
	_ tabula.Session[struct{}]          = (*RawSession[struct{}])(nil)
	_ tabula.AuthorizedSession          = (*Session[struct{}])(nil)
	_ tabula.AuthorizedSession          = (*RawSession[struct{}])(nil)
	_ tabula.OperationSession[struct{}] = (*Session[struct{}])(nil)
	_ tabula.OperationSession[struct{}] = (*RawSession[struct{}])(nil)
)

var driverHooks = txcore.DriverHooks{Prefix: "stdsql"}

func SetLocalConfig(ctx context.Context, tx *sql.Tx, key, value string) error {
	return txcore.SetLocalConfig(ctx, "stdsql", sqlTx{tx}, key, value)
}

func SetLocalRole(ctx context.Context, tx *sql.Tx, role string) error {
	return txcore.SetLocalRole(ctx, "stdsql", sqlTx{tx}, role)
}

type sqlQueryer struct {
	db interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	}
}

func (q sqlQueryer) QueryRowScan(ctx context.Context, query string, args []any, dest ...any) error {
	return q.db.QueryRowContext(ctx, query, args...).Scan(dest...)
}

func (q sqlQueryer) Query(ctx context.Context, query string, args []any) (txcore.Rows, error) {
	return q.db.QueryContext(ctx, query, args...)
}

type sqlTx struct{ tx *sql.Tx }

func (t sqlTx) QueryRowScan(ctx context.Context, query string, args []any, dest ...any) error {
	return t.tx.QueryRowContext(ctx, query, args...).Scan(dest...)
}

func (t sqlTx) Query(ctx context.Context, query string, args []any) (txcore.Rows, error) {
	return t.tx.QueryContext(ctx, query, args...)
}

func (t sqlTx) Exec(ctx context.Context, query string, args []any) (int64, error) {
	res, err := t.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (t sqlTx) Commit(context.Context) error   { return t.tx.Commit() }
func (t sqlTx) Rollback(context.Context) error { return t.tx.Rollback() }

type sqlBeginner struct{ db *sql.DB }

func (b sqlBeginner) BeginTx(ctx context.Context, opts *sql.TxOptions) (txcore.Tx, error) {
	tx, err := b.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return sqlTx{tx}, nil
}

func (sqlBeginner) IsReadOnly(opts *sql.TxOptions) bool { return opts != nil && opts.ReadOnly }
func (sqlBeginner) ReadOnlyOptions() *sql.TxOptions     { return &sql.TxOptions{ReadOnly: true} }

type Session[S any] struct {
	*txcore.Session[S]
}

func wrapSession[S any](core *txcore.Session[S]) *Session[S] {
	s := &Session[S]{Session: core}
	core.SealOwner(s)
	return s
}

func (s *Session[S]) WithinOperation(ctx context.Context, fn func(context.Context, tabula.Session[S]) error) error {
	if s == nil || s.Session == nil {
		return tabula.ErrSessionClosed
	}
	return s.Session.WithinOperation(ctx, fn)
}

func (s *Session[S]) Savepoint(ctx context.Context, name string, fn func(context.Context) error) error {
	return s.SavepointSQL(ctx, name, fn)
}

func NewSession[S any](tx *sql.Tx, scope S, policy ScopePolicy[S]) *Session[S] {
	if tx == nil {
		panic("stdsql.NewSession: tx is required")
	}
	core := txcore.NewSession(sqlTx{tx}, scope, policy, driverHooks, func(c *txcore.Session[S]) tabula.Session[S] {
		return wrapSession(c)
	})
	return wrapSession(core)
}

type RawSession[S any] struct {
	*txcore.RawSession[S]
	sess *Session[S]
}

func (s *RawSession[S]) Tx() *sql.Tx {
	if s == nil || s.sess == nil || s.sess.Tx() == nil {
		return nil
	}
	return s.sess.Tx().(sqlTx).tx
}

func (s *RawSession[S]) Session() *Session[S] {
	if s == nil {
		return nil
	}
	return s.sess
}

func (s *RawSession[S]) WithinOperation(ctx context.Context, fn func(context.Context, tabula.Session[S]) error) error {
	if s == nil || s.RawSession == nil {
		return tabula.ErrSessionClosed
	}
	return s.RawSession.WithinOperation(ctx, fn)
}

func (s *RawSession[S]) Savepoint(ctx context.Context, name string, fn func(context.Context) error) error {
	if s == nil || s.sess == nil {
		return tabula.ErrSessionClosed
	}
	return s.sess.Savepoint(ctx, name, fn)
}

type Runner[S any] struct {
	*txcore.Runner[S, *sql.TxOptions, *Session[S], *RawSession[S]]
}

func NewRunner[S any](db *sql.DB, policy ScopePolicy[S], opts RunnerOptions) (*Runner[S], error) {
	if db == nil {
		return nil, errors.New("stdsql.NewRunner: db is required")
	}
	core, err := txcore.NewRunner(
		sqlBeginner{db},
		driverHooks,
		policy,
		opts,
		wrapSession[S],
		func(raw *txcore.RawSession[S], sess *Session[S]) *RawSession[S] {
			return &RawSession[S]{RawSession: raw, sess: sess}
		},
	)
	if err != nil {
		return nil, err
	}
	return &Runner[S]{Runner: core}, nil
}

func (r *Runner[S]) WithinIsolation(ctx context.Context, scope S, level sql.IsolationLevel, fn func(context.Context, *Session[S]) error) error {
	return r.WithinWith(ctx, scope, RunOptions[S]{TxOptions: &sql.TxOptions{Isolation: level}}, fn)
}

func (r *Runner[S]) WithinOptions(ctx context.Context, scope S, opts *sql.TxOptions, fn func(context.Context, *Session[S]) error) error {
	return r.WithinWith(ctx, scope, RunOptions[S]{TxOptions: opts}, fn)
}

func (r *Runner[S]) WithinRaw(ctx context.Context, scope S, fn func(context.Context, *RawSession[S]) error) error {
	return r.WithinRawOptions(ctx, scope, nil, fn)
}

func (r *Runner[S]) WithinRawOptions(ctx context.Context, scope S, opts *sql.TxOptions, fn func(context.Context, *RawSession[S]) error) error {
	return r.WithinRawWith(ctx, scope, opts, fn)
}

func (r *Runner[S]) WithinSharedOptions(ctx context.Context, opts *sql.TxOptions, fn func(context.Context, *Shared[S]) error) error {
	return r.WithinSharedWith(ctx, opts, fn)
}

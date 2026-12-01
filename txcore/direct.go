package txcore

import (
	"context"
	"errors"

	"github.com/0xJean/tabula"
)

var (
	_ tabula.Session[struct{}] = (*directSession[struct{}])(nil)
	_ tabula.AuthorizedSession = (*directSession[struct{}])(nil)
)

// DirectPool binds request scopes onto a read-only pool Queryer without opening
// a transaction per request.
type DirectPool[S any] struct {
	reader     Queryer
	guard      func(string) error
	hooks      DriverHooks
	isUnscoped func(S) bool
	scopeLog   func(S) string
	key        tabula.SessionKey
	authority  tabula.SQLAuthority
	obs        *tabula.Observer
	closeFn    func() error
}

// DirectPoolConfig configures a DirectPool created by NewDirectPool.
type DirectPoolConfig[S any] struct {
	Reader       Queryer
	Guard        func(string) error
	Hooks        DriverHooks
	IsUnscoped   func(S) bool
	ScopeLog     func(S) string
	SessionKey   tabula.SessionKey
	SQLAuthority tabula.SQLAuthority
	Observer     *tabula.Observer
	Close        func() error
}

// NewDirectPool creates a read-only DirectPool wrapping cfg.Reader.
func NewDirectPool[S any](cfg DirectPoolConfig[S]) *DirectPool[S] {
	return &DirectPool[S]{
		reader:     cfg.Reader,
		guard:      DirectGuard(cfg.Guard),
		hooks:      cfg.Hooks,
		isUnscoped: cfg.IsUnscoped,
		scopeLog:   cfg.ScopeLog,
		key:        cfg.SessionKey,
		authority:  cfg.SQLAuthority,
		obs:        cfg.Observer,
		closeFn:    cfg.Close,
	}
}

// DirectGuard composes tabula.GuardReadOnly with an optional user guard.
func DirectGuard(user func(string) error) func(string) error {
	return func(query string) error {
		if err := tabula.GuardReadOnly(query); err != nil {
			return err
		}
		if user != nil {
			return user(query)
		}
		return nil
	}
}

// Session binds scope without opening a transaction or checking out a connection.
func (p *DirectPool[S]) Session(scope S) tabula.Session[S] {
	s := &directSession[S]{
		authority: p.authority,
		reader:    p.reader,
		guard:     p.guard,
		hooks:     p.hooks,
		scope:     scope,
		unscoped:  p.isUnscoped != nil && p.isUnscoped(scope),
		scopeLog:  p.scopeLog,
		obs:       p.obs,
	}
	s.proof = p.key.Sign(s)
	return s
}

// Close releases the underlying connection pool.
func (p *DirectPool[S]) Close() error {
	if p.closeFn == nil {
		return nil
	}
	return p.closeFn()
}

type directSession[S any] struct {
	authority tabula.SQLAuthority
	reader    Queryer
	guard     func(string) error
	hooks     DriverHooks
	scope     S
	unscoped  bool
	scopeLog  func(S) string
	proof     tabula.SessionProof
	obs       *tabula.Observer
}

func (s *directSession[S]) Scope() S                           { return s.scope }
func (s *directSession[S]) Unscoped() bool                     { return s.unscoped }
func (s *directSession[S]) ReadOnly() bool                     { return true }
func (s *directSession[S]) SessionProof() tabula.SessionProof  { return s.proof }
func (s *directSession[S]) SQLAuthority() tabula.SQLAuthority  { return s.authority }
func (s *directSession[S]) TabulaObserved() tabula.ObserveMask { return s.obs.Signals() }

func (s *directSession[S]) scopeLabel() string {
	if s.scopeLog == nil {
		return ""
	}
	return s.scopeLog(s.scope)
}

func (s *directSession[S]) Exec(context.Context, string, ...any) (int64, error) {
	if s.authority.DeniesLegacySQL() {
		return 0, errors.Join(tabula.ErrReadOnly, tabula.ErrLegacySQL)
	}
	return 0, tabula.ErrReadOnly
}

func (s *directSession[S]) Returning(context.Context, string, []any, ...any) error {
	if s.authority.DeniesLegacySQL() {
		return errors.Join(tabula.ErrReadOnly, tabula.ErrLegacySQL)
	}
	return tabula.ErrReadOnly
}

func (s *directSession[S]) Scan(ctx context.Context, query string, args []any, dest ...any) error {
	if s.authority.DeniesLegacySQL() {
		return tabula.ErrLegacySQL
	}
	return s.scan(ctx, query, args, dest...)
}

func (s *directSession[S]) scan(ctx context.Context, query string, args []any, dest ...any) error {
	if err := s.guard(query); err != nil {
		return err
	}
	tagged := s.obs.TagSQL(ctx, query)
	opCtx, done := s.obs.Start(ctx, s.scopeLabel(), query, args)
	err := WrapReadOnlyErr(s.reader.QueryRowScan(opCtx, tagged, args, dest...))
	done(-1, err)
	return err
}

func (s *directSession[S]) Each(ctx context.Context, query string, args []any, visit func(func(...any) error) error) error {
	if s.authority.DeniesLegacySQL() {
		return tabula.ErrLegacySQL
	}
	return s.each(ctx, query, args, visit)
}

func (s *directSession[S]) each(ctx context.Context, query string, args []any, visit func(func(...any) error) error) error {
	if err := s.guard(query); err != nil {
		return err
	}
	tagged := s.obs.TagSQL(ctx, query)
	opCtx, done := s.obs.Start(ctx, s.scopeLabel(), query, args)
	rows, err := s.reader.Query(opCtx, tagged, args)
	if err != nil {
		err = WrapReadOnlyErr(err)
		done(0, err)
		return err
	}
	defer func() { _ = rows.Close() }()
	var count int64
	for rows.Next() {
		if err := visit(rows.Scan); err != nil {
			err = callbackReadError(rows, err)
			done(count, err)
			return err
		}
		count++
	}
	err = WrapReadOnlyErr(rows.Err())
	done(count, err)
	return err
}

func (s *directSession[S]) openRead(method tabula.CallMethod, call tabula.AuthorizedStatement) (tabula.AuthorizedSQL, error) {
	q, err := s.authority.Open(s, method, call)
	if err != nil {
		return tabula.AuthorizedSQL{}, err
	}
	if q.Effects&(tabula.EffectWrite|tabula.EffectRowLock|tabula.EffectAdvisoryLock) != 0 {
		return tabula.AuthorizedSQL{}, tabula.ErrReadOnly
	}
	if s.hooks.CheckAuthorizedArgs != nil {
		if err := s.hooks.CheckAuthorizedArgs(q.Args); err != nil {
			return tabula.AuthorizedSQL{}, err
		}
	}
	return q, nil
}

func (s *directSession[S]) ExecAuthorized(_ context.Context, call tabula.AuthorizedStatement) (int64, error) {
	if _, err := s.openRead(tabula.CallExec, call); err != nil {
		return 0, err
	}
	return 0, tabula.ErrReadOnly
}

func (s *directSession[S]) ScanAuthorized(ctx context.Context, call tabula.AuthorizedStatement, dest ...any) error {
	method := tabula.CallScan
	if call.Method() == tabula.CallReturning {
		method = tabula.CallReturning
	}
	q, err := s.openRead(method, call)
	if err != nil {
		return err
	}
	return s.scan(q.ObservationContext(ctx), q.Query, q.Args, dest...)
}

func (s *directSession[S]) EachAuthorized(ctx context.Context, call tabula.AuthorizedStatement, visit func(func(...any) error) error) error {
	method := tabula.CallEach
	if call.Method() == tabula.CallReturningEach {
		method = tabula.CallReturningEach
	}
	q, err := s.openRead(method, call)
	if err != nil {
		return err
	}
	return s.each(q.ObservationContext(ctx), q.Query, q.Args, visit)
}

package txcore

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/internal/sqlcache"
)

var (
	_ tabula.Session[struct{}] = (*Session[struct{}])(nil)
	_ tabula.Session[struct{}] = (*RawSession[struct{}])(nil)
	_ tabula.AuthorizedSession = (*Session[struct{}])(nil)
	_ tabula.AuthorizedSession = (*RawSession[struct{}])(nil)
)

// Session implements tabula.Session[S], tabula.AuthorizedSession, and
// tabula.OperationSession[S] over one driver Tx without exposing the raw
// transaction.
type Session[S any] struct {
	hooks         DriverHooks
	authority     tabula.SQLAuthority
	statements    tabula.StatementGuard
	builtInGuard  func(string) error
	userGuard     func(string) error
	guardCache    *sqlcache.Cache
	guard         func(string) error
	mu            *statementLock
	operation     *operationLease
	checkCallback func(context.Context) error
	closed        atomic.Bool
	tx            Tx
	scope         S
	unscoped      bool
	readOnly      bool
	readRole      bool
	denied        error
	key           tabula.SessionKey
	owner         any
	proof         tabula.SessionProof
	obs           *tabula.Observer
	scopeLog      func(S) string
	shared        sharedApplier[S]
	wrapChild     func(*Session[S]) tabula.Session[S]
}

type sharedApplier[S any] interface {
	applyFor(ctx context.Context, tx Tx, scope S, unscoped bool) error
}

// RawSession wraps a *Session[S] with instance-bound authority and proof for a
// driver's raw-transaction escape handle.
type RawSession[S any] struct {
	sess  *Session[S]
	owner any
	proof tabula.SessionProof
}

// NewRawSession creates a RawSession backed by sess and binds its SessionProof
// and SQLAuthority owner identity to outer.
func NewRawSession[S any](sess *Session[S], outer any) *RawSession[S] {
	r := &RawSession[S]{sess: sess, owner: outer}
	if sess != nil {
		r.proof = sess.key.Sign(outer)
	}
	return r
}

// NewSession wraps an existing driver Tx with scope and policy as an unsealed
// migration handle. Pass outer (the driver wrapper pointer) to bind owner identity.
func NewSession[S any](tx Tx, scope S, policy ScopePolicy[S], hooks DriverHooks, wrapChild func(*Session[S]) tabula.Session[S]) *Session[S] {
	unscoped := policy.IsUnscoped != nil && policy.IsUnscoped(scope)
	s := &Session[S]{
		hooks:     hooks,
		mu:        new(statementLock),
		tx:        tx,
		scope:     scope,
		unscoped:  unscoped,
		scopeLog:  policy.ScopeLog,
		guard:     policy.GuardQuery,
		wrapChild: wrapChild,
	}
	s.owner = s
	return s
}

// SealOwner binds this session's owner identity and A4 SessionProof to outer.
func (s *Session[S]) SealOwner(outer any) {
	s.owner = outer
	s.proof = s.key.Sign(outer)
}

// Tx returns the underlying driver Tx adapter for driver packages.
func (s *Session[S]) Tx() Tx {
	if s == nil {
		return nil
	}
	return s.tx
}

func (s *Session[S]) prefix() string {
	if s != nil && s.hooks.Prefix != "" {
		return s.hooks.Prefix
	}
	return "txcore"
}

func (s *Session[S]) close() {
	s.mu.close()
}

// Scope returns the session's bound scope value.
func (s *Session[S]) Scope() S {
	if s == nil {
		var zero S
		return zero
	}
	return s.scope
}

// Unscoped reports whether this session bypasses row-level scope predicates.
func (s *Session[S]) Unscoped() bool { return s != nil && s.unscoped }

// ReadOnly reports whether this handle permits only reads.
func (s *Session[S]) ReadOnly() bool { return s != nil && s.readOnly }

// SessionProof returns the instance-bound proof for A4 sealed registries.
func (s *Session[S]) SessionProof() tabula.SessionProof {
	if s == nil {
		return tabula.SessionProof{}
	}
	return s.proof
}

// SQLAuthority returns the registry credential configured on the runner.
func (s *Session[S]) SQLAuthority() tabula.SQLAuthority {
	if s == nil {
		return tabula.SQLAuthority{}
	}
	return s.authority
}

// TabulaObserved reports which observability signals this session owns.
func (s *Session[S]) TabulaObserved() tabula.ObserveMask {
	if s == nil {
		return 0
	}
	return s.obs.Signals()
}

func (s *Session[S]) scopeLabel() string {
	if s == nil || s.scopeLog == nil {
		return ""
	}
	return s.scopeLog(s.scope)
}

func (s *Session[S]) tryLock() error {
	if s == nil || s.mu == nil {
		return tabula.ErrSessionClosed
	}
	locked := s.mu.TryLock()
	if err := s.checkState(); err != nil {
		if locked {
			s.mu.Unlock()
		}
		return err
	}
	if !locked {
		return tabula.ErrSessionBusy
	}
	if s.mu.cursor != nil || s.mu.operation != s.operation {
		s.mu.Unlock()
		return tabula.ErrSessionBusy
	}
	return nil
}

// CheckContext validates handle liveness and callback-context ancestry.
func (s *Session[S]) CheckContext(ctx context.Context) error { return s.checkContext(ctx) }

func (s *Session[S]) checkContext(ctx context.Context) error {
	if s == nil {
		return tabula.ErrSessionClosed
	}
	if s.mu == nil {
		return nil
	}
	if err := s.checkState(); err != nil {
		return err
	}
	if s.checkCallback != nil {
		return s.checkCallback(ctx)
	}
	if s.mu.checkCallback != nil {
		return s.mu.checkCallback(ctx)
	}
	return nil
}

func (s *Session[S]) checkState() error {
	if s == nil || s.mu == nil || s.mu.closed.Load() || s.closed.Load() {
		return tabula.ErrSessionClosed
	}
	if s.operation != nil && s.operation.closed.Load() {
		return tabula.ErrSessionClosed
	}
	if s.denied != nil {
		return s.denied
	}
	return s.mu.operationError()
}

// TryLock reserves the underlying transaction lock for a driver-specific
// operation such as binary COPY. Call Unlock when done.
func (s *Session[S]) TryLock() error { return s.tryLock() }

// Unlock releases the lock acquired by TryLock.
func (s *Session[S]) Unlock() {
	if s != nil && s.mu != nil {
		s.mu.Unlock()
	}
}

// CheckGuard evaluates the session's configured query guard on query.
func (s *Session[S]) CheckGuard(query string) error {
	if s == nil {
		return tabula.ErrSessionClosed
	}
	if s.guard != nil {
		return s.guard(query)
	}
	return nil
}

// ApplyScope reapplies shared-transaction GUCs/role when running under Shared.
func (s *Session[S]) ApplyScope(ctx context.Context) error { return s.applyScope(ctx) }

func (s *Session[S]) applyScope(ctx context.Context) error {
	if s == nil {
		return tabula.ErrSessionClosed
	}
	if s.shared == nil {
		return nil
	}
	return s.shared.applyFor(ctx, s.tx, s.scope, s.unscoped)
}

// StartObserve starts a session-level observation span for a driver operation.
func (s *Session[S]) StartObserve(ctx context.Context, query string, args []any) (context.Context, func(int64, error)) {
	return s.obs.Start(ctx, s.scopeLabel(), query, args)
}

func (s *Session[S]) check(method, query string, args []any) error {
	if err := s.checkReadOnly(query); err != nil {
		return err
	}
	if s.statements.Enabled() && s.hooks.CheckRawArgs != nil {
		if err := s.hooks.CheckRawArgs(args); err != nil {
			return err
		}
	}
	if err := s.statements.Check(method, query); err != nil {
		return err
	}
	return s.CheckGuard(query)
}

func (s *Session[S]) checkReadOnly(query string) error {
	if s.readRole {
		return tabula.GuardReadOnly(query)
	}
	if s.readOnly {
		return tabula.GuardReadOnlyTransaction(query)
	}
	return nil
}

func (s *Session[S]) allowText(ctx context.Context) error {
	if s == nil {
		return tabula.ErrSessionClosed
	}
	if !s.authority.DeniesLegacySQL() {
		return nil
	}
	if err := s.checkContext(ctx); err != nil {
		return err
	}
	if err := s.checkState(); err != nil {
		return err
	}
	return tabula.ErrLegacySQL
}

// Exec executes SQL text on a runner that allows it.
func (s *Session[S]) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	if err := s.allowText(ctx); err != nil {
		return 0, err
	}
	if err := s.checkContext(ctx); err != nil {
		return 0, err
	}
	if s.readRole {
		if err := s.checkState(); err != nil {
			return 0, err
		}
		return 0, tabula.ErrReadOnly
	}
	if err := s.check("Exec", query, args); err != nil {
		return 0, err
	}
	return s.execChecked(ctx, query, args)
}

// Scan reads a single row on a runner that allows SQL text.
func (s *Session[S]) Scan(ctx context.Context, query string, args []any, dest ...any) error {
	if err := s.allowText(ctx); err != nil {
		return err
	}
	return s.scan(ctx, "Scan", query, args, dest...)
}

// Returning reads one row from a write on a runner that allows SQL text.
func (s *Session[S]) Returning(ctx context.Context, query string, args []any, dest ...any) error {
	if err := s.allowText(ctx); err != nil {
		return err
	}
	if s.readRole {
		if err := s.checkContext(ctx); err != nil {
			return err
		}
		if err := s.checkState(); err != nil {
			return err
		}
		return tabula.ErrReadOnly
	}
	return s.scan(ctx, "Returning", query, args, dest...)
}

// Each streams rows on a runner that allows SQL text.
func (s *Session[S]) Each(ctx context.Context, query string, args []any, visit func(func(...any) error) error) error {
	if err := s.allowText(ctx); err != nil {
		return err
	}
	if err := s.checkContext(ctx); err != nil {
		return err
	}
	if err := s.check("Each", query, args); err != nil {
		return err
	}
	return s.eachChecked(ctx, query, args, visit)
}

func (s *Session[S]) scan(ctx context.Context, method, query string, args []any, dest ...any) error {
	if err := s.checkContext(ctx); err != nil {
		return err
	}
	if err := s.check(method, query, args); err != nil {
		return err
	}
	return s.scanChecked(ctx, query, args, dest...)
}

func (s *Session[S]) execChecked(ctx context.Context, query string, args []any) (int64, error) {
	if err := s.tryLock(); err != nil {
		return 0, err
	}
	defer s.mu.Unlock()
	if err := s.applyScope(ctx); err != nil {
		return 0, err
	}
	tagged := s.obs.TagSQL(ctx, query)
	opCtx, done := s.obs.Start(ctx, s.scopeLabel(), query, args)
	n, err := s.tx.Exec(opCtx, tagged, args)
	if err != nil {
		err = WrapReadOnlyErr(err)
		done(0, err)
		return 0, err
	}
	done(n, nil)
	return n, nil
}

func (s *Session[S]) scanChecked(ctx context.Context, query string, args []any, dest ...any) error {
	if err := s.tryLock(); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if err := s.applyScope(ctx); err != nil {
		return err
	}
	tagged := s.obs.TagSQL(ctx, query)
	opCtx, done := s.obs.Start(ctx, s.scopeLabel(), query, args)
	err := WrapReadOnlyErr(s.tx.QueryRowScan(opCtx, tagged, args, dest...))
	done(-1, err)
	return err
}

func (s *Session[S]) eachChecked(ctx context.Context, query string, args []any, decode func(func(...any) error) error) error {
	if err := s.tryLock(); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if err := s.applyScope(ctx); err != nil {
		return err
	}
	tagged := s.obs.TagSQL(ctx, query)
	opCtx, done := s.obs.Start(ctx, s.scopeLabel(), query, args)
	rows, err := s.tx.Query(opCtx, tagged, args)
	if err != nil {
		err = WrapReadOnlyErr(err)
		done(0, err)
		return err
	}
	return s.mu.each(rows, decode, done)
}

func (s *Session[S]) openAuthorized(ctx context.Context, owner any, method tabula.CallMethod, call tabula.AuthorizedStatement) (tabula.AuthorizedSQL, error) {
	if err := s.checkState(); err != nil {
		return tabula.AuthorizedSQL{}, err
	}
	if s.checkCallback != nil {
		if err := s.checkCallback(ctx); err != nil {
			return tabula.AuthorizedSQL{}, err
		}
	} else if s.mu.checkCallback != nil {
		if err := s.mu.checkCallback(ctx); err != nil {
			return tabula.AuthorizedSQL{}, err
		}
	}
	q, err := s.authority.Open(owner, method, call)
	if err != nil {
		return tabula.AuthorizedSQL{}, err
	}
	if (s.readOnly || s.readRole) && q.Effects&(tabula.EffectWrite|tabula.EffectRowLock) != 0 {
		return tabula.AuthorizedSQL{}, tabula.ErrReadOnly
	}
	if s.hooks.CheckAuthorizedArgs != nil {
		if err := s.hooks.CheckAuthorizedArgs(q.Args); err != nil {
			return tabula.AuthorizedSQL{}, err
		}
	}
	writePath := q.Effects&tabula.EffectWrite != 0 && (method == tabula.CallExec || method == tabula.CallReturning || method == tabula.CallReturningEach)
	if s.guardCache != nil {
		cacheMethod := method
		if writePath {
			if err := s.statements.CheckAuthorized(s.authority, owner, method, call); err != nil {
				return tabula.AuthorizedSQL{}, err
			}
			cacheMethod = 0
		}
		flags := guardFlags(cacheMethod, s.readOnly, s.readRole)
		hit, err := s.guardCache.Lookup(flags, q.Query)
		if !hit {
			if !writePath {
				err = s.statements.CheckAuthorized(s.authority, owner, method, call)
			}
			if err == nil {
				err = s.checkReadOnly(q.Query)
			}
			if err == nil && s.builtInGuard != nil {
				err = s.builtInGuard(q.Query)
			}
			err = s.guardCache.Store(flags, q.Query, err)
		}
		if err != nil {
			return tabula.AuthorizedSQL{}, err
		}
		if s.userGuard != nil {
			if err := s.userGuard(q.Query); err != nil {
				return tabula.AuthorizedSQL{}, err
			}
		}
		return q, nil
	}
	if err := s.statements.CheckAuthorized(s.authority, owner, method, call); err != nil {
		return tabula.AuthorizedSQL{}, err
	}
	if err := s.checkReadOnly(q.Query); err != nil {
		return tabula.AuthorizedSQL{}, err
	}
	if err := s.CheckGuard(q.Query); err != nil {
		return tabula.AuthorizedSQL{}, err
	}
	return q, nil
}

// ExecAuthorized executes a registered mutation and returns its affected-row count.
func (s *Session[S]) ExecAuthorized(ctx context.Context, call tabula.AuthorizedStatement) (int64, error) {
	if s == nil {
		return 0, tabula.ErrSessionClosed
	}
	return s.execAuthorized(ctx, s.owner, call)
}

func (s *Session[S]) execAuthorized(ctx context.Context, owner any, call tabula.AuthorizedStatement) (int64, error) {
	q, err := s.openAuthorized(ctx, owner, tabula.CallExec, call)
	if err != nil {
		return 0, err
	}
	return s.execChecked(q.ObservationContext(ctx), q.Query, q.Args)
}

// ScanAuthorized decodes one result of a registered read or write.
func (s *Session[S]) ScanAuthorized(ctx context.Context, call tabula.AuthorizedStatement, dest ...any) error {
	if s == nil {
		return tabula.ErrSessionClosed
	}
	return s.scanAuthorized(ctx, s.owner, call, dest...)
}

func (s *Session[S]) scanAuthorized(ctx context.Context, owner any, call tabula.AuthorizedStatement, dest ...any) error {
	method := tabula.CallScan
	if call.Method() == tabula.CallReturning {
		method = tabula.CallReturning
	}
	q, err := s.openAuthorized(ctx, owner, method, call)
	if err != nil {
		return err
	}
	return s.scanChecked(q.ObservationContext(ctx), q.Query, q.Args, dest...)
}

// EachAuthorized streams a registered read or multirow write.
func (s *Session[S]) EachAuthorized(ctx context.Context, call tabula.AuthorizedStatement, visit func(func(...any) error) error) error {
	if s == nil {
		return tabula.ErrSessionClosed
	}
	return s.eachAuthorized(ctx, s.owner, call, visit)
}

func (s *Session[S]) eachAuthorized(ctx context.Context, owner any, call tabula.AuthorizedStatement, visit func(func(...any) error) error) error {
	method := tabula.CallEach
	if call.Method() == tabula.CallReturningEach {
		method = tabula.CallReturningEach
	}
	q, err := s.openAuthorized(ctx, owner, method, call)
	if err != nil {
		return err
	}
	return s.eachChecked(q.ObservationContext(ctx), q.Query, q.Args, visit)
}

// SavepointSQL runs fn inside a named PostgreSQL SAVEPOINT on the same Tx.
func (s *Session[S]) SavepointSQL(ctx context.Context, name string, fn func(context.Context) error) (err error) {
	if err := s.checkContext(ctx); err != nil {
		return err
	}
	if name == "" {
		return errors.New(s.prefix() + ".Savepoint: name is required")
	}
	quoted := QuoteIdent(name)
	start := func() error {
		if err := s.tryLock(); err != nil {
			return err
		}
		defer s.mu.Unlock()
		_, err := s.tx.Exec(ctx, "SAVEPOINT "+quoted, nil)
		return err
	}
	if err := start(); err != nil {
		return err
	}
	execSP := func(spCtx context.Context, stmt string) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.mu.abandonOperations(s.operation)
		if err := s.checkState(); err != nil {
			return err
		}
		s.mu.closeCursor(tabula.ErrSessionClosed)
		_, err := s.tx.Exec(spCtx, stmt, nil)
		return err
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if p := recover(); p != nil {
			_ = execSP(context.WithoutCancel(ctx), "ROLLBACK TO SAVEPOINT "+quoted)
			_ = execSP(context.WithoutCancel(ctx), "RELEASE SAVEPOINT "+quoted)
			panic(p)
		}
		rbErr := execSP(context.WithoutCancel(ctx), "ROLLBACK TO SAVEPOINT "+quoted)
		relErr := execSP(context.WithoutCancel(ctx), "RELEASE SAVEPOINT "+quoted)
		if err == nil {
			err = errors.Join(rbErr, relErr)
		}
	}()
	if err := fn(ctx); err != nil {
		return err
	}
	if err := execSP(ctx, "RELEASE SAVEPOINT "+quoted); err != nil {
		return err
	}
	committed = true
	return nil
}

// SavepointNested runs fn inside a driver-managed nested transaction (e.g.
// pgx.Tx.Begin). The child *Session[S] preserves all guards and caches and is
// closed on return.
func (s *Session[S]) SavepointNested(ctx context.Context, begin func(context.Context) (Tx, error), fn func(context.Context, *Session[S]) error) (err error) {
	if err := s.checkContext(ctx); err != nil {
		return err
	}
	if fn == nil {
		return errors.New(s.prefix() + ".Savepoint: callback is required")
	}
	start := func() (Tx, error) {
		if err := s.tryLock(); err != nil {
			return nil, err
		}
		defer s.mu.Unlock()
		return begin(ctx)
	}
	nested, err := start()
	if err != nil {
		return err
	}
	child := &Session[S]{
		hooks:         s.hooks,
		authority:     s.authority,
		statements:    s.statements,
		builtInGuard:  s.builtInGuard,
		userGuard:     s.userGuard,
		guardCache:    s.guardCache,
		guard:         s.guard,
		mu:            s.mu,
		operation:     s.operation,
		checkCallback: s.checkCallback,
		tx:            nested,
		scope:         s.scope,
		unscoped:      s.unscoped,
		readOnly:      s.readOnly,
		readRole:      s.readRole,
		denied:        s.denied,
		key:           s.key,
		obs:           s.obs,
		scopeLog:      s.scopeLog,
		shared:        s.shared,
		wrapChild:     s.wrapChild,
	}
	child.SealOwner(child)
	release := false
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.mu.abandonOperations(s.operation)
		child.closed.Store(true)
		if closed := s.checkState(); closed != nil {
			if err == nil {
				err = closed
			}
			return
		}
		s.mu.closeCursor(tabula.ErrSessionClosed)
		if release {
			err = nested.Commit(ctx)
			if err == nil {
				return
			}
		}
		_ = nested.Rollback(context.WithoutCancel(ctx))
	}()
	if err := fn(ctx, child); err != nil {
		return err
	}
	release = true
	return nil
}

// SQLAuthority returns the credential of the underlying session.
func (s *RawSession[S]) SQLAuthority() tabula.SQLAuthority {
	if s == nil || s.sess == nil {
		return tabula.SQLAuthority{}
	}
	return s.sess.authority
}

// SessionProof returns the instance-bound proof for this RawSession.
func (s *RawSession[S]) SessionProof() tabula.SessionProof {
	if s == nil {
		return tabula.SessionProof{}
	}
	return s.proof
}

// TabulaObserved reports which observability signals this session owns.
func (s *RawSession[S]) TabulaObserved() tabula.ObserveMask {
	if s == nil {
		return 0
	}
	return s.sess.TabulaObserved()
}

// Scope returns the session's bound scope value.
func (s *RawSession[S]) Scope() S {
	if s == nil {
		var zero S
		return zero
	}
	return s.sess.Scope()
}

// Unscoped reports whether this session bypasses row-level scope predicates.
func (s *RawSession[S]) Unscoped() bool { return s != nil && s.sess.Unscoped() }

// ReadOnly reports whether this handle permits only reads.
func (s *RawSession[S]) ReadOnly() bool { return s != nil && s.sess.ReadOnly() }

// Exec executes a statement and returns its affected row count.
func (s *RawSession[S]) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	if s == nil {
		return 0, tabula.ErrSessionClosed
	}
	return s.sess.Exec(ctx, query, args...)
}

// Scan executes a single-row query and scans into dest.
func (s *RawSession[S]) Scan(ctx context.Context, query string, args []any, dest ...any) error {
	if s == nil {
		return tabula.ErrSessionClosed
	}
	return s.sess.Scan(ctx, query, args, dest...)
}

// Returning executes a write with RETURNING and scans the returned row into dest.
func (s *RawSession[S]) Returning(ctx context.Context, query string, args []any, dest ...any) error {
	if s == nil {
		return tabula.ErrSessionClosed
	}
	return s.sess.Returning(ctx, query, args, dest...)
}

// Each streams all rows of query through decode.
func (s *RawSession[S]) Each(ctx context.Context, query string, args []any, decode func(func(...any) error) error) error {
	if s == nil {
		return tabula.ErrSessionClosed
	}
	return s.sess.Each(ctx, query, args, decode)
}

// ExecAuthorized verifies a registered mutation for this raw-session instance.
func (s *RawSession[S]) ExecAuthorized(ctx context.Context, call tabula.AuthorizedStatement) (int64, error) {
	if s == nil || s.sess == nil {
		return 0, tabula.ErrSessionClosed
	}
	return s.sess.execAuthorized(ctx, s.owner, call)
}

// ScanAuthorized verifies a registered single-row call for this instance.
func (s *RawSession[S]) ScanAuthorized(ctx context.Context, call tabula.AuthorizedStatement, dest ...any) error {
	if s == nil || s.sess == nil {
		return tabula.ErrSessionClosed
	}
	return s.sess.scanAuthorized(ctx, s.owner, call, dest...)
}

// EachAuthorized verifies a registered streaming call for this instance.
func (s *RawSession[S]) EachAuthorized(ctx context.Context, call tabula.AuthorizedStatement, visit func(func(...any) error) error) error {
	if s == nil || s.sess == nil {
		return tabula.ErrSessionClosed
	}
	return s.sess.eachAuthorized(ctx, s.owner, call, visit)
}

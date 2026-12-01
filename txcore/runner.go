package txcore

import (
	"context"
	"errors"
	"fmt"

	"github.com/0xJean/tabula"
)

// Runner opens role-bound, guarded PostgreSQL transactions via Beginner[O] and
// wraps each txcore.Session[S] into driver-specific Sess and Raw handles.
type Runner[S, O any, Sess tabula.Session[S], Raw any] struct {
	beginner Beginner[O]
	hooks    DriverHooks
	compiled compiledPolicy[S]
	opts     RunnerOptions
	obs      *tabula.Observer
	readObs  *tabula.Observer
	wrapSess func(*Session[S]) Sess
	wrapRaw  func(*RawSession[S], Sess) Raw
}

// NewRunner validates policy and opts and creates a guarded Runner.
func NewRunner[S, O any, Sess tabula.Session[S], Raw any](
	beginner Beginner[O],
	hooks DriverHooks,
	policy ScopePolicy[S],
	opts RunnerOptions,
	wrapSess func(*Session[S]) Sess,
	wrapRaw func(*RawSession[S], Sess) Raw,
) (*Runner[S, O, Sess, Raw], error) {
	compiled, err := compilePolicy(hooks.Prefix, policy, opts)
	if err != nil {
		return nil, err
	}
	obsConfig := tabula.ObserverConfig{
		Role:                opts.Role,
		Tracer:              opts.Tracer,
		RawErrorDiagnostics: opts.RawErrorDiagnostics,
		Metrics:             opts.Metrics,
		Log:                 opts.Log,
		Sanitize:            opts.Sanitize,
		TagStatements:       opts.TagStatements,
	}
	obs := tabula.NewObserver(obsConfig)
	var readObs *tabula.Observer
	if opts.UnscopedReadRole != "" {
		obsConfig.Role = opts.UnscopedReadRole
		readObs = tabula.NewObserver(obsConfig)
	}
	return &Runner[S, O, Sess, Raw]{
		beginner: beginner,
		hooks:    hooks,
		compiled: compiled,
		opts:     opts,
		obs:      obs,
		readObs:  readObs,
		wrapSess: wrapSess,
		wrapRaw:  wrapRaw,
	}, nil
}

// Within runs fn in a read-write transaction with default options.
func (r *Runner[S, O, Sess, Raw]) Within(ctx context.Context, scope S, fn func(context.Context, Sess) error) error {
	return r.WithinWith(ctx, scope, RunOptions[O, Sess]{}, fn)
}

// WithinReadOnly runs fn in a READ ONLY transaction with the first snapshot
// established before calling fn.
func (r *Runner[S, O, Sess, Raw]) WithinReadOnly(ctx context.Context, scope S, fn func(context.Context, Sess) error) error {
	return r.WithinWith(ctx, scope, RunOptions[O, Sess]{TxOptions: r.beginner.ReadOnlyOptions()}, fn)
}

// WithinWith runs fn inside a transaction configured with runOpts, including an
// optional BeforeCommit step executed on a fresh handle before COMMIT.
func (r *Runner[S, O, Sess, Raw]) WithinWith(ctx context.Context, scope S, runOpts RunOptions[O, Sess], fn func(context.Context, Sess) error) error {
	if fn == nil {
		return errors.New(r.compiled.prefix + ": callback is required")
	}
	return r.runTx(ctx, scope, runOpts, false, func(txCtx context.Context, s Sess, _ Raw) error {
		return fn(txCtx, s)
	})
}

// WithinRawWith runs fn with a raw escape handle under explicit TxOptions O.
func (r *Runner[S, O, Sess, Raw]) WithinRawWith(ctx context.Context, scope S, opts O, fn func(context.Context, Raw) error) error {
	if fn == nil {
		return errors.New(r.compiled.prefix + ": callback is required")
	}
	if r.opts.SQLAuthority.DeniesLegacySQL() {
		return tabula.ErrLegacySQL
	}
	if !r.opts.ExposeTx {
		return fmt.Errorf("%w: %s runner does not enable ExposeTx", tabula.ErrCapabilityDenied, r.compiled.prefix)
	}
	return r.runTx(ctx, scope, RunOptions[O, Sess]{TxOptions: opts}, true, func(txCtx context.Context, _ Sess, raw Raw) error {
		return fn(txCtx, raw)
	})
}

// WithinRetry runs the full transaction attempt up to cfg.MaxAttempts times via tabula.Retry.
func (r *Runner[S, O, Sess, Raw]) WithinRetry(ctx context.Context, scope S, cfg tabula.RetryConfig, fn func(context.Context, Sess) error) error {
	return r.WithinRetryWith(ctx, scope, cfg, RunOptions[O, Sess]{}, fn)
}

// WithinRetryWith is WithinRetry with explicit RunOptions.
func (r *Runner[S, O, Sess, Raw]) WithinRetryWith(ctx context.Context, scope S, cfg tabula.RetryConfig, runOpts RunOptions[O, Sess], fn func(context.Context, Sess) error) error {
	return tabula.Retry(ctx, cfg, func(attemptCtx context.Context) error {
		return r.WithinWith(attemptCtx, scope, runOpts, fn)
	})
}

func (r *Runner[S, O, Sess, Raw]) checkMode(readOnly, unscoped bool) error {
	if r.opts.ReadOnly && !readOnly {
		return tabula.ErrReadOnly
	}
	if unscoped {
		switch r.opts.Unscoped {
		case UnscopedDenied:
			return fmt.Errorf("%w: unscoped sessions are denied on this runner", tabula.ErrCapabilityDenied)
		case UnscopedReadOnly:
			if !readOnly {
				return tabula.ErrUnscopedRequiresReadOnly
			}
		}
	}
	return nil
}

func (r *Runner[S, O, Sess, Raw]) callbackContext(ctx context.Context, lock *statementLock) context.Context {
	if r.opts.RequireCallbackContext {
		ctx, lock.checkCallback = tabula.BindCallbackContext(ctx)
		return ctx
	}
	return tabula.MarkTransaction(ctx)
}

func (r *Runner[S, O, Sess, Raw]) wrapAsSession(core *Session[S]) tabula.Session[S] {
	return r.wrapSess(core)
}

func (r *Runner[S, O, Sess, Raw]) newBoundSession(tx Tx, scope S, unscoped, readOnly bool) (*Session[S], Sess) {
	core := &Session[S]{
		hooks:        r.hooks,
		mu:           new(statementLock),
		tx:           tx,
		scope:        scope,
		unscoped:     unscoped,
		readOnly:     readOnly,
		key:          r.opts.SessionKey,
		obs:          r.obs,
		scopeLog:     r.compiled.policy.ScopeLog,
		statements:   r.compiled.statements,
		builtInGuard: r.compiled.builtInGuard,
		userGuard:    r.compiled.userGuard,
		guardCache:   r.compiled.guardCache,
		guard:        r.compiled.guard,
		authority:    r.opts.SQLAuthority,
		wrapChild:    r.wrapAsSession,
	}
	return core, r.wrapSess(core)
}

func (r *Runner[S, O, Sess, Raw]) setupTx(ctx context.Context, tx Tx, pairs []gucPair, readOnly bool) error {
	if readOnly && r.opts.Role != "" && len(pairs) == 0 {
		pairs = append(pairs, gucPair{"role", r.opts.Role})
	} else if r.opts.Role != "" {
		if err := SetLocalRole(ctx, r.compiled.prefix, tx, r.opts.Role); err != nil {
			return err
		}
	}
	if readOnly {
		pairs = append(pairs, gucPair{"transaction_read_only", "on"})
	}
	return execSetConfigBatch(ctx, tx, pairs)
}

func (r *Runner[S, O, Sess, Raw]) runTx(
	ctx context.Context,
	scope S,
	runOpts RunOptions[O, Sess],
	wantRaw bool,
	invoke func(context.Context, Sess, Raw) error,
) error {
	if tabula.InTransaction(ctx) {
		return tabula.ErrNested
	}
	readOnly := r.beginner.IsReadOnly(runOpts.TxOptions)
	unscoped := r.compiled.policy.IsUnscoped != nil && r.compiled.policy.IsUnscoped(scope)
	if err := r.checkMode(readOnly, unscoped); err != nil {
		return err
	}
	gucs := timeoutPairs(r.opts.Timeouts)
	varPairs, err := r.compiled.collectVars(ctx, scope, unscoped, false)
	if err != nil {
		return err
	}
	gucs = append(gucs, varPairs...)

	var cancel context.CancelFunc
	if r.opts.Timeouts.Transaction > 0 {
		ctx, cancel = context.WithTimeout(ctx, r.opts.Timeouts.Transaction)
		defer cancel()
	}

	tx, err := r.beginner.BeginTx(ctx, runOpts.TxOptions)
	if err != nil {
		return fmt.Errorf("%s: begin tx: %w", r.compiled.prefix, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()

	if err := r.setupTx(ctx, tx, gucs, readOnly); err != nil {
		return err
	}

	core, sess := r.newBoundSession(tx, scope, unscoped, readOnly)
	txCtx := r.callbackContext(ctx, core.mu)
	defer core.close()

	var raw Raw
	if wantRaw {
		rawCore := &RawSession[S]{sess: core}
		raw = r.wrapRaw(rawCore, sess)
		rawCore.owner = raw
		rawCore.proof = r.opts.SessionKey.Sign(raw)
	}

	callbackErr := invoke(txCtx, sess, raw)
	core.close()
	if err := errors.Join(callbackErr, core.mu.operationError()); err != nil {
		return err
	}

	if runOpts.BeforeCommit != nil {
		stepCore, stepSess := r.newBoundSession(tx, scope, unscoped, readOnly)
		defer stepCore.close()
		stepCtx := r.callbackContext(txCtx, stepCore.mu)
		stepErr := runOpts.BeforeCommit(stepCtx, stepSess)
		stepCore.close()
		if err := errors.Join(stepErr, stepCore.mu.operationError()); err != nil {
			return err
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%s: %w: %w", r.compiled.prefix, tabula.ErrCommit, err)
	}
	committed = true
	return nil
}

// Shared exposes scoped and unscoped session handles sharing one transaction.
type Shared[S any, Sess tabula.Session[S]] struct {
	state sharedStateContract[S, Sess]
}

type sharedStateContract[S any, Sess tabula.Session[S]] interface {
	mint(scope S, unscoped bool) Sess
	isUnscoped(scope S) bool
}

type sharedState[S, O any, Sess tabula.Session[S], Raw any] struct {
	mu       statementLock
	tx       Tx
	runner   *Runner[S, O, Sess, Raw]
	readOnly bool
}

func (st *sharedState[S, O, Sess, Raw]) closeAll() { st.mu.close() }

func (st *sharedState[S, O, Sess, Raw]) isUnscoped(scope S) bool {
	return st.runner.compiled.policy.IsUnscoped != nil && st.runner.compiled.policy.IsUnscoped(scope)
}

func (st *sharedState[S, O, Sess, Raw]) applyFor(ctx context.Context, tx Tx, scope S, unscoped bool) error {
	pairs, err := st.runner.compiled.collectVars(ctx, scope, unscoped, true)
	if err != nil {
		return err
	}
	if opts := st.runner.opts; opts.UnscopedReadRole != "" {
		role := opts.Role
		if unscoped {
			role = opts.UnscopedReadRole
		}
		if err := SetLocalRole(ctx, st.runner.compiled.prefix, tx, role); err != nil {
			return err
		}
	}
	return execSetConfigBatch(ctx, tx, pairs)
}

func (st *sharedState[S, O, Sess, Raw]) mint(scope S, unscoped bool) Sess {
	readRole := unscoped && st.runner.opts.UnscopedReadRole != ""
	var denied error
	obs := st.runner.obs
	if readRole {
		obs = st.runner.readObs
	} else {
		denied = st.runner.checkMode(st.readOnly, unscoped)
	}
	core := &Session[S]{
		hooks:        st.runner.hooks,
		mu:           &st.mu,
		tx:           st.tx,
		scope:        scope,
		unscoped:     unscoped,
		readOnly:     st.readOnly || readRole,
		readRole:     readRole,
		denied:       denied,
		key:          st.runner.opts.SessionKey,
		obs:          obs,
		scopeLog:     st.runner.compiled.policy.ScopeLog,
		statements:   st.runner.compiled.statements,
		builtInGuard: st.runner.compiled.builtInGuard,
		userGuard:    st.runner.compiled.userGuard,
		guardCache:   st.runner.compiled.guardCache,
		guard:        st.runner.compiled.guard,
		authority:    st.runner.opts.SQLAuthority,
		shared:       st,
		wrapChild:    st.runner.wrapAsSession,
	}
	return st.runner.wrapSess(core)
}

// Unscoped returns an unscoped session handle sharing this transaction.
func (s *Shared[S, Sess]) Unscoped() Sess {
	var zero S
	return s.state.mint(zero, true)
}

// Scoped returns a scoped session handle sharing this transaction.
func (s *Shared[S, Sess]) Scoped(scope S) Sess {
	return s.state.mint(scope, s.state.isUnscoped(scope))
}

// WithinShared opens one transaction that can switch between scoped and
// unscoped handles via Shared.Scoped and Shared.Unscoped.
func (r *Runner[S, O, Sess, Raw]) WithinShared(ctx context.Context, fn func(context.Context, *Shared[S, Sess]) error) error {
	var opts O
	if r.opts.ReadOnly {
		opts = r.beginner.ReadOnlyOptions()
	}
	return r.WithinSharedWith(ctx, opts, fn)
}

// WithinSharedWith is WithinShared with explicit driver TxOptions O.
func (r *Runner[S, O, Sess, Raw]) WithinSharedWith(ctx context.Context, opts O, fn func(context.Context, *Shared[S, Sess]) error) error {
	if fn == nil {
		return errors.New(r.compiled.prefix + ": callback is required")
	}
	if tabula.InTransaction(ctx) {
		return tabula.ErrNested
	}
	readOnly := r.beginner.IsReadOnly(opts)
	if r.opts.ReadOnly && !readOnly {
		return tabula.ErrReadOnly
	}
	var cancel context.CancelFunc
	if r.opts.Timeouts.Transaction > 0 {
		ctx, cancel = context.WithTimeout(ctx, r.opts.Timeouts.Transaction)
		defer cancel()
	}
	tx, err := r.beginner.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("%s: begin tx: %w", r.compiled.prefix, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()
	if err := r.setupTx(ctx, tx, timeoutPairs(r.opts.Timeouts), readOnly); err != nil {
		return err
	}
	state := &sharedState[S, O, Sess, Raw]{
		tx:       tx,
		runner:   r,
		readOnly: readOnly,
	}
	defer state.closeAll()
	txCtx := r.callbackContext(ctx, &state.mu)
	callbackErr := fn(txCtx, &Shared[S, Sess]{state: state})
	state.closeAll()
	if err := errors.Join(callbackErr, state.mu.operationError()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.opts.UnscopedReadRole != "" {
		if err := SetLocalRole(ctx, r.compiled.prefix, tx, r.opts.Role); err != nil {
			return fmt.Errorf("%s: restore role before commit: %w", r.compiled.prefix, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%s: %w: %w", r.compiled.prefix, tabula.ErrCommit, err)
	}
	committed = true
	return nil
}

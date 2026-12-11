package tabula

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"strings"

	"github.com/0xJean/tabula/internal/pgstmt"
	"github.com/0xJean/tabula/internal/planrt"
)

const stopIteration staticError = "tabula: iteration stopped"

type sqlCallbackError struct{ err error }

func (e sqlCallbackError) Error() string { return e.err.Error() }
func (e sqlCallbackError) Unwrap() error { return e.err }

func (r *Registry[S]) validateAuth(sess Session[S], shape *planrt.CompiledShape, method CallMethod, requiresScope bool) error {
	if r == nil {
		return ErrStatementAuthority
	}
	if err := r.checkSession(sess); err != nil {
		return err
	}
	if shape == nil || shape.Authority == nil || shape.Authority != r.statementIssuer || !eligibleOwner(sess) {
		return ErrStatementAuthority
	}
	if !shape.PermitsMethod(uint8(method)) {
		return ErrStatementAuthority
	}
	if shape.UnscopedOnly && !sess.Unscoped() {
		return ErrStatementAuthority
	}
	effects := ShapeEffects(shape.Effects)
	if effects&(EffectWrite|EffectRowLock) != 0 {
		if ro, ok := sess.(interface{ ReadOnly() bool }); ok && ro.ReadOnly() {
			return ErrReadOnly
		}
	}
	if effects&EffectWrite != 0 && r.deny&DenyUnscopedWrites != 0 && sess.Unscoped() {
		return ErrCapabilityDenied
	}
	if requiresScope && sess.Unscoped() {
		return ErrStatementAuthority
	}
	return nil
}

func (r *Registry[S]) authorizeCall(
	sess Session[S], shape *planrt.CompiledShape, method CallMethod,
	args []any, secret []bool, quiet, allSecret, requiresScope bool,
) (AuthorizedStatement, error) {
	if err := r.validateAuth(sess, shape, method, requiresScope); err != nil {
		return AuthorizedStatement{}, err
	}
	return AuthorizedStatement{
		method:        method,
		shape:         shape,
		owner:         sess,
		args:          args,
		secret:        secret,
		quiet:         quiet,
		allSecret:     allSecret,
		verifiedOwner: true,
	}, nil
}

type sessionBinding[S any] struct {
	reg             *Registry[S]
	s               Session[S]
	driver          AuthorizedSession
	logger          *slog.Logger
	directReadOnly  bool
	sessionObserved ObserveMask
	bindErr         error
}

func bindSession[S any](reg *Registry[S], s Session[S], requireAuthorized, hasEntry bool) sessionBinding[S] {
	if reg == nil {
		return sessionBinding[S]{bindErr: ErrStatementAuthority}
	}
	if err := reg.checkSession(s); err != nil {
		return sessionBinding[S]{reg: reg, bindErr: err}
	}
	var driver AuthorizedSession
	if requireAuthorized || reg.SQLAuthority().DeniesLegacySQL() {
		if !requireAuthorized && !hasEntry {
			return sessionBinding[S]{reg: reg, bindErr: ErrStatementAuthority}
		}
		auth, ok := s.(AuthorizedSession)
		if !ok || !eligibleOwner(s) {
			return sessionBinding[S]{reg: reg, bindErr: ErrStatementAuthority}
		}
		driver = auth
	}
	ro, hasRO := s.(interface{ ReadOnly() bool })
	var observed ObserveMask
	if obs, ok := s.(interface{ TabulaObserved() ObserveMask }); ok {
		observed = obs.TabulaObserved()
	}
	return sessionBinding[S]{
		reg:             reg,
		s:               s,
		driver:          driver,
		directReadOnly:  hasRO && ro.ReadOnly(),
		sessionObserved: observed,
	}
}

func (b *sessionBinding[S]) authorize(
	shape *planrt.CompiledShape, method CallMethod,
	values []any, secret []bool, meta stmtMeta, requiresScope bool,
) (AuthorizedStatement, error) {
	if b.bindErr != nil {
		return AuthorizedStatement{}, b.bindErr
	}
	if b.driver == nil {
		return AuthorizedStatement{}, ErrStatementAuthority
	}
	return b.reg.authorizeCall(b.s, shape, method, values, secret, meta.quiet, meta.secret, requiresScope)
}

func (b *sessionBinding[S]) start(ctx context.Context, table, action string, meta stmtMeta, secret []bool) (context.Context, opSpan[S]) {
	return b.reg.startOp(ctx, b.logger, b.s.Scope(), table, action, meta, secret, b.sessionObserved)
}

func (b *sessionBinding[S]) fail(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	return b.reg.classifyErr(ctx, err)
}

func (b *sessionBinding[S]) runAuth(
	ctx context.Context, table, action string, meta stmtMeta, call AuthorizedStatement,
	execute func(context.Context) (int64, error),
) (int64, error) {
	m := meta
	m.key = call.shape.ObservationKey
	ctx, span := b.start(ctx, table, action, m, call.secret)
	n, raw := execute(ctx)
	if cbErr, ok := errors.AsType[sqlCallbackError](raw); ok {
		span.finish(ctx, call.shape.SQL, n, cbErr.err, call.args, call.secret, m.secret, m.quiet)
		return n, cbErr.err
	}
	span.finish(ctx, call.shape.SQL, n, raw, call.args, call.secret, m.secret, m.quiet)
	if raw == nil {
		return n, nil
	}
	if errors.Is(raw, ErrNotFound) || errors.Is(raw, ErrMultipleRows) || errors.Is(raw, b.reg.rowCountErr()) {
		return n, raw
	}
	return n, b.fail(ctx, raw)
}

func fillRowAddrs[Row, S any](d *descriptor[Row, S], dst []any, row *Row) []any {
	for i, c := range d.cols {
		dst[i] = c.target(row)
	}
	return dst
}

func scanRow[Row, S any](d *descriptor[Row, S], scan func(...any) error, dst []any, row *Row) error {
	return scan(fillRowAddrs(d, dst, row)...)
}

func failedIter[T any](err error) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		yield(zero, err)
	}
}

func execSQLOne[Row, S any](ctx context.Context, b *sessionBinding[S], d *descriptor[Row, S], table string, meta stmtMeta, call AuthorizedStatement, allowEmpty bool) (Row, bool, error) {
	var row Row
	var found bool
	action := "one"
	if allowEmpty {
		action = "maybe_one"
	}
	_, err := b.runAuth(ctx, table, action, meta, call, func(ctx context.Context) (int64, error) {
		var seen int64
		dst := make([]any, len(d.cols))
		err := b.driver.EachAuthorized(ctx, call, func(scan func(...any) error) error {
			seen++
			if seen == 1 {
				return scanRow(d, scan, dst, &row)
			}
			return ErrMultipleRows
		})
		switch {
		case err != nil:
			return seen, err
		case seen > 1:
			return seen, ErrMultipleRows
		case seen == 0:
			if allowEmpty {
				return 0, nil
			}
			return 0, ErrNotFound
		default:
			found = true
			return 1, nil
		}
	})
	if err != nil || !found {
		var zero Row
		return zero, false, err
	}
	return row, true, nil
}

func execSQLFirst[Row, S any](ctx context.Context, b *sessionBinding[S], d *descriptor[Row, S], table string, meta stmtMeta, call AuthorizedStatement) (Row, bool, error) {
	var row Row
	var found bool
	_, err := b.runAuth(ctx, table, "first", meta, call, func(ctx context.Context) (int64, error) {
		dst := make([]any, len(d.cols))
		err := b.driver.EachAuthorized(ctx, call, func(scan func(...any) error) error {
			if err := scanRow(d, scan, dst, &row); err != nil {
				return err
			}
			found = true
			return stopIteration
		})
		if errors.Is(err, stopIteration) {
			return 1, nil
		}
		if err != nil {
			return 0, err
		}
		if found {
			return 1, nil
		}
		return 0, nil
	})
	if err != nil || !found {
		var zero Row
		return zero, false, err
	}
	return row, true, nil
}

func execSQLAll[Row, S any](ctx context.Context, b *sessionBinding[S], d *descriptor[Row, S], table, action string, meta stmtMeta, call AuthorizedStatement) ([]Row, error) {
	var rows []Row
	var zero Row
	_, err := b.runAuth(ctx, table, action, meta, call, func(ctx context.Context) (int64, error) {
		dst := make([]any, len(d.cols))
		err := b.driver.EachAuthorized(ctx, call, func(scan func(...any) error) error {
			rows = append(rows, zero)
			if err := scanRow(d, scan, dst, &rows[len(rows)-1]); err != nil {
				rows = rows[:len(rows)-1]
				return err
			}
			return nil
		})
		return int64(len(rows)), err
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func execSQLEach[Row, S any](ctx context.Context, b *sessionBinding[S], d *descriptor[Row, S], table, action string, meta stmtMeta, call AuthorizedStatement, fn func(Row) error) error {
	if fn == nil {
		return errors.New("tabula: Each callback is required")
	}
	_, err := b.runAuth(ctx, table, action, meta, call, func(ctx context.Context) (int64, error) {
		var count int64
		dst := make([]any, len(d.cols))
		var row, zero Row
		err := b.driver.EachAuthorized(ctx, call, func(scan func(...any) error) error {
			row = zero
			if err := scanRow(d, scan, dst, &row); err != nil {
				return err
			}
			count++
			if err := fn(row); err != nil {
				return sqlCallbackError{err: err}
			}
			return nil
		})
		return count, err
	})
	return err
}

func execSQLIter[Row, S any](ctx context.Context, b *sessionBinding[S], d *descriptor[Row, S], table, action string, meta stmtMeta, call AuthorizedStatement) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		var zero Row
		var stopped bool
		_, err := b.runAuth(ctx, table, action, meta, call, func(ctx context.Context) (int64, error) {
			var count int64
			dst := make([]any, len(d.cols))
			var row Row
			err := b.driver.EachAuthorized(ctx, call, func(scan func(...any) error) error {
				row = zero
				if err := scanRow(d, scan, dst, &row); err != nil {
					return err
				}
				count++
				if !yield(row, nil) {
					stopped = true
					return stopIteration
				}
				return nil
			})
			if errors.Is(err, stopIteration) {
				err = nil
			}
			return count, err
		})
		if err != nil && !stopped {
			yield(zero, err)
		}
	}
}

type statementExecutor interface {
	Exec(context.Context, string, ...any) (int64, error)
	Scan(context.Context, string, []any, ...any) error
	Each(context.Context, string, []any, func(func(...any) error) error) error
	Returning(context.Context, string, []any, ...any) error
}

func (b *sessionBinding[S]) checkFixed(meta stmtMeta) error {
	if b.bindErr != nil {
		return b.bindErr
	}
	if meta.fixed == nil && b.driver != nil {
		return ErrLegacySQL
	}
	return nil
}

func (b *sessionBinding[S]) rejectDynamic() error {
	if b.bindErr != nil {
		return b.bindErr
	}
	if b.driver != nil {
		return ErrLegacySQL
	}
	return nil
}

func (b *sessionBinding[S]) tableExecutor(meta stmtMeta, secret []bool) statementExecutor {
	if b.driver == nil {
		return b.s
	}
	return fixedExecutor{b.s, b.driver, meta, secret}
}

type fixedExecutor struct {
	owner  any
	driver AuthorizedSession
	meta   stmtMeta
	secret []bool
}

func (e fixedExecutor) call(method CallMethod, query string, args []any) (AuthorizedStatement, error) {
	shape := e.meta.fixed
	if shape == nil {
		return AuthorizedStatement{}, ErrLegacySQL
	}
	if shape.SQL != query || shape.FixedMethod != uint8(method) {
		return AuthorizedStatement{}, ErrStatementAuthority
	}
	return AuthorizedStatement{method: method, shape: shape, owner: e.owner, args: args, secret: e.secret, quiet: e.meta.quiet, allSecret: e.meta.secret, verifiedOwner: true}, nil
}

func (e fixedExecutor) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	call, err := e.call(CallExec, query, args)
	if err != nil {
		return 0, err
	}
	return e.driver.ExecAuthorized(ctx, call)
}

func (e fixedExecutor) Scan(ctx context.Context, query string, args []any, dest ...any) error {
	call, err := e.call(CallScan, query, args)
	if err != nil {
		return err
	}
	return e.driver.ScanAuthorized(ctx, call, dest...)
}

func (e fixedExecutor) Each(ctx context.Context, query string, args []any, visit func(func(...any) error) error) error {
	call, err := e.call(CallEach, query, args)
	if err != nil {
		return err
	}
	return e.driver.EachAuthorized(ctx, call, visit)
}

func (e fixedExecutor) Returning(ctx context.Context, query string, args []any, dest ...any) error {
	call, err := e.call(CallReturning, query, args)
	if err != nil {
		return err
	}
	return e.driver.ScanAuthorized(ctx, call, dest...)
}

func (r *Rows[T, K, S]) addrs(row *T) []any {
	return fillRowAddrs(&r.t.descriptor, make([]any, len(r.t.cols)), row)
}

func (r *Rows[T, K, S]) one(ctx context.Context, action string, meta stmtMeta, query string, args []any) (*T, error) {
	if err := r.checkFixed(meta); err != nil {
		return nil, err
	}
	ctx, span := r.start(ctx, r.t.name, action, meta, nil)
	if r.sessionObserved != 0 {
		if sm, ok := StatementMetaFrom(ctx); ok {
			sm.NoRowsOK = true
			ctx = WithStatementMeta(ctx, sm)
		}
	}
	var row T
	err := r.tableExecutor(meta, nil).Scan(ctx, query, args, r.addrs(&row)...)
	if errors.Is(err, sql.ErrNoRows) {
		span.finish(ctx, query, 0, nil, args, nil, meta.secret, meta.quiet)
		return nil, nil
	}
	if err != nil {
		span.finish(ctx, query, 0, err, args, nil, meta.secret, meta.quiet)
		return nil, r.fail(ctx, err)
	}
	span.finish(ctx, query, 1, nil, args, nil, meta.secret, meta.quiet)
	return &row, nil
}

func (r *Rows[T, K, S]) scan(ctx context.Context, action string, meta stmtMeta, query string, args []any, dest ...any) error {
	if err := r.checkFixed(meta); err != nil {
		return err
	}
	ctx, span := r.start(ctx, r.t.name, action, meta, nil)
	err := r.tableExecutor(meta, nil).Scan(ctx, query, args, dest...)
	span.finish(ctx, query, -1, err, args, nil, meta.secret, meta.quiet)
	return r.fail(ctx, err)
}

func (r *Rows[T, K, S]) selectOp(ctx context.Context, action string, meta stmtMeta, query string, args []any) ([]T, error) {
	if err := r.checkFixed(meta); err != nil {
		return nil, err
	}
	opCtx, span := r.start(ctx, r.t.name, action, meta, nil)
	var rows []T
	var zero T
	dst := make([]any, len(r.t.cols))
	err := r.tableExecutor(meta, nil).Each(opCtx, query, args, func(scan func(...any) error) error {
		rows = append(rows, zero)
		if err := scanRow(&r.t.descriptor, scan, dst, &rows[len(rows)-1]); err != nil {
			rows = rows[:len(rows)-1]
			return err
		}
		return nil
	})
	span.finish(opCtx, query, int64(len(rows)), err, args, nil, meta.secret, meta.quiet)
	if err != nil {
		return nil, r.fail(opCtx, err)
	}
	return rows, nil
}

func (r *Rows[T, K, S]) stream(ctx context.Context, action string, meta stmtMeta, query string, args []any) iter.Seq2[T, error] {
	if err := r.checkFixed(meta); err != nil {
		return failedIter[T](err)
	}
	return func(yield func(T, error) bool) {
		opCtx, span := r.start(ctx, r.t.name, action, meta, nil)
		var count int64
		dst := make([]any, len(r.t.cols))
		stopped := false
		var row, zero T
		err := r.tableExecutor(meta, nil).Each(opCtx, query, args, func(scan func(...any) error) error {
			row = zero
			if err := scanRow(&r.t.descriptor, scan, dst, &row); err != nil {
				return err
			}
			count++
			if !yield(row, nil) {
				stopped = true
				return stopIteration
			}
			return nil
		})
		if errors.Is(err, stopIteration) {
			err = nil
		}
		span.finish(opCtx, query, count, err, args, nil, meta.secret, meta.quiet)
		if err != nil && !stopped {
			yield(zero, r.fail(opCtx, err))
		}
	}
}

func (r *Rows[T, K, S]) execWrite(ctx context.Context, action string, meta stmtMeta, query string, args []any, secret []bool, minRows, maxRows int64, mismatch error) (int64, error) {
	if err := r.checkFixed(meta); err != nil {
		return 0, err
	}
	ctx, span := r.start(ctx, r.t.name, action, meta, secret)
	n, raw := r.tableExecutor(meta, secret).Exec(ctx, query, args...)
	err := r.fail(ctx, raw)
	if raw == nil && (n < minRows || maxRows >= 0 && n > maxRows) {
		err = mismatch
	}
	span.finish(ctx, query, n, logErr(raw, err), args, secret, meta.secret, meta.quiet)
	return n, err
}

func (r *Rows[T, K, S]) returning(ctx context.Context, action string, meta stmtMeta, query string, args []any, secret []bool, missing error, dest ...any) (bool, error) {
	if err := r.checkFixed(meta); err != nil {
		return false, err
	}
	ctx, span := r.start(ctx, r.t.name, action, meta, secret)
	raw := r.tableExecutor(meta, secret).Returning(ctx, query, args, dest...)
	n := int64(1)
	observed := raw
	var err error
	if raw != nil {
		n = 0
		if errors.Is(raw, sql.ErrNoRows) && !errors.Is(missing, sql.ErrNoRows) {
			observed, err = missing, missing
		} else {
			err = r.fail(ctx, raw)
		}
	}
	span.finish(ctx, query, n, observed, args, secret, meta.secret, meta.quiet)
	return n == 1, err
}

func (d *descriptor[T, S]) fixedShape(key, query string, method CallMethod, effects ShapeEffects) *planrt.CompiledShape {
	return &planrt.CompiledShape{
		Authority: d.reg.statementIssuer, Key: key, SQL: query,
		TableName: d.name, Action: key, ObservationKey: d.name + "." + key,
		FixedMethod: uint8(method), Effects: uint8(effects),
	}
}

func (t *Table[T, K, S]) registerFixedStatements(stmts map[string]string) {
	if !t.reg.SQLAuthority().DeniesLegacySQL() {
		return
	}
	t.fixed = make(map[string]*planrt.CompiledShape, len(stmts))
	for key, query := range stmts {
		method, effects := CallScan, EffectRead
		op := strings.TrimPrefix(key, "unscoped_")
		switch op {
		case "insert":
			method, effects = CallExec, EffectWrite
			if t.serial && t.mode.allows(selectOp) {
				method = CallReturning
			}
		case "insert_returning", "update_returning":
			method, effects = CallReturning, EffectWrite
		case "update", "delete":
			method, effects = CallExec, EffectWrite
		case "list", "get_many":
			method = CallEach
		case "lock":
			effects |= EffectRowLock
		case "lock_many":
			method, effects = CallEach, EffectRead|EffectRowLock
		}
		t.fixed[key] = t.fixedShape(key, query, method, effects)
	}
}

func (r *Rows[T, K, S]) fixedMeta(key string, scopedVariant bool) stmtMeta {
	if r.driver == nil {
		if m, ok := r.t.stmt.metaByKey[key]; ok {
			return m
		}
		return stmtMeta{key: r.t.name + "." + key}
	}
	var meta stmtMeta
	if scopedVariant && r.t.scope >= 0 {
		if r.s.Unscoped() {
			key = "unscoped_" + key
		} else {
			meta.secret = r.t.cols[r.t.scope].secret
		}
	}
	switch strings.TrimPrefix(key, "unscoped_") {
	case "get", "lock", "get_many", "lock_many", "delete":
		for _, i := range r.t.keys {
			meta.secret = meta.secret || r.t.cols[i].secret
		}
	}
	shape := r.t.fixed[key]
	if shape != nil {
		meta.key = shape.ObservationKey
	} else {
		meta.key = r.t.name + "." + key
	}
	meta.fixed = shape
	return meta
}

func (d *descriptor[T, S]) validateIdentifiers() (map[string]bool, error) {
	_, sqlTable, err := planrt.ParseRelationName(d.name)
	if err != nil {
		return nil, fmt.Errorf("%w: expected a table identifier", ErrLegacySQL)
	}
	d.name = sqlTable
	columns := make(map[string]bool, len(d.cols))
	byName := make(map[string]int, len(d.cols)*2)
	for i := range d.cols {
		phys, sqlCol, err := planrt.ParseColumnName(d.cols[i].name)
		if err != nil {
			return nil, fmt.Errorf("%w: expected a column identifier", ErrLegacySQL)
		}
		if columns[phys] {
			return nil, fmt.Errorf("%w: duplicate physical column %s", ErrLegacySQL, phys)
		}
		columns[phys] = true
		d.cols[i].name = sqlCol
		d.cols[i].physName = phys
		byName[sqlCol] = i
		if phys != sqlCol {
			byName[phys] = i
		}
	}
	d.byName = byName
	return columns, nil
}

func (t *Table[T, K, S]) checkFixedIdentifiers() error {
	columns, err := t.validateIdentifiers()
	if err != nil {
		return err
	}
	if t.order == "" {
		return nil
	}
	if err := validateOrderClause(t.order, columns); err != nil {
		return fmt.Errorf("%w: %s", ErrLegacySQL, err.Error())
	}
	return nil
}

func validateOrderClause(order string, columns map[string]bool) error {
	terms, err := pgstmt.ScanFragment(order)
	if err != nil || len(terms) == 0 {
		return errors.New("invalid order clause")
	}
	for len(terms) > 0 {
		if !columns[planrt.CatalogIdentifier(terms[0])] {
			return errors.New("order clause needs a declared column")
		}
		terms = terms[1:]
		if len(terms) > 0 && terms[0].Kind == pgstmt.Word && (terms[0].Text == "asc" || terms[0].Text == "desc") {
			terms = terms[1:]
		}
		if len(terms) >= 2 && terms[0].Kind == pgstmt.Word && terms[0].Text == "nulls" && terms[1].Kind == pgstmt.Word && (terms[1].Text == "first" || terms[1].Text == "last") {
			terms = terms[2:]
		}
		if len(terms) == 0 {
			return nil
		}
		if len(terms) < 2 || terms[0].Text != "," {
			return errors.New("invalid order clause")
		}
		terms = terms[1:]
	}
	return nil
}

func fixedRelationName(t []pgstmt.Span) bool {
	switch len(t) {
	case 1:
		return planrt.Ident(planrt.CatalogIdentifier(t[0]))
	case 3:
		return t[1].Text == "." && planrt.Ident(planrt.CatalogIdentifier(t[0])) && planrt.Ident(planrt.CatalogIdentifier(t[2]))
	default:
		return false
	}
}

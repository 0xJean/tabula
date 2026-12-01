package tabula

import (
	"context"
	"database/sql/driver"
	"iter"
	"log/slog"
	"strconv"
	"strings"
	"sync"
)

// Rows is a Table bound to one Session. Bind it once per transaction: it
// remembers the once columns of rows it locked, and Save / SaveReturning
// refuse a locked row whose once columns changed.
type Rows[T, K, S any] struct {
	sessionBinding[S]
	t     *Table[T, K, S]
	locks *lockedRows
}

type lockedRows struct {
	mu     sync.Mutex
	locked map[any][]driver.Value
}

// WithLogger returns a Rows handle sharing the same Table and Session with a
// per-binding logger override.
func (r *Rows[T, K, S]) WithLogger(logger *slog.Logger) *Rows[T, K, S] {
	clone := *r
	clone.logger = logger
	return &clone
}

func (r *Rows[T, K, S]) name(i int) string { return r.t.cols[i].name }

func (r *Rows[T, K, S]) scopeArgs() ([]any, bool) {
	if r.t.scope >= 0 && !r.s.Unscoped() {
		return []any{r.t.reg.scopeValue(r.s.Scope())}, true
	}
	return nil, false
}

func (r *Rows[T, K, S]) keyArgsInto(buf []any, key K) (args []any, scoped bool) {
	args = buf
	for _, bind := range r.t.keyBinders {
		args = append(args, bind(&key))
	}
	scoped = r.t.scope >= 0 && !r.s.Unscoped()
	if scoped {
		args = append(args, r.t.reg.scopeValue(r.s.Scope()))
	}
	return args, scoped
}

func (r *Rows[T, K, S]) keyArgs(key K) (args []any, scoped bool) {
	return r.keyArgsInto(make([]any, 0, len(r.t.keys)+1), key)
}

func (r *Rows[T, K, S]) byKeyInto(buf []any, key K, lock bool) (string, []any) {
	args, scoped := r.keyArgsInto(buf, key)
	if scoped {
		if lock {
			return r.t.stmt.lock, args
		}
		return r.t.stmt.get, args
	}
	if lock {
		return r.t.stmt.unscopedLock, args
	}
	return r.t.stmt.unscopedGet, args
}

// Get reads the undeleted row key without a lock; nil when missing.
func (r *Rows[T, K, S]) Get(ctx context.Context, key K) (*T, error) {
	if err := r.checkOperation(selectOp); err != nil {
		return nil, err
	}
	query, args := r.byKeyInto(make([]any, 0, len(r.t.keys)+1), key, false)
	meta := r.t.stmt.metaGet
	if r.driver != nil {
		meta = r.fixedMeta("get", true)
	}
	return r.one(ctx, "get", meta, query, args)
}

// Lock reads the undeleted row key FOR UPDATE; nil when missing.
func (r *Rows[T, K, S]) Lock(ctx context.Context, key K) (*T, error) {
	if err := r.checkOperation(selectOp); err != nil {
		return nil, err
	}
	if r.readOnly() {
		return nil, ErrReadOnly
	}
	query, args := r.byKeyInto(make([]any, 0, len(r.t.keys)+1), key, true)
	meta := r.t.stmt.metaLock
	if r.driver != nil {
		meta = r.fixedMeta("lock", true)
	}
	row, err := r.one(ctx, "lock", meta, query, args)
	if row != nil {
		r.remember(*row)
	}
	return row, err
}

// GetMany reads all undeleted rows whose key is in keys within the session
// scope. An empty keys slice returns nil, nil without issuing SQL.
func (r *Rows[T, K, S]) GetMany(ctx context.Context, keys []K) ([]T, error) {
	if err := r.checkOperation(selectOp); err != nil {
		return nil, err
	}
	if len(r.t.keys) > 1 {
		if err := r.rejectDynamic(); err != nil {
			return nil, err
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	query, args, meta, err := r.buildManyQuery(keys, false)
	if err != nil {
		return nil, r.fail(ctx, err)
	}
	return r.selectOp(ctx, "get_many", meta, query, args)
}

// LockMany reads and locks (FOR UPDATE) all undeleted rows whose key is in
// keys in deterministic ascending key order to avoid deadlocks across
// concurrent transactions. Once columns of every locked row are remembered.
func (r *Rows[T, K, S]) LockMany(ctx context.Context, keys []K) ([]T, error) {
	if err := r.checkOperation(selectOp); err != nil {
		return nil, err
	}
	if len(r.t.keys) > 1 {
		if err := r.rejectDynamic(); err != nil {
			return nil, err
		}
	}
	if r.readOnly() {
		return nil, ErrReadOnly
	}
	if len(keys) == 0 {
		return nil, nil
	}
	query, args, meta, err := r.buildManyQuery(keys, true)
	if err != nil {
		return nil, r.fail(ctx, err)
	}
	rows, err := r.selectOp(ctx, "lock_many", meta, query, args)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		r.remember(row)
	}
	return rows, nil
}

func (r *Rows[T, K, S]) buildManyQuery(keys []K, lock bool) (string, []any, stmtMeta, error) {
	scoped := r.t.scope >= 0 && !r.s.Unscoped()
	if len(r.t.keys) == 1 {
		arg, err := r.bindSingleKeys(keys)
		if err != nil {
			return "", nil, stmtMeta{}, err
		}
		args := []any{arg}
		if scoped {
			args = append(args, r.t.reg.scopeValue(r.s.Scope()))
		}
		if lock {
			q := r.t.stmt.unscopedLockMany
			if scoped {
				q = r.t.stmt.lockMany
			}
			return q, args, r.fixedMeta("lock_many", true), nil
		}
		q := r.t.stmt.unscopedGetMany
		if scoped {
			q = r.t.stmt.getMany
		}
		return q, args, r.fixedMeta("get_many", true), nil
	}

	var args []any
	var conds []string
	if scoped {
		args = append(args, r.t.reg.scopeValue(r.s.Scope()))
		conds = append(conds, r.name(r.t.scope)+" = $1")
	}
	if r.t.deleted >= 0 {
		conds = append(conds, r.t.del.aliveSQL)
	}
	cols := make([]string, len(r.t.keys))
	for i, keyIdx := range r.t.keys {
		cols[i] = r.name(keyIdx)
	}
	var b strings.Builder
	b.WriteByte('(')
	b.WriteString(strings.Join(cols, ", "))
	b.WriteString(") IN (")
	for i := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('(')
		k := keys[i]
		for j, bind := range r.t.keyBinders {
			if j > 0 {
				b.WriteString(", ")
			}
			args = append(args, bind(&k))
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(len(args)))
		}
		b.WriteByte(')')
	}
	b.WriteByte(')')
	conds = append(conds, b.String())

	query := "SELECT " + r.t.stmt.columns + " FROM " + r.t.name + " WHERE " + strings.Join(conds, " AND ")
	if lock {
		orderCols := make([]string, len(r.t.keys))
		for i, keyIdx := range r.t.keys {
			orderCols[i] = r.name(keyIdx) + " ASC"
		}
		return query + " ORDER BY " + strings.Join(orderCols, ", ") + " FOR UPDATE", args, stmtMeta{key: r.t.name + ".lock_many"}, nil
	}
	if r.t.order != "" {
		query += " ORDER BY " + r.t.order
	}
	return query, args, stmtMeta{key: r.t.name + ".get_many"}, nil
}

func (r *Rows[T, K, S]) bindSingleKeys(keys []K) (any, error) {
	bind := r.t.keyBinders[0]
	vals := make([]driver.Value, len(keys))
	for i := range keys {
		k := keys[i]
		bound := bind(&k)
		if valuer, ok := bound.(driver.Valuer); ok {
			v, err := valuer.Value()
			if err != nil {
				return nil, err
			}
			vals[i] = v
			continue
		}
		v, err := driver.DefaultParameterConverter.ConvertValue(bound)
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}
	switch vals[0].(type) {
	case string:
		out := make([]string, len(vals))
		for i, v := range vals {
			s, ok := v.(string)
			if !ok {
				return r.t.reg.arrayArg(keys), nil
			}
			out[i] = s
		}
		return r.t.reg.arrayArg(out), nil
	case int64:
		out := make([]int64, len(vals))
		for i, v := range vals {
			n, ok := v.(int64)
			if !ok {
				return r.t.reg.arrayArg(keys), nil
			}
			out[i] = n
		}
		return r.t.reg.arrayArg(out), nil
	default:
		return r.t.reg.arrayArg(keys), nil
	}
}

// All reads all undeleted rows in the session's row scope in default Order.
func (r *Rows[T, K, S]) All(ctx context.Context) ([]T, error) {
	if err := r.checkOperation(selectOp); err != nil {
		return nil, err
	}
	args, scoped := r.scopeArgs()
	query := r.t.stmt.unscopedList
	if scoped {
		query = r.t.stmt.list
	}
	return r.selectOp(ctx, "list", r.fixedMeta("list", true), query, args)
}

// Iter streams all undeleted rows in the session's row scope in default Order.
// Breaking the range closes the cursor cleanly.
func (r *Rows[T, K, S]) Iter(ctx context.Context) iter.Seq2[T, error] {
	if err := r.checkOperation(selectOp); err != nil {
		return failedIter[T](err)
	}
	args, scoped := r.scopeArgs()
	query := r.t.stmt.unscopedList
	if scoped {
		query = r.t.stmt.list
	}
	return r.stream(ctx, "iter", r.fixedMeta("list", true), query, args)
}

// Count returns the exact number of undeleted rows in the session's row scope.
func (r *Rows[T, K, S]) Count(ctx context.Context) (int64, error) {
	if err := r.checkOperation(selectOp); err != nil {
		return 0, err
	}
	args, scoped := r.scopeArgs()
	query := r.t.stmt.unscopedCount
	if scoped {
		query = r.t.stmt.count
	}
	var total int64
	if err := r.scan(ctx, "count", r.fixedMeta("count", true), query, args, &total); err != nil {
		return 0, err
	}
	return total, nil
}

// CountEstimate returns PostgreSQL's pg_class.reltuples row-count estimate for
// the whole physical table without scanning rows.
func (r *Rows[T, K, S]) CountEstimate(ctx context.Context) (int64, error) {
	if err := r.checkOperation(selectOp); err != nil {
		return 0, err
	}
	var total int64
	if err := r.scan(ctx, "count_estimate", r.fixedMeta("count_estimate", false), r.t.stmt.countEst, []any{r.t.name}, &total); err != nil {
		return 0, err
	}
	return total, nil
}

// Exists reports whether any undeleted row exists in the session's row scope.
func (r *Rows[T, K, S]) Exists(ctx context.Context) (bool, error) {
	if err := r.checkOperation(selectOp); err != nil {
		return false, err
	}
	args, scoped := r.scopeArgs()
	query := r.t.stmt.unscopedExists
	if scoped {
		query = r.t.stmt.exists
	}
	meta := r.fixedMeta("exists", true)
	ctx, span := r.start(ctx, r.t.name, "exists", meta, nil)
	var found bool
	err := r.tableExecutor(meta, nil).Scan(ctx, query, args, &found)
	rows := int64(0)
	if err == nil && found {
		rows = 1
	}
	span.finish(ctx, query, rows, err, args, nil, meta.secret, meta.quiet)
	if err != nil {
		return false, r.fail(ctx, err)
	}
	return found, nil
}

package tabula

import (
	"context"
	"database/sql"
	"errors"
	"iter"
	"log/slog"
)

type readBinding[T, S any] struct {
	d               *descriptor[T, S]
	s               Session[S]
	logger          *slog.Logger
	directReadOnly  bool
	sessionObserved ObserveMask
	bindErr         error
	authorized      AuthorizedSession
}

func bindReader[T, S any](d *descriptor[T, S], s Session[S]) readBinding[T, S] {
	if err := d.reg.checkSession(s); err != nil {
		return readBinding[T, S]{d: d, bindErr: err}
	}
	var authorized AuthorizedSession
	if d.reg != nil && d.reg.SQLAuthority().DeniesLegacySQL() {
		if d.entry == nil {
			return readBinding[T, S]{d: d, bindErr: ErrStatementAuthority}
		}
		// checkSession verified the credential and its driver interface.
		authorized = s.(AuthorizedSession)
	}
	readOnly, ok := s.(interface{ ReadOnly() bool })
	var observed ObserveMask
	if obs, ok := s.(interface{ TabulaObserved() ObserveMask }); ok {
		observed = obs.TabulaObserved()
	}
	return readBinding[T, S]{
		authorized:      authorized,
		d:               d,
		s:               s,
		directReadOnly:  ok && readOnly.ReadOnly(),
		sessionObserved: observed,
	}
}

func (r *readBinding[T, S]) start(ctx context.Context, action string, meta stmtMeta, secretArgs []bool) (context.Context, opSpan[S]) {
	return r.d.reg.startOp(ctx, r.logger, r.s.Scope(), r.d.name, action, meta, secretArgs, r.sessionObserved)
}

func (r *readBinding[T, S]) fail(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	return r.d.reg.classifyErr(ctx, err)
}

func (r *readBinding[T, S]) fillAddrs(dst []any, row *T) []any {
	for i, c := range r.d.cols {
		dst[i] = c.target(row)
	}
	return dst
}

func (r *readBinding[T, S]) addrs(row *T) []any { return r.fillAddrs(make([]any, len(r.d.cols)), row) }
func (r *readBinding[T, S]) one(ctx context.Context, action string, meta stmtMeta, query string, args []any) (*T, error) {
	if err := r.checkFixed(meta); err != nil {
		return nil, err
	}
	ctx, span := r.start(ctx, action, meta, nil)
	if r.sessionObserved != 0 {
		if sm, ok := StatementMetaFrom(ctx); ok {
			sm.NoRowsOK = true
			ctx = WithStatementMeta(ctx, sm)
		}
	}
	var row T
	err := r.executor(meta, nil).Scan(ctx, query, args, r.addrs(&row)...)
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

func (r *readBinding[T, S]) scan(ctx context.Context, action string, meta stmtMeta, query string, args []any, dest ...any) error {
	if err := r.checkFixed(meta); err != nil {
		return err
	}
	return r.scanWithSecret(ctx, action, meta, query, args, nil, dest...)
}

func (r *readBinding[T, S]) scanWithSecret(ctx context.Context, action string, meta stmtMeta, query string, args []any, secret []bool, dest ...any) error {
	if r.bindErr != nil {
		return r.bindErr
	}
	ctx, span := r.start(ctx, action, meta, secret)
	err := r.executor(meta, secret).Scan(ctx, query, args, dest...)
	span.finish(ctx, query, -1, err, args, secret, meta.secret, meta.quiet)
	return r.fail(ctx, err)
}

func (r *readBinding[T, S]) selectOp(ctx context.Context, action string, meta stmtMeta, query string, args []any) ([]T, error) {
	if err := r.checkFixed(meta); err != nil {
		return nil, err
	}
	opCtx, span := r.start(ctx, action, meta, nil)
	var rows []T
	var zero T
	dst := make([]any, len(r.d.cols))
	err := r.executor(meta, nil).Each(opCtx, query, args, func(scan func(...any) error) error {
		rows = append(rows, zero)
		if err := scan(r.fillAddrs(dst, &rows[len(rows)-1])...); err != nil {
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

func collect[T any](seq iter.Seq2[T, error]) ([]T, error) {
	var rows []T
	for row, err := range seq {
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func failedIter[T any](err error) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		yield(zero, err)
	}
}

const stopIteration staticError = "tabula: iteration stopped"

func (r *readBinding[T, S]) stream(ctx context.Context, action string, meta stmtMeta, query string, args []any) iter.Seq2[T, error] {
	if err := r.checkFixed(meta); err != nil {
		return failedIter[T](err)
	}
	return r.streamWithSecret(ctx, action, meta, query, args, nil)
}

func (r *readBinding[T, S]) streamWithSecret(ctx context.Context, action string, meta stmtMeta, query string, args []any, secret []bool) iter.Seq2[T, error] {
	if r.bindErr != nil {
		return failedIter[T](r.bindErr)
	}
	return func(yield func(T, error) bool) {
		opCtx, span := r.start(ctx, action, meta, secret)
		var count int64
		dst := make([]any, len(r.d.cols))
		stopped := false
		var row, zero T
		err := r.executor(meta, secret).Each(opCtx, query, args, func(scan func(...any) error) error {
			row = zero
			if err := scan(r.fillAddrs(dst, &row)...); err != nil {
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
		span.finish(opCtx, query, count, err, args, secret, meta.secret, meta.quiet)
		if err != nil && !stopped {
			yield(zero, r.fail(opCtx, err))
		}
	}
}

// execWrite applies the affected-row contract and observes the driver error
// before application-level classification. A negative bound is unbounded.
func (r *Rows[T, K, S]) execWrite(ctx context.Context, action string, meta stmtMeta, query string, args []any, secret []bool, minRows, maxRows int64, mismatch error) (int64, error) {
	if err := r.checkFixed(meta); err != nil {
		return 0, err
	}
	ctx, span := r.start(ctx, action, meta, secret)
	n, raw := r.executor(meta, secret).Exec(ctx, query, args...)
	err := r.fail(ctx, raw)
	if raw == nil && (n < minRows || maxRows >= 0 && n > maxRows) {
		err = mismatch
	}
	span.finish(ctx, query, n, logErr(raw, err), args, secret, meta.secret, meta.quiet)
	return n, err
}

// returning executes a single-row write. missing defines the result of a
// skipped write (nil for upsert, conflict for CAS, sql.ErrNoRows for insert).
func (r *Rows[T, K, S]) returning(ctx context.Context, action string, meta stmtMeta, query string, args []any, secret []bool, missing error, dest ...any) (bool, error) {
	if err := r.checkFixed(meta); err != nil {
		return false, err
	}
	ctx, span := r.start(ctx, action, meta, secret)
	raw := r.executor(meta, secret).Returning(ctx, query, args, dest...)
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

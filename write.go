package tabula

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
)

const maxPostgresParams = 65535

// Insert writes row. With a serial key, the default mode reads the generated
// key back into row. WriteInsertOnly leaves the key field untouched.
func (r *Rows[T, K, S]) Insert(ctx context.Context, row *T) error {
	if err := r.CheckWrite(row); err != nil {
		return err
	}
	meta := r.fixedMeta("insert", false)
	args, secret := r.Args(*row), r.t.insertSecretMask()
	if r.t.serial && r.t.mode.allows(selectOp) {
		_, err := r.returning(ctx, "insert", meta, r.t.stmt.insert, args, secret, sql.ErrNoRows, r.t.cols[r.t.keys[0]].target(row))
		return err
	}
	_, err := r.execWrite(ctx, "insert", meta, r.t.stmt.insert, args, secret, 1, 1, r.t.reg.rowCountErr())
	return err
}

// InsertReturning writes row and scans the named columns (or all table columns
// when columns is empty) back into row via RETURNING.
func (r *Rows[T, K, S]) InsertReturning(ctx context.Context, row *T, columns ...string) error {
	if len(columns) > 0 {
		if err := r.rejectDynamic(); err != nil {
			return err
		}
	}
	if err := r.checkRowWrite(insertReturningOp, row); err != nil {
		return err
	}
	idx := r.t.resolveReturningColumns(columns)
	query := r.t.stmt.insertRet
	meta := r.fixedMeta("insert_returning", false)
	if len(columns) > 0 {
		query = r.t.stmt.values + " RETURNING " + r.t.columnList(idx)
		meta = stmtMeta{key: r.t.name + ".insert_returning"}
	}
	_, err := r.returning(ctx, "insert_returning", meta, query, r.Args(*row), r.t.insertSecretMask(), sql.ErrNoRows, r.targets(row, idx)...)
	return err
}

// InsertMany inserts all rows using multi-row INSERT ... VALUES (...), (...).
// An empty slice returns nil without issuing SQL. Large batches are chunked
// automatically to stay within PostgreSQL's 65,535 bind parameter limit.
// All rows in a scoped call must share the session's scope.
func (r *Rows[T, K, S]) InsertMany(ctx context.Context, rows []T) error {
	if err := r.checkWriteAccess(insertOp); err != nil {
		return err
	}
	_, err := r.writeMany(ctx, "insert_many", stmtMeta{key: r.t.name + ".insert_many"}, "", rows)
	return err
}

// writeMany checks each row scope after operation checks and before sending any chunk. conflict is the
// precompiled ON CONFLICT clause, without a single-row RETURNING list.
func (r *Rows[T, K, S]) writeMany(ctx context.Context, action string, meta stmtMeta, conflict string, rows []T) (int64, error) {
	if err := r.rejectDynamic(); err != nil {
		return 0, err
	}
	for i := range rows {
		if err := r.checkRowScope(&rows[i]); err != nil {
			return 0, err
		}
	}
	perRow := len(r.t.stmt.insertColumns)
	size := 1
	if perRow > 0 {
		size = maxPostgresParams / perRow
	}
	mask := r.t.insertSecretMask()
	var total int64
	for chunk := range slices.Chunk(rows, size) {
		query, args, secret := r.batchValues(chunk, mask)
		minRows := int64(len(chunk))
		if conflict != "" {
			minRows = 0
		}
		n, err := r.execWrite(ctx, action, meta, query+conflict, args, secret, minRows, int64(len(chunk)), r.t.reg.rowCountErr())
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func (r *Rows[T, K, S]) batchValues(chunk []T, mask []bool) (string, []any, []bool) {
	if len(mask) == 0 {
		return r.t.stmt.values, nil, nil
	}
	var b strings.Builder
	b.WriteString(r.t.stmt.insertPrefix)
	args := make([]any, 0, len(chunk)*len(mask))
	secrets := make([]bool, 0, cap(args))
	for i := range chunk {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('(')
		for j, col := range r.t.stmt.insertColumns {
			if j > 0 {
				b.WriteString(", ")
			}
			args = append(args, r.t.cols[col].target(&chunk[i]))
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(len(args)))
		}
		b.WriteByte(')')
		secrets = append(secrets, mask...)
	}
	return b.String(), args, secrets
}

// Save writes every updatable column of the undeleted row at the previous
// version (when versioned); no row updated returns the conflict error.
func (r *Rows[T, K, S]) Save(ctx context.Context, row T) error {
	if err := r.checkRowWrite(updateOp, &row); err != nil {
		return err
	}
	if err := r.unchanged(ctx, row); err != nil {
		return err
	}
	args, secret := r.saveArgs(&row)
	_, err := r.execWrite(ctx, "save", r.fixedMeta("update", false), r.t.stmt.update, args, secret, 1, 1, r.t.reg.conflictErr())
	return err
}

// SaveReturning writes every updatable column of the undeleted row (honoring
// optimistic version CAS and once-column protection) and scans the named
// columns (or all columns when empty) back into row via RETURNING. No row
// matched returns the conflict error.
func (r *Rows[T, K, S]) SaveReturning(ctx context.Context, row *T, columns ...string) error {
	if len(columns) > 0 {
		if err := r.rejectDynamic(); err != nil {
			return err
		}
	}
	if err := r.checkRowWrite(updateOp, row); err != nil {
		return err
	}
	if err := r.unchanged(ctx, *row); err != nil {
		return err
	}
	idx := r.t.resolveReturningColumns(columns)
	query := r.t.stmt.updateRet
	meta := r.fixedMeta("update_returning", false)
	if len(columns) > 0 {
		query = r.t.stmt.update + " RETURNING " + r.t.columnList(idx)
		meta = stmtMeta{key: r.t.name + ".save_returning"}
	}
	args, secret := r.saveArgs(row)
	_, err := r.returning(ctx, "save_returning", meta, query, args, secret, r.t.reg.conflictErr(), r.targets(row, idx)...)
	return err
}

// SoftDelete is a Save of a row whose deleted column is marked deleted
// (non-nil *time.Time, true bool, or configured DeletedValue).
func (r *Rows[T, K, S]) SoftDelete(ctx context.Context, row T) error {
	if err := r.checkWriteAccess(updateOp); err != nil {
		return err
	}
	if r.t.deleted >= 0 && !r.t.permitsColumn(r.name(r.t.deleted)) {
		return ErrOperationDenied
	}
	if !r.t.isRowDeleted(&row) {
		return r.t.reg.notDeletedErr()
	}
	return r.Save(ctx, row)
}

// Delete physically deletes the row identified by key within the session scope.
// Requires TableSpec.AllowDelete = true. Returns the conflict error when zero rows
// matched (missing or already deleted).
func (r *Rows[T, K, S]) Delete(ctx context.Context, key K) error {
	if err := r.checkWriteAccess(deleteOp); err != nil {
		return err
	}
	if !r.t.allowDelete {
		panic(r.t.prefix() + ".Delete " + r.t.name + ": table does not enable AllowDelete")
	}
	args, scoped := r.keyArgs(key)
	query := r.t.stmt.unscopedDelete
	if scoped {
		query = r.t.stmt.deleteStmt
	}
	_, err := r.execWrite(ctx, "delete", r.fixedMeta("delete", true), query, args, nil, 1, 1, r.t.reg.conflictErr())
	return err
}

func (r *Rows[T, K, S]) saveArgs(row *T) ([]any, []bool) {
	addrs := r.addrs(row)
	args := make([]any, 0, len(r.t.keys)+1+len(r.t.stmt.setColumns))
	secret := make([]bool, 0, cap(args))
	for _, keyIdx := range r.t.keys {
		args = append(args, addrs[keyIdx])
		secret = append(secret, r.t.cols[keyIdx].secret)
	}
	if r.t.scope >= 0 {
		args = append(args, r.t.reg.scopeValue(r.rowScope(row)))
		secret = append(secret, r.t.cols[r.t.scope].secret)
	}
	for _, i := range r.t.stmt.setColumns {
		args = append(args, addrs[i])
		secret = append(secret, r.t.cols[i].secret)
	}
	return args, secret
}

func (r *Rows[T, K, S]) targets(row *T, idx []int) []any {
	out := make([]any, len(idx))
	for n, i := range idx {
		out[n] = r.t.cols[i].target(row)
	}
	return out
}

func logErr(raw, ret error) error {
	if raw != nil {
		return raw
	}
	return ret
}

package sqlcheck

import (
	"context"
	"database/sql"
	"errors"
)

var ErrDescribeRequired = errors.New("sqlcheck: non-executing result description is required")

type Verifier interface {
	BeginVerification(context.Context) (VerificationTx, error)
}

type VerificationTx interface {
	Exec(ctx context.Context, sql string, args ...any) error
	Scan(ctx context.Context, sql string, args []any, dest ...any) error
	Each(ctx context.Context, sql string, args []any, visit func(scan func(...any) error) error) error
	Describe(ctx context.Context, statementName, sql string) (Description, error)
	Rollback(context.Context) error
}

type Description struct {
	Parameters []uint32
	Fields     []DescribedField
}

type DescribedField struct {
	Name      string
	TypeOID   uint32
	TypeMod   int32
	TableOID  uint32
	Attribute int16
}

type sqlVerifier struct{ db *sql.DB }

func (v sqlVerifier) BeginVerification(ctx context.Context) (VerificationTx, error) {
	if v.db == nil {
		return nil, errors.New("sqlcheck: verifier requires a database")
	}
	tx, err := v.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	return sqlVerificationTx{tx}, nil
}

type sqlVerificationTx struct{ tx *sql.Tx }

func (v sqlVerificationTx) Exec(ctx context.Context, query string, args ...any) error {
	_, err := v.tx.ExecContext(ctx, query, args...)
	return err
}
func (v sqlVerificationTx) Scan(ctx context.Context, query string, args []any, dest ...any) error {
	return v.tx.QueryRowContext(ctx, query, args...).Scan(dest...)
}
func (v sqlVerificationTx) Each(ctx context.Context, query string, args []any, visit func(func(...any) error) error) error {
	rows, err := v.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := visit(rows.Scan); err != nil {
			return errors.Join(err, rows.Close(), rows.Err())
		}
	}
	return rows.Err()
}
func (v sqlVerificationTx) Describe(context.Context, string, string) (Description, error) {
	return Description{}, ErrDescribeRequired
}
func (v sqlVerificationTx) Rollback(context.Context) error { return v.tx.Rollback() }

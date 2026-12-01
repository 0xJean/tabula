package sqlcheck

import (
	"context"
	"database/sql"
	"errors"
)

// ErrDescribeRequired reports that a statement's result cannot be checked
// without a non-executing protocol description. In particular, LIMIT 0 is not
// a safe substitute for describing a statement containing a modifying CTE.
var ErrDescribeRequired = errors.New("sqlcheck: non-executing result description is required")

// Verifier begins an isolated read-only verification transaction. Implementations
// keep catalog reads, role setup, statement description and EXPLAIN on the same
// connection. This capability grants no runtime statement authority.
type Verifier interface {
	BeginVerification(context.Context) (VerificationTx, error)
}

// VerificationTx is the standard-library-only connection contract for statement
// verification. Describe must parse and describe without executing the supplied
// statement. Rollback releases the transaction and all connection resources.
type VerificationTx interface {
	Exec(ctx context.Context, sql string, args ...any) error
	Scan(ctx context.Context, sql string, args []any, dest ...any) error
	Each(ctx context.Context, sql string, args []any, visit func(scan func(...any) error) error) error
	Describe(ctx context.Context, statementName, sql string) (Description, error)
	Rollback(context.Context) error
}

// Description contains a prepared statement's parameter OIDs and ordered wire
// result fields. Server-local OIDs are evidence for this verification only and
// must not be persisted as portable schema identities.
type Description struct {
	Parameters []uint32
	Fields     []DescribedField
}

// DescribedField is a PostgreSQL RowDescription field. TableOID and Attribute
// may be zero for computed values. PostgreSQL may report a domain's base type;
// TypeOID alone does not establish its logical domain identity or nullability.
type DescribedField struct {
	Name      string
	TypeOID   uint32
	TypeMod   int32
	TableOID  uint32
	Attribute int16
}

// The database/sql adapter intentionally has no protocol-description fallback.
// Only a positively classified read may use its legacy logical result probe.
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

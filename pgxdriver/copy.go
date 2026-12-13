package pgxdriver

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/txcore"
)

func CopyFrom[T, K, S any](ctx context.Context, sess *Session[S], tbl *tabula.Table[T, K, S], rows []T) (int64, error) {
	if sess == nil || tbl == nil {
		return 0, errors.New("pgxdriver.CopyFrom: session and table are required")
	}
	bound := tbl.Bind(sess)
	if err := bound.CheckCopy(); err != nil {
		return 0, err
	}
	if err := sess.CheckContext(ctx); err != nil {
		return 0, err
	}
	if err := sess.TryLock(); err != nil {
		return 0, err
	}
	defer sess.Unlock()
	if len(rows) == 0 {
		return 0, nil
	}
	for i := range rows {
		if err := bound.CheckWrite(&rows[i]); err != nil {
			return 0, err
		}
	}
	cols := tbl.InsertColumns()
	if len(cols) == 0 {
		return 0, fmt.Errorf("pgxdriver.CopyFrom %s: table has no insertable columns", tbl.Name())
	}
	copySQL := "COPY " + tbl.Name()
	if err := sess.CheckGuard(copySQL); err != nil {
		return 0, err
	}
	if err := sess.ApplyScope(ctx); err != nil {
		return 0, err
	}

	opCtx := ctx
	if sess.TabulaObserved() != 0 {
		opCtx = tabula.WithStatementMeta(opCtx, tabula.StatementMeta{
			Key:    tbl.Name() + ".copy",
			Table:  tbl.Name(),
			Action: "copy",
		})
	}
	opCtx, done := sess.StartObserve(opCtx, copySQL, nil)

	src := &copySource[T, K, S]{
		rows:  rows,
		bound: bound,
		idx:   -1,
	}
	n, err := sess.Tx().(*pgxTx).copyRows(opCtx, tbl, tbl.Name(), cols, src)
	done(n, err)
	return n, err
}

type copyIdentifiers struct {
	table   string
	columns []string
	target  pgx.Identifier
	fields  []string
}

func (t *pgxTx) copyRows(ctx context.Context, descriptor any, table string, cols []string, src pgx.CopyFromSource) (int64, error) {
	names, ok := t.copyNames[descriptor]
	if !ok || names.table != table || !slices.Equal(names.columns, cols) {
		remote := (nonASCII(table) || slices.ContainsFunc(cols, nonASCII)) && !usesUTF8(t.tx)
		idents, err := resolveIdentifiers(ctx, t.tx, table, cols, remote)
		if err != nil {
			return 0, fmt.Errorf("pgxdriver.CopyFrom %s: %w", table, err)
		}
		if len(idents) != len(cols)+1 {
			return 0, fmt.Errorf("pgxdriver.CopyFrom %s: unexpected identifier count", table)
		}
		copyCols := make([]string, len(cols))
		for i, parts := range idents[1:] {
			if len(parts) != 1 {
				return 0, fmt.Errorf("pgxdriver.CopyFrom %s: invalid column identifier %q", table, cols[i])
			}
			copyCols[i] = parts[0]
		}
		names = copyIdentifiers{table: table, columns: cols, target: idents[0], fields: copyCols}
		if remote {
			if t.copyNames == nil {
				t.copyNames = make(map[any]copyIdentifiers)
			}
			t.copyNames[descriptor] = names
		}
	}
	n, err := t.tx.CopyFrom(ctx, names.target, names.fields, src)
	return n, txcore.WrapReadOnlyErr(err)
}

func usesUTF8(tx pgx.Tx) bool {
	conn := tx.Conn()
	return conn != nil && conn.PgConn().ParameterStatus("server_encoding") == "UTF8"
}

func nonASCII(name string) bool {
	for index := 0; index < len(name); index++ {
		if name[index] >= utf8.RuneSelf {
			return true
		}
	}
	return false
}

func resolveIdentifiers(ctx context.Context, tx pgx.Tx, table string, cols []string, remote bool) ([]pgx.Identifier, error) {
	if remote {
		names := append([]string{table}, cols...)
		rows, err := tx.Query(ctx, "SELECT pg_catalog.parse_ident(name) FROM pg_catalog.unnest($1::pg_catalog.text[]) WITH ORDINALITY AS names(name, position) ORDER BY position", names)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowTo[pgx.Identifier])
	}
	idents := make([]pgx.Identifier, len(cols)+1)
	for i := range idents {
		name := table
		if i > 0 {
			name = cols[i-1]
		}
		ident, err := splitDescriptorIdentifier(name)
		if err != nil {
			return nil, err
		}
		idents[i] = ident
	}
	return idents, nil
}

func splitDescriptorIdentifier(s string) (pgx.Identifier, error) {
	if s == "" {
		return nil, errors.New("empty identifier")
	}
	var ident pgx.Identifier
	for i := 0; i < len(s); {
		if s[i] == '"' {
			i++
			var b strings.Builder
			closed := false
			for i < len(s) {
				if s[i] == '"' {
					if i+1 < len(s) && s[i+1] == '"' {
						b.WriteByte('"')
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				b.WriteByte(s[i])
				i++
			}
			if !closed || b.Len() == 0 {
				return nil, fmt.Errorf("invalid quoted identifier %q", s)
			}
			ident = append(ident, b.String())
		} else {
			start := i
			for i < len(s) && s[i] != '.' {
				if s[i] == '"' {
					return nil, fmt.Errorf("invalid identifier %q", s)
				}
				i++
			}
			part := s[start:i]
			if part == "" {
				return nil, fmt.Errorf("empty identifier part in %q", s)
			}
			ident = append(ident, part)
		}
		if i < len(s) {
			if s[i] != '.' {
				return nil, fmt.Errorf("unexpected character in identifier %q", s)
			}
			i++
			if i == len(s) {
				return nil, fmt.Errorf("trailing dot in identifier %q", s)
			}
		}
	}
	return ident, nil
}

type copySource[T, K, S any] struct {
	rows  []T
	bound *tabula.Rows[T, K, S]
	idx   int
	err   error
}

func (c *copySource[T, K, S]) Next() bool {
	if c.err != nil {
		return false
	}
	c.idx++
	return c.idx < len(c.rows)
}

func (c *copySource[T, K, S]) Values() ([]any, error) {
	raw := c.bound.Args(c.rows[c.idx])
	vals := make([]any, len(raw))
	for i, a := range raw {
		if valuer, ok := a.(driver.Valuer); ok {
			v, err := valuer.Value()
			if err != nil {
				c.err = err
				return nil, err
			}
			vals[i] = v
			continue
		}
		vals[i] = a
	}
	return vals, nil
}

func (c *copySource[T, K, S]) Err() error { return c.err }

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
		parts := copyNameParts{values: make([]string, 0, len(cols)+2)}
		if err := parts.split(table); err != nil {
			return 0, fmt.Errorf("pgxdriver.CopyFrom %s: %w", table, err)
		}
		n := len(parts.values)
		for i, col := range cols {
			if err := parts.split(col); err != nil || len(parts.values) != n+i+1 {
				return 0, fmt.Errorf("pgxdriver.CopyFrom %s: invalid column identifier %q", table, col)
			}
		}
		remote := len(parts.fold) > 0 && !usesUTF8(t.tx)
		if remote {
			if err := parts.resolve(ctx, t.tx); err != nil {
				return 0, fmt.Errorf("pgxdriver.CopyFrom %s: %w", table, err)
			}
		}
		names = copyIdentifiers{table: table, columns: cols, target: parts.values[:n:n], fields: parts.values[n:]}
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

type copyNameParts struct {
	values []string
	fold   []int
}

func (p *copyNameParts) resolve(ctx context.Context, tx pgx.Tx) error {
	names := make([]string, len(p.fold))
	for i, pos := range p.fold {
		names[i] = p.values[pos]
	}
	rows, err := tx.Query(ctx, "SELECT (pg_catalog.parse_ident(name))[1] FROM pg_catalog.unnest($1::pg_catalog.text[]) WITH ORDINALITY AS names(name, position) ORDER BY position", names)
	if err != nil {
		return err
	}
	folded, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if len(folded) != len(names) {
		return errors.New("unexpected identifier count")
	}
	for i, pos := range p.fold {
		p.values[pos] = folded[i]
	}
	return nil
}

func (p *copyNameParts) split(s string) error {
	if s == "" {
		return errors.New("empty identifier")
	}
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
				return fmt.Errorf("invalid quoted identifier %q", s)
			}
			p.values = append(p.values, b.String())
		} else {
			start := i
			nonASCII := false
			for i < len(s) && s[i] != '.' {
				if s[i] == '"' {
					return fmt.Errorf("invalid identifier %q", s)
				}
				nonASCII = nonASCII || s[i] >= utf8.RuneSelf
				i++
			}
			part := s[start:i]
			if part == "" {
				return fmt.Errorf("empty identifier part in %q", s)
			}
			if nonASCII {
				p.fold = append(p.fold, len(p.values))
			}
			p.values = append(p.values, part)
		}
		if i < len(s) {
			if s[i] != '.' {
				return fmt.Errorf("unexpected character in identifier %q", s)
			}
			i++
			if i == len(s) {
				return fmt.Errorf("trailing dot in identifier %q", s)
			}
		}
	}
	return nil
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

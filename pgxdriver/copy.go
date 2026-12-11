package pgxdriver

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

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

	tableIdent, err := parseIdentifier(tbl.Name())
	if err != nil {
		return 0, fmt.Errorf("pgxdriver.CopyFrom %s: %w", tbl.Name(), err)
	}
	copyCols := make([]string, len(cols))
	for i, col := range cols {
		parts, err := parseIdentifier(col)
		if err != nil || len(parts) != 1 {
			return 0, fmt.Errorf("pgxdriver.CopyFrom %s: invalid column identifier %q", tbl.Name(), col)
		}
		copyCols[i] = parts[0]
	}
	src := &copySource[T, K, S]{
		rows:  rows,
		bound: bound,
		idx:   -1,
	}
	n, err := sess.Tx().(pgxTx).tx.CopyFrom(opCtx, tableIdent, copyCols, src)
	if err != nil {
		err = txcore.WrapReadOnlyErr(err)
		done(n, err)
		return n, err
	}
	done(n, nil)
	return n, nil
}

func parseIdentifier(name string) (pgx.Identifier, error) {
	s := strings.TrimSpace(name)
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
				return nil, fmt.Errorf("invalid quoted identifier %q", name)
			}
			ident = append(ident, b.String())
		} else {
			start := i
			for i < len(s) && s[i] != '.' {
				if s[i] == '"' {
					return nil, fmt.Errorf("invalid identifier %q", name)
				}
				i++
			}
			part := strings.TrimSpace(s[start:i])
			if part == "" {
				return nil, fmt.Errorf("empty identifier part in %q", name)
			}
			ident = append(ident, asciiLower(part))
		}
		if i < len(s) {
			if s[i] != '.' {
				return nil, fmt.Errorf("unexpected character in identifier %q", name)
			}
			i++
			if i == len(s) {
				return nil, fmt.Errorf("trailing dot in identifier %q", name)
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

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

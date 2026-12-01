package tabula

import (
	"reflect"
	"strconv"
	"strings"
	"time"
)

// dollarSlots holds immutable preformatted PostgreSQL positional parameter
// placeholders ($1..$64) to avoid per-argument heap allocations on hot paths.
var dollarSlots = [...]string{
	"$0", "$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8", "$9",
	"$10", "$11", "$12", "$13", "$14", "$15", "$16", "$17", "$18", "$19",
	"$20", "$21", "$22", "$23", "$24", "$25", "$26", "$27", "$28", "$29",
	"$30", "$31", "$32", "$33", "$34", "$35", "$36", "$37", "$38", "$39",
	"$40", "$41", "$42", "$43", "$44", "$45", "$46", "$47", "$48", "$49",
	"$50", "$51", "$52", "$53", "$54", "$55", "$56", "$57", "$58", "$59",
	"$60", "$61", "$62", "$63", "$64",
}

func dollarSlot(n int) string {
	if n >= 0 && n < len(dollarSlots) {
		return dollarSlots[n]
	}
	return "$" + strconv.Itoa(n)
}

// Filter accumulates optional predicates of one query over numbered bind
// parameters ($1..$n). Every value is bound; clause text is static adapter SQL.
//
// And replaces each single "?" of its clause, in order, with the next
// parameter. Write "??" to emit a literal "?" (for PostgreSQL JSONB operators
// such as ?, ?|, ?&). A marker/value mismatch is not repaired so malformed
// clauses fail loudly at prepare or execution.
type Filter struct {
	args     []any
	where    []string
	argsBuf  [8]any
	whereBuf [4]string
}

// NewFilter starts a filter whose fixed values occupy $1..$n.
func NewFilter(fixed ...any) *Filter {
	f := &Filter{}
	f.args = f.argsBuf[:0]
	f.where = f.whereBuf[:0]
	if len(fixed) > 0 {
		f.args = append(f.args, fixed...)
	}
	return f
}

// Arg binds one value and returns its placeholder.
func (f *Filter) Arg(v any) string {
	f.args = append(f.args, v)
	return dollarSlot(len(f.args))
}

// And appends one predicate; it is parenthesized when joined.
func (f *Filter) And(clause string, values ...any) {
	if strings.IndexByte(clause, '?') < 0 {
		f.args = append(f.args, values...)
		f.where = append(f.where, clause)
		return
	}
	var b strings.Builder
	b.Grow(len(clause) + len(values)*3)
	valIdx := 0
	for i := 0; i < len(clause); i++ {
		if clause[i] != '?' {
			b.WriteByte(clause[i])
			continue
		}
		if i+1 < len(clause) && clause[i+1] == '?' {
			b.WriteByte('?')
			i++
			continue
		}
		if valIdx < len(values) {
			b.WriteString(f.Arg(values[valIdx]))
			valIdx++
		} else {
			b.WriteByte('?')
		}
	}
	for ; valIdx < len(values); valIdx++ {
		f.args = append(f.args, values[valIdx])
	}
	f.where = append(f.where, b.String())
}

// AndIf appends clause with values only when cond is true.
func (f *Filter) AndIf(cond bool, clause string, values ...any) {
	if !cond {
		return
	}
	f.And(clause, values...)
}

// In appends "<column> IN ($n, $n+1, ...)" for values. When values is empty,
// it appends "FALSE" so an empty list safely matches zero rows without
// producing invalid SQL. column must be a static SQL identifier.
func (f *Filter) In(column string, values ...any) {
	if len(values) == 0 {
		f.where = append(f.where, "FALSE")
		return
	}
	var b strings.Builder
	b.Grow(len(column) + 6 + len(values)*5)
	b.WriteString(column)
	b.WriteString(" IN (")
	for i, v := range values {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(f.Arg(v))
	}
	b.WriteByte(')')
	f.where = append(f.where, b.String())
}

// Range appends inclusive lower/upper bounds on column, omitting whichever
// bound is nil (including typed nil pointers). column must be a static SQL
// identifier.
func (f *Filter) Range(column string, from, to any) {
	if !isNilBound(from) {
		f.where = append(f.where, column+" >= "+f.Arg(from))
	}
	if !isNilBound(to) {
		f.where = append(f.where, column+" <= "+f.Arg(to))
	}
}

func isNilBound(v any) bool {
	if v == nil {
		return true
	}
	switch v.(type) {
	case int, int64, int32, int16, int8, uint, uint64, uint32, uint16, uint8,
		float64, float32, string, bool, time.Time:
		return false
	}
	rv := reflect.ValueOf(v)
	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

// Where returns the predicates as " AND (p1) AND (p2)", or "" when none.
func (f *Filter) Where() string {
	n := len(f.where)
	if n == 0 {
		return ""
	}
	if n == 1 {
		return " AND (" + f.where[0] + ")"
	}
	size := n * 7
	for _, w := range f.where {
		size += len(w)
	}
	var b strings.Builder
	b.Grow(size)
	for _, w := range f.where {
		b.WriteString(" AND (")
		b.WriteString(w)
		b.WriteByte(')')
	}
	return b.String()
}

// Joined returns the predicates joined by " AND " without leading connector.
func (f *Filter) Joined() string { return strings.Join(f.where, " AND ") }

// Page binds limit and offset and returns " LIMIT $a OFFSET $b".
func (f *Filter) Page(limit, offset any) string {
	l := f.Arg(limit)
	return " LIMIT " + l + " OFFSET " + f.Arg(offset)
}

// Args returns a copy of the bound values in placeholder order.
func (f *Filter) Args() []any {
	if len(f.args) == 0 {
		return nil
	}
	out := make([]any, len(f.args))
	copy(out, f.args)
	return out
}

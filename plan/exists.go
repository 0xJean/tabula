package plan

import (
	"context"
	"fmt"
	"strings"

	"github.com/0xJean/tabula"
)

// ExistsPlan owns an independent boolean probe on a physical row source.
// Each selected filter and scope has one registered statement.
type ExistsPlan[S any] struct {
	bind func(tabula.Session[S]) *BoundExistsPlan[S]
}

// DefineExists registers a SELECT EXISTS for the source's visible rows.
// It panics on a declaration error.
func DefineExists[T, S any](src RowSource[T, S], name string, filter RowFilter) *ExistsPlan[S] {
	p, err := TryDefineExists(src, name, filter)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineExists registers every allowed existence probe on the source
// table. A rejected declaration publishes no shapes.
func TryDefineExists[T, S any](src RowSource[T, S], name string, filter RowFilter) (*ExistsPlan[S], error) {
	owner := src.owner
	family, err := compileRowFamily(owner, name, []rowSource{src.rowSource}, filter, []string{"exists"},
		func(c *typedCompiler, _ string, predicates []Pred) (string, tabula.StatementShape, error) {
			return renderRowExists(c, src.rowSource, predicates)
		})
	if err != nil {
		return nil, err
	}
	return &ExistsPlan[S]{bind: func(s tabula.Session[S]) *BoundExistsPlan[S] {
		read := bindRowExecution(owner, family, s)
		return &BoundExistsPlan[S]{exists: read.exists}
	}}, nil
}

// BoundExistsPlan executes the existence probe on one authorized session.
type BoundExistsPlan[S any] struct {
	exists func(context.Context, []string, []Binding) (bool, error)
}

// Bind attaches the probe to a session issued for the source registry.
func (p *ExistsPlan[S]) Bind(s tabula.Session[S]) *BoundExistsPlan[S] {
	if p == nil || p.bind == nil {
		return &BoundExistsPlan[S]{}
	}
	return p.bind(s)
}

// Exists reports whether a visible row matches the selected filters.
// Supply only the bindings used by those filters.
func (b *BoundExistsPlan[S]) Exists(ctx context.Context, filters []string, values ...Binding) (bool, error) {
	if b == nil || b.exists == nil {
		return false, tabula.ErrStatementAuthority
	}
	return b.exists(ctx, filters, values)
}

func (b *rowExecution[T, S]) exists(ctx context.Context, filters []string, values []Binding) (bool, error) {
	call, err := b.call(filters, "exists", tabula.CallScan, values)
	if err != nil {
		return false, err
	}
	var found bool
	_, err = b.run(ctx, "exists", call, func(ctx context.Context) (int64, error) {
		return -1, b.driver.ScanAuthorized(ctx, call, &found)
	})
	return found && err == nil, err
}

// In tests membership in a nonempty, fixed list of typed expressions. Use Any
// with an array input when the list length varies between calls.
func In[V any](value, first Expr[V], rest ...Expr[V]) Pred {
	list := membership{value: value.part, valid: sameSQLType(typeID(value.kind), typeID(first.kind)), members: []expressionPart{first.part}}
	nullable := value.nullable || first.nullable
	for _, item := range rest {
		list.valid = list.valid && sameSQLType(typeID(value.kind), typeID(item.kind))
		list.members = append(list.members, item.part)
		nullable = nullable || item.nullable
	}
	return Pred{list, Bool(), nullable}
}

// Any tests equality with any element of a PostgreSQL array declared with
// ArrayOf. An empty array yields false and a NULL array yields NULL.
func Any[V any](value Expr[V], array Expr[[]V]) Pred {
	element := typeID(array.kind).Element
	return Pred{membership{value: value.part, members: []expressionPart{array.part}, array: true,
		valid: element != nil && sameSQLType(typeID(value.kind), *element)}, Bool(), true}
}

type membership struct {
	value   expressionPart
	members []expressionPart
	array   bool
	valid   bool
}

func (v membership) render(c *typedCompiler) (string, error) {
	if !v.valid || v.value == nil {
		return "", fmt.Errorf("tabula: membership requires the declared element type on both sides")
	}
	left, err := v.value.render(c)
	if err != nil {
		return "", err
	}
	items := make([]string, len(v.members))
	for i, member := range v.members {
		if member == nil {
			return "", fmt.Errorf("tabula: undeclared membership operand")
		}
		items[i], err = member.render(c)
		if err != nil {
			return "", err
		}
	}
	if v.array {
		return "(" + left + " = ANY(" + items[0] + "))", nil
	}
	return "(" + left + " IN (" + strings.Join(items, ", ") + "))", nil
}

// Like matches a PostgreSQL string pattern. The pattern retains the database's
// wildcard and escape semantics. Bind a pattern input with BindValue.
func Like[V, P ~string](value Expr[V], pattern Expr[P]) Pred {
	return matchPattern("LIKE", value, pattern)
}

// ILike matches a string pattern case-insensitively using PostgreSQL's locale.
func ILike[V, P ~string](value Expr[V], pattern Expr[P]) Pred {
	return matchPattern("ILIKE", value, pattern)
}

func matchPattern[V, P ~string](op string, value Expr[V], pattern Expr[P]) Pred {
	isText := func(t catalogType) bool {
		return t.Schema == "pg_catalog" && (t.Name == "text" || t.Name == "varchar" || t.Name == "bpchar")
	}
	return Pred{comparison{op, value.part, pattern.part, isText(typeID(value.kind)) && isText(typeID(pattern.kind)), typeID(value.kind)}, Bool(), value.nullable || pattern.nullable}
}

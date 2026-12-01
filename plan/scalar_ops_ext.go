package plan

import (
	"github.com/0xJean/tabula"
)

// Plus adds operands only when PostgreSQL returns their declared type.
func Plus[V any](a, b Expr[V]) Expr[V] { return PlusAs(a.kind, a, b) }

// Minus subtracts operands only when PostgreSQL returns their declared type.
func Minus[V any](a, b Expr[V]) Expr[V] { return MinusAs(a.kind, a, b) }

// Times multiplies operands only when PostgreSQL returns their declared type.
func Times[V any](a, b Expr[V]) Expr[V] { return TimesAs(a.kind, a, b) }

// Divide divides operands with native PostgreSQL semantics, including integer
// division, division-by-zero errors and overflow.
func Divide[V any](a, b Expr[V]) Expr[V] { return DivideAs(a.kind, a, b) }

// PlusAs selects a checked native addition overload and its exact result type.
// Native date + time and time + date return timestamp without time zone.
func PlusAs[R, A, B any](result tabula.PGType[R], a Expr[A], b Expr[B]) Expr[R] {
	return arithmetic(result, "+", a.scalarOperand(), b.scalarOperand())
}

// MinusAs selects a checked native subtraction overload and exact result type.
func MinusAs[R, A, B any](result tabula.PGType[R], a Expr[A], b Expr[B]) Expr[R] {
	return arithmetic(result, "-", a.scalarOperand(), b.scalarOperand())
}

// TimesAs selects a checked native multiplication overload and exact result type.
func TimesAs[R, A, B any](result tabula.PGType[R], a Expr[A], b Expr[B]) Expr[R] {
	return arithmetic(result, "*", a.scalarOperand(), b.scalarOperand())
}

// DivideAs selects a checked native division overload and exact result type.
func DivideAs[R, A, B any](result tabula.PGType[R], a Expr[A], b Expr[B]) Expr[R] {
	return arithmetic(result, "/", a.scalarOperand(), b.scalarOperand())
}

func arithmetic[R any](result tabula.PGType[R], op string, a, b scalarOperand) Expr[R] {
	n := scalarNode{syntax: scalarOperator, name: op, args: []scalarOperand{a, b}}
	want := arithmeticResult(op, a.kind, b.kind)
	if want == "" || !nativeType(typeID(result), want) {
		n.err = scalarError(op, "a native overload returning "+typeID(result).Qualified()+" (use Cast for other numeric combinations)", n.args)
	}
	if nativeType(a.kind, "timestamptz") && nativeType(b.kind, "interval") ||
		nativeType(a.kind, "interval") && nativeType(b.kind, "timestamptz") {
		n.stability = expressionStable
	}
	return scalarResult(result, n)
}

func arithmeticResult(op string, a, b catalogType) string {
	if !reviewedType(a) || !reviewedType(b) || a.Element != nil || b.Element != nil {
		return ""
	}
	if nativeType(a, "int2", "int4", "int8") && nativeType(b, "int2", "int4", "int8") {
		return max(a.Name, b.Name)
	}
	if sameSQLType(a, b) && nativeType(a, "numeric", "float4", "float8") {
		return a.Name
	}
	switch op {
	case "+":
		switch a.Name + "/" + b.Name {
		case "date/int4", "int4/date":
			return "date"
		case "timestamp/interval", "interval/timestamp", "date/interval", "interval/date":
			return "timestamp"
		case "date/time", "time/date":
			return "timestamp"
		case "timestamptz/interval", "interval/timestamptz":
			return "timestamptz"
		case "interval/interval":
			return "interval"
		case "time/interval", "interval/time":
			return "time"
		case "timetz/interval", "interval/timetz":
			return "timetz"
		}
	case "-":
		switch a.Name + "/" + b.Name {
		case "date/int4":
			return "date"
		case "date/date":
			return "int4"
		case "timestamp/timestamp", "timestamptz/timestamptz", "time/time", "interval/interval":
			return "interval"
		case "timestamp/interval", "date/interval":
			return "timestamp"
		case "timestamptz/interval", "time/interval", "timetz/interval":
			return a.Name
		}
	case "*":
		if a.Name == "interval" && b.Name == "float8" || a.Name == "float8" && b.Name == "interval" {
			return "interval"
		}
	case "/":
		if a.Name == "interval" && b.Name == "float8" {
			return "interval"
		}
	}
	return ""
}

// ArrayExpr constructs a nonempty one-dimensional array. All elements must
// have the same SQL type. SQL NULL elements are retained. Use an element-null
// preserving output codec when decoding arrays that can contain NULLs.
func ArrayExpr[V any](first Expr[V], rest ...Expr[V]) Expr[[]V] {
	var result tabula.PGType[[]V]
	if typeID(first.kind).GoType != nil && typeID(first.kind).Element == nil {
		result = ArrayOf(first.kind)
	}
	return ArrayExprAs(result, first, rest...)
}

// ArrayExprAs constructs an array with an explicit result mapping. For nullable
// elements use pgtype.ArrayOfNullable(element), which preserves NULLs including
// those introduced by a LEFT JOIN. Every element must have the exact SQL type
// of the declared array element; the array itself is always non-null.
func ArrayExprAs[R, V any](result tabula.PGType[R], first Expr[V], rest ...Expr[V]) Expr[R] {
	n := scalarNode{syntax: scalarArray, name: "ARRAY", args: scalarOperands(first, rest), nulls: nullNever}
	if typeID(result).Element == nil || !sameSQLType(*typeID(result).Element, typeID(first.kind)) {
		n.err = scalarError("ARRAY", "an array result with the exact input element type", n.args)
	}
	for _, a := range n.args {
		if !reviewedType(a.kind) || a.kind.Element != nil || !sameSQLType(a.kind, typeID(first.kind)) {
			n.err = scalarError("ARRAY", "matching reviewed scalar element types", n.args)
		}
	}
	return scalarResult(result, n)
}

// ArrayCat concatenates arrays. A non-null array is preserved when the other
// operand is SQL NULL. The element types must match exactly.
func ArrayCat[V any](a, b Expr[[]V]) Expr[[]V] {
	v := sameTypeOperator("||", a.kind, a, b, nullAll)
	if typeID(a.kind).Element == nil {
		n := v.part.(scalarNode)
		n.err = scalarError("ArrayCat", "array operands", n.args)
		v.part = n
	}
	return v
}

// Cardinality returns the total element count, including zero for an empty
// non-null array. A SQL NULL array yields SQL NULL.
func Cardinality[A any](array Expr[A]) Expr[int32] {
	n := scalarNode{name: "cardinality", args: scalarArgs(array), functions: []string{"pg_catalog.cardinality(anyarray)"}}
	if typeID(array.kind).Element == nil || !reviewedType(typeID(array.kind)) {
		n.err = scalarError(n.name, "a reviewed one-dimensional array", n.args)
	}
	return scalarResult(Int4(), n)
}

// ArrayRemove removes every matching element using null-aware equality. A NULL
// element removes NULL elements; only a NULL array makes the result NULL.
func ArrayRemove[A, V any](array Expr[A], element Expr[V]) Expr[A] {
	n := scalarNode{name: "array_remove", args: scalarArgs(array, element), nulls: nullFirst,
		functions: []string{"pg_catalog.array_remove(anycompatiblearray,anycompatible)"}}
	if !arrayElementMatches(typeID(array.kind), typeID(element.kind)) {
		n.err = scalarError(n.name, "an array and its exact comparable element type", n.args)
	}
	return scalarResult(array.kind, n)
}

func arrayElementMatches(array, element catalogType) bool {
	return array.Element != nil && comparableScalar(element, false) && sameSQLType(*array.Element, element)
}

func arrayPredicate[A any](op string, a, b Expr[A]) Pred {
	n := scalarNode{syntax: scalarOperator, name: op, args: scalarArgs(a, b)}
	if !sameSQLType(typeID(a.kind), typeID(b.kind)) || typeID(a.kind).Element == nil || !comparableScalar(*typeID(a.kind).Element, false) {
		n.err = scalarError(op, "matching arrays with native element equality", n.args)
	}
	return scalarResult(Bool(), n)
}

// ArrayContains tests containment; duplicate elements do not change membership.
func ArrayContains[A any](a, b Expr[A]) Pred { return arrayPredicate("@>", a, b) }

// ArrayContainedBy tests whether every element in a occurs in b.
func ArrayContainedBy[A any](a, b Expr[A]) Pred { return arrayPredicate("<@", a, b) }

// ArrayOverlaps tests whether arrays have at least one element in common.
func ArrayOverlaps[A any](a, b Expr[A]) Pred { return arrayPredicate("&&", a, b) }

// NotEqualAll uses native <> ALL: an empty array yields true, a match yields
// false, and otherwise NULL arrays/elements can yield SQL NULL.
// Its array representation may preserve nullable elements; the catalog element
// type must still match the scalar exactly.
func NotEqualAll[V, A any](value Expr[V], array Expr[A]) Pred {
	n := scalarNode{syntax: scalarAll, name: "<> ALL", args: scalarArgs(value, array), nulls: nullAlways}
	if !arrayElementMatches(typeID(array.kind), typeID(value.kind)) {
		n.err = scalarError(n.name, "a value and its exact comparable array type", n.args)
	}
	return scalarResult(Bool(), n)
}

// Coalesce returns the first non-NULL operand. All operands must have the same
// PostgreSQL type. It is non-null when at least one operand is non-null.
func Coalesce[V any](first Expr[V], rest ...Expr[V]) Expr[V] {
	return conditional("COALESCE", first, rest, nullAll, false)
}

// Greatest returns the greatest non-NULL operand using native ordering.
func Greatest[V any](first Expr[V], rest ...Expr[V]) Expr[V] {
	return conditional("GREATEST", first, rest, nullAll, true)
}

// Least returns the least non-NULL operand using native ordering.
func Least[V any](first Expr[V], rest ...Expr[V]) Expr[V] {
	return conditional("LEAST", first, rest, nullAll, true)
}

// NullIf returns SQL NULL when its operands compare equal, or the first value.
// Its operands require a reviewed built-in equality operator.
// An array-valued first operand must be stable within the row, or refer to an
// explicitly materialized result field. Materialization does not make a value
// stable across rows or pages. Scalar operands and a volatile second array
// operand are evaluated once per row.
func NullIf[V any](a, b Expr[V]) Expr[V] {
	v := conditional("NULLIF", a, []Expr[V]{b}, nullAlways, true)
	if typeID(a.kind).Element != nil && !statementStableScalar(a.part) {
		n := v.part.(scalarNode)
		n.err = scalarError("NULLIF", "an array first operand without VOLATILE expressions", n.args)
		v.part = n
	}
	return v
}

func statementStableScalar(p expressionPart) bool {
	if ref, ok := p.(queryResultRef); ok {
		if field, found := ref.field(); found && field.stored {
			return true
		}
	}
	t, ok := expressionStructure(p)
	if !ok || t.stability == expressionVolatile {
		return false
	}
	for _, child := range t.children {
		if !statementStableScalar(child) {
			return false
		}
	}
	return true
}

func conditional[V any](name string, first Expr[V], rest []Expr[V], nulls scalarNullRule, compare bool) Expr[V] {
	n := scalarNode{syntax: scalarConditional, name: name, args: scalarOperands(first, rest), nulls: nulls}
	for _, a := range n.args {
		if !sameSQLType(typeID(first.kind), a.kind) || compare && !comparableScalar(a.kind, name != "NULLIF") {
			n.err = scalarError(name, "matching catalog types with the required native comparison", n.args)
		}
	}
	return scalarResult(first.kind, n)
}

// CaseArm pairs a boolean condition with a result. SQL NULL conditions fall
// through to the next arm. Construct arms with When.
type CaseArm[V any] struct {
	condition Pred
	value     Expr[V]
}

// When declares one typed CASE arm.
func When[V any](condition Pred, value Expr[V]) CaseArm[V] {
	return CaseArm[V]{condition, value}
}

// CaseExpr is a CASE declaration awaiting its explicit fallback.
type CaseExpr[V any] struct{ arms []CaseArm[V] }

// Case starts a conditional expression with at least one arm.
func Case[V any](first CaseArm[V], rest ...CaseArm[V]) CaseExpr[V] {
	return CaseExpr[V]{append([]CaseArm[V]{first}, rest...)}
}

// Else supplies the fallback. Every result arm must have its exact catalog type.
func (c CaseExpr[V]) Else(value Expr[V]) Expr[V] { return c.finish(value) }

// ElseNull supplies a typed SQL NULL fallback.
func (c CaseExpr[V]) ElseNull() Expr[V] {
	var kind tabula.PGType[V]
	if len(c.arms) > 0 {
		kind = c.arms[0].value.kind
	}
	return c.finish(TypedNull(kind))
}

func (c CaseExpr[V]) finish(otherwise Expr[V]) Expr[V] {
	n := scalarNode{syntax: scalarCase, name: "CASE", nulls: nullCase}
	for _, arm := range c.arms {
		n.args = append(n.args, arm.condition.scalarOperand(), arm.value.scalarOperand())
		if !sameSQLType(typeID(arm.value.kind), typeID(otherwise.kind)) || checkRowBool(arm.condition) != nil {
			n.err = scalarError("CASE", "boolean conditions and matching result catalog types", n.args)
		}
	}
	n.args = append(n.args, otherwise.scalarOperand())
	if len(c.arms) == 0 {
		n.err = scalarError("CASE", "at least one declared arm", n.args)
	}
	return scalarResult(otherwise.kind, n)
}

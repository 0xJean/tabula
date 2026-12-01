package plan

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/0xJean/tabula"
)

type scalarSyntax uint8

const (
	scalarCall scalarSyntax = iota
	scalarOperator
	scalarCast
	scalarKeyword
	scalarNull
	scalarCase
	scalarArray
	scalarAll
	scalarConditional
)

type scalarNullRule uint8

const (
	nullStrict scalarNullRule = iota
	nullNever
	nullAlways
	nullAll
	nullFirst
	nullCase
)

type scalarNode struct {
	syntax    scalarSyntax
	name      string
	result    catalogType
	args      []scalarOperand
	functions []string
	stability expressionStability
	nulls     scalarNullRule
	err       error
}

func (n scalarNode) expressionTraits() expressionTraits {
	children := make([]expressionPart, len(n.args))
	var identity strings.Builder
	fmt.Fprintf(&identity, "scalar/%d/%s/%s/%d/%d", n.syntax, n.name, n.result.Qualified(), n.stability, n.nulls)
	for i, arg := range n.args {
		children[i] = arg.part
		identity.WriteString("/" + arg.kind.Qualified())
	}
	return expressionTraits{identity: identity.String(), children: children, stability: n.stability}
}

func (n scalarNode) nullableAfterJoin(outer map[*occurrence]bool) bool {
	null := func(v scalarOperand) bool { return v.nullableWith(outer) }
	switch n.nulls {
	case nullNever:
		return false
	case nullAlways:
		return true
	case nullAll:
		return !slices.ContainsFunc(n.args, func(v scalarOperand) bool { return !null(v) })
	case nullFirst:
		return len(n.args) == 0 || null(n.args[0])
	case nullCase:
		for i := 1; i < len(n.args); i += 2 {
			if null(n.args[i]) {
				return true
			}
		}
		return len(n.args)%2 == 0 || null(n.args[len(n.args)-1])
	default:
		return slices.ContainsFunc(n.args, null)
	}
}

func (n scalarNode) render(c *typedCompiler) (string, error) {
	if n.err != nil {
		return "", n.err
	}
	if n.result.GoType == nil {
		return "", fmt.Errorf("tabula: %s requires a declared result type", n.name)
	}
	parts := make([]string, len(n.args))
	for i, arg := range n.args {
		if arg.part == nil || arg.kind.GoType == nil {
			return "", fmt.Errorf("tabula: %s operand %d is undeclared", n.name, i+1)
		}
		var err error
		parts[i], err = arg.part.render(c)
		if err != nil {
			return "", fmt.Errorf("tabula: %s operand %d: %w", n.name, i+1, err)
		}
	}
	for _, fn := range n.functions {
		c.requireNative(fn)
	}
	if n.syntax == scalarCast {
		for _, fn := range scalarCastFunctions(n.args[0].kind, n.result) {
			c.requireNative(fn)
		}
	}
	switch n.syntax {
	case scalarOperator:
		return "(" + parts[0] + " OPERATOR(pg_catalog." + n.name + ") " + parts[1] + ")", nil
	case scalarCast:
		return n.result.Cast(parts[0]), nil
	case scalarKeyword:
		return n.name, nil
	case scalarNull:
		return n.result.Cast("NULL"), nil
	case scalarCase:
		var out strings.Builder
		out.WriteString("(CASE")
		for i := 0; i+1 < len(parts); i += 2 {
			out.WriteString(" WHEN " + parts[i] + " THEN " + parts[i+1])
		}
		if len(parts)%2 != 0 {
			out.WriteString(" ELSE " + parts[len(parts)-1])
		}
		return out.String() + " END)", nil
	case scalarArray:
		return n.result.Cast("ARRAY[" + strings.Join(parts, ", ") + "]"), nil
	case scalarAll:
		return "(" + parts[0] + " OPERATOR(pg_catalog.<>) ALL(" + parts[1] + "))", nil
	case scalarConditional:
		if n.name == "NULLIF" {
			if n.result.Element == nil {
				return "(pg_catalog.array_remove(ARRAY[" + parts[0] + "], " + parts[1] + "))[1]", nil
			}
			return "(CASE WHEN " + parts[0] + " OPERATOR(pg_catalog.=) " + parts[1] + " THEN " + n.result.Cast("NULL") + " ELSE " + parts[0] + " END)", nil
		}
		return n.name + "(" + strings.Join(parts, ", ") + ")", nil
	default:
		return "pg_catalog." + typedQuote(n.name) + "(" + strings.Join(parts, ", ") + ")", nil
	}
}

func scalarResult[V any](kind tabula.PGType[V], node scalarNode) Expr[V] {
	node.result = typeID(kind)
	if node.err == nil {
		switch node.syntax {
		case scalarOperator:
			if fn := scalarOperatorFunction(node.name, node.args[0].kind, node.args[1].kind); fn == "" {
				node.err = scalarError(node.name, "a reviewed pg_catalog operator", node.args)
			} else {
				node.functions = append(node.functions, fn)
			}
		case scalarAll:
			if node.args[1].kind.Element != nil {
				if fn := scalarOperatorFunction("<>", node.args[0].kind, *node.args[1].kind.Element); fn == "" {
					node.err = scalarError(node.name, "a reviewed pg_catalog inequality", node.args)
				} else {
					node.functions = append(node.functions, fn)
				}
			}
		case scalarConditional:
			if node.name == "NULLIF" {
				fn := "pg_catalog.array_remove(anycompatiblearray,anycompatible)"
				if typeID(kind).Element != nil {
					fn = scalarOperatorFunction("=", node.args[0].kind, node.args[1].kind)
				}
				if fn == "" {
					node.err = scalarError(node.name, "a reviewed pg_catalog equality", node.args)
				} else {
					node.functions = append(node.functions, fn)
				}
			}
		}
	}
	return Expr[V]{part: node, kind: kind, nullable: node.nullableAfterJoin(nil)}
}

func scalarArgs(values ...Scalar) []scalarOperand {
	args := make([]scalarOperand, len(values))
	for i, value := range values {
		if !isNilBound(value) {
			args[i] = value.scalarOperand()
		}
	}
	return args
}

func scalarOperands[V any](first Expr[V], rest []Expr[V]) []scalarOperand {
	args := make([]scalarOperand, 1+len(rest))
	args[0] = first.scalarOperand()
	for i, v := range rest {
		args[i+1] = v.scalarOperand()
	}
	return args
}

func scalarError(name, expected string, args []scalarOperand) error {
	types := make([]string, len(args))
	for i, a := range args {
		types[i] = a.kind.Qualified()
	}
	return fmt.Errorf("tabula: %s requires %s; supplied (%s)", name, expected, strings.Join(types, ", "))
}

func nativeType(t catalogType, names ...string) bool {
	return t.GoType != nil && t.Element == nil && t.Schema == "pg_catalog" && slices.Contains(names, t.Name)
}

func reviewedType(t catalogType) bool {
	if t.Element != nil {
		return t.Element.Element == nil && reviewedType(*t.Element)
	}
	return nativeType(t, "bool", "int2", "int4", "int8", "float4", "float8", "numeric", "oid", "text", "varchar", "bpchar",
		"bytea", "uuid", "json", "jsonb", "date", "time", "timetz", "timestamp", "timestamptz", "interval", "inet", "cidr")
}

func comparableScalar(t catalogType, ordered bool) bool {
	if !reviewedType(t) {
		return false
	}
	if t.Element != nil {
		return comparableScalar(*t.Element, ordered)
	}
	return t.Name != "json"
}

// TypedNull declares a SQL NULL with an exact catalog type, without an input.
func TypedNull[V any](kind tabula.PGType[V]) Expr[V] {
	return scalarResult(kind, scalarNode{syntax: scalarNull, name: "NULL", nulls: nullAlways})
}

func checkedCall[V any](result tabula.PGType[V], name string, nulls scalarNullRule, stability expressionStability, types []string, args ...scalarOperand) Expr[V] {
	n := scalarNode{name: name, nulls: nulls, stability: stability, args: args,
		functions: []string{"pg_catalog." + name + "(" + strings.Join(types, ",") + ")"}}
	if len(types) != len(args) {
		n.err = scalarError(name, "its declared argument count", args)
	} else {
		for i, arg := range args {
			if !nativeType(arg.kind, types[i]) {
				n.err = scalarError(name, "("+strings.Join(types, ",")+")", args)
			}
		}
	}
	return scalarResult(result, n)
}

func sameTypeOperator[V any](op string, result tabula.PGType[V], a, b Expr[V], nulls scalarNullRule) Expr[V] {
	n := scalarNode{syntax: scalarOperator, name: op, args: scalarArgs(a, b), nulls: nulls}
	if !sameSQLType(typeID(result), typeID(a.kind)) || !sameSQLType(typeID(result), typeID(b.kind)) || !reviewedType(typeID(result)) {
		n.err = scalarError(op, "matching "+typeID(result).Qualified()+" operands", n.args)
	}
	return scalarResult(result, n)
}

// --- Arithmetic ---

// Plus adds operands only when PostgreSQL returns their declared type.
func Plus[V any](a, b Expr[V]) Expr[V] { return PlusAs(a.kind, a, b) }

// Minus subtracts operands only when PostgreSQL returns their declared type.
func Minus[V any](a, b Expr[V]) Expr[V] { return MinusAs(a.kind, a, b) }

// Times multiplies operands only when PostgreSQL returns their declared type.
func Times[V any](a, b Expr[V]) Expr[V] { return TimesAs(a.kind, a, b) }

// Divide divides operands with native PostgreSQL semantics.
func Divide[V any](a, b Expr[V]) Expr[V] { return DivideAs(a.kind, a, b) }

// PlusAs selects a checked native addition overload and its exact result type.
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
	if want := arithmeticResult(op, a.kind, b.kind); want == "" || !nativeType(typeID(result), want) {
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
	switch op + ":" + a.Name + "/" + b.Name {
	case "+:date/int4", "+:int4/date", "-:date/int4":
		return "date"
	case "+:timestamp/interval", "+:interval/timestamp", "+:date/interval", "+:interval/date",
		"+:date/time", "+:time/date", "-:timestamp/interval", "-:date/interval":
		return "timestamp"
	case "+:timestamptz/interval", "+:interval/timestamptz", "-:timestamptz/interval":
		return "timestamptz"
	case "+:interval/interval", "-:timestamp/timestamp", "-:timestamptz/timestamptz",
		"-:time/time", "-:interval/interval", "*:interval/float8", "*:float8/interval", "/:interval/float8":
		return "interval"
	case "+:time/interval", "+:interval/time", "-:time/interval":
		return "time"
	case "+:timetz/interval", "+:interval/timetz", "-:timetz/interval":
		return "timetz"
	case "-:date/date":
		return "int4"
	}
	return ""
}

// --- Arrays & Conditionals ---

// ArrayExpr constructs a nonempty one-dimensional array.
func ArrayExpr[V any](first Expr[V], rest ...Expr[V]) Expr[[]V] {
	var result tabula.PGType[[]V]
	if typeID(first.kind).GoType != nil && typeID(first.kind).Element == nil {
		result = ArrayOf(first.kind)
	}
	return ArrayExprAs(result, first, rest...)
}

// ArrayExprAs constructs an array with an explicit result mapping.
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

// ArrayCat concatenates arrays with matching element types.
func ArrayCat[V any](a, b Expr[[]V]) Expr[[]V] {
	v := sameTypeOperator("||", a.kind, a, b, nullAll)
	if typeID(a.kind).Element == nil {
		n := v.part.(scalarNode)
		n.err = scalarError("ArrayCat", "array operands", n.args)
		v.part = n
	}
	return v
}

// Cardinality returns the total element count of an array.
func Cardinality[A any](array Expr[A]) Expr[int32] {
	n := scalarNode{name: "cardinality", args: scalarArgs(array), functions: []string{"pg_catalog.cardinality(anyarray)"}}
	if typeID(array.kind).Element == nil || !reviewedType(typeID(array.kind)) {
		n.err = scalarError(n.name, "a reviewed one-dimensional array", n.args)
	}
	return scalarResult(Int4(), n)
}

// ArrayRemove removes every matching element using null-aware equality.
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

// ArrayContains tests containment with @>.
func ArrayContains[A any](a, b Expr[A]) Pred { return arrayPredicate("@>", a, b) }

// ArrayContainedBy tests containment with <@.
func ArrayContainedBy[A any](a, b Expr[A]) Pred { return arrayPredicate("<@", a, b) }

// ArrayOverlaps tests overlap with &&.
func ArrayOverlaps[A any](a, b Expr[A]) Pred { return arrayPredicate("&&", a, b) }

// NotEqualAll uses native <> ALL.
func NotEqualAll[V, A any](value Expr[V], array Expr[A]) Pred {
	n := scalarNode{syntax: scalarAll, name: "<> ALL", args: scalarArgs(value, array), nulls: nullAlways}
	if !arrayElementMatches(typeID(array.kind), typeID(value.kind)) {
		n.err = scalarError(n.name, "a value and its exact comparable array type", n.args)
	}
	return scalarResult(Bool(), n)
}

// Coalesce returns the first non-NULL operand.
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

// CaseArm pairs a boolean condition with a result. Construct arms with When.
type CaseArm[V any] struct {
	condition Pred
	value     Expr[V]
}

// When declares one typed CASE arm.
func When[V any](condition Pred, value Expr[V]) CaseArm[V] { return CaseArm[V]{condition, value} }

// CaseExpr is a CASE declaration awaiting its explicit fallback.
type CaseExpr[V any] struct{ arms []CaseArm[V] }

// Case starts a conditional expression with at least one arm.
func Case[V any](first CaseArm[V], rest ...CaseArm[V]) CaseExpr[V] {
	return CaseExpr[V]{append([]CaseArm[V]{first}, rest...)}
}

// Else supplies the fallback.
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

// --- Text, Binary, Hash & Network ---

func textOperand(v scalarOperand) scalarOperand {
	if nativeType(v.kind, "text") {
		return v
	}
	n := scalarNode{syntax: scalarCast, name: "text coercion", result: typeID(Text()), args: []scalarOperand{v}}
	if !nativeType(v.kind, "varchar", "bpchar") {
		n.err = scalarError(n.name, "pg_catalog.text, varchar or bpchar", n.args)
	}
	return scalarOperand{n, n.result, v.nullable}
}

func textUnary[V ~string](name string, value Expr[V]) Expr[string] {
	return checkedCall(Text(), name, nullStrict, expressionImmutable, []string{"text"}, textOperand(value.scalarOperand()))
}

// Lower converts text to lower case under its collation.
func Lower[V ~string](value Expr[V]) Expr[string] { return textUnary("lower", value) }

// Upper converts text to upper case under its collation.
func Upper[V ~string](value Expr[V]) Expr[string] { return textUnary("upper", value) }

// Trim removes spaces from both ends using pg_catalog.btrim(text).
func Trim[V ~string](value Expr[V]) Expr[string] { return BTrim(value) }

// BTrim trims spaces, or the supplied set of characters, from both ends.
func BTrim[V ~string](value Expr[V], characters ...Expr[string]) Expr[string] {
	args, types := []scalarOperand{textOperand(value.scalarOperand())}, []string{"text"}
	for _, v := range characters {
		args, types = append(args, textOperand(v.scalarOperand())), append(types, "text")
	}
	if len(characters) > 1 {
		types = nil
	}
	return checkedCall(Text(), "btrim", nullStrict, expressionImmutable, types, args...)
}

// Length counts characters and returns PostgreSQL int4.
func Length[V ~string](value Expr[V]) Expr[int32] {
	return checkedCall(Int4(), "length", nullStrict, expressionImmutable, []string{"text"}, textOperand(value.scalarOperand()))
}

// Substr selects characters with one-based int4 positions and an optional count.
func Substr[V ~string](value Expr[V], start Expr[int32], count ...Expr[int32]) Expr[string] {
	args, types := []scalarOperand{textOperand(value.scalarOperand()), start.scalarOperand()}, []string{"text", "int4"}
	for _, v := range count {
		args, types = append(args, v.scalarOperand()), append(types, "int4")
	}
	if len(count) > 1 {
		types = nil
	}
	return checkedCall(Text(), "substr", nullStrict, expressionImmutable, types, args...)
}

// StartsWith tests a text prefix, preserving SQL NULL.
func StartsWith[A, B ~string](value Expr[A], prefix Expr[B]) Pred {
	return checkedCall(Bool(), "starts_with", nullStrict, expressionImmutable, []string{"text", "text"},
		textOperand(value.scalarOperand()), textOperand(prefix.scalarOperand()))
}

// RegexpReplace replaces matches using the PostgreSQL 14 3- or 4-arg overload.
func RegexpReplace[V ~string](value Expr[V], pattern, replacement Expr[string], flags ...Expr[string]) Expr[string] {
	args := []scalarOperand{textOperand(value.scalarOperand()), textOperand(pattern.scalarOperand()), textOperand(replacement.scalarOperand())}
	types := []string{"text", "text", "text"}
	for _, flag := range flags {
		args, types = append(args, textOperand(flag.scalarOperand())), append(types, "text")
	}
	if len(flags) > 1 {
		types = nil
	}
	return checkedCall(Text(), "regexp_replace", nullStrict, expressionImmutable, types, args...)
}

func regex[A, B ~string](op string, value Expr[A], pattern Expr[B]) Pred {
	return scalarResult(Bool(), scalarNode{syntax: scalarOperator, name: op,
		args: []scalarOperand{textOperand(value.scalarOperand()), textOperand(pattern.scalarOperand())}})
}

// RegexpMatch applies ~.
func RegexpMatch[A, B ~string](value Expr[A], pattern Expr[B]) Pred {
	return regex("~", value, pattern)
}

// RegexpIMatch applies ~*.
func RegexpIMatch[A, B ~string](value Expr[A], pattern Expr[B]) Pred {
	return regex("~*", value, pattern)
}

// RegexpNotMatch applies !~.
func RegexpNotMatch[A, B ~string](value Expr[A], pattern Expr[B]) Pred {
	return regex("!~", value, pattern)
}

// RegexpNotIMatch applies !~*.
func RegexpNotIMatch[A, B ~string](value Expr[A], pattern Expr[B]) Pred {
	return regex("!~*", value, pattern)
}

// TextCat concatenates two text operands strictly.
func TextCat[A, B ~string](a Expr[A], b Expr[B]) Expr[string] {
	return scalarResult(Text(), scalarNode{syntax: scalarOperator, name: "||",
		args: []scalarOperand{textOperand(a.scalarOperand()), textOperand(b.scalarOperand())}})
}

// ByteaCat concatenates byte strings, preserving SQL NULL.
func ByteaCat(a, b Expr[[]byte]) Expr[[]byte] {
	return sameTypeOperator("||", tabula.CatalogType[[]byte]("pg_catalog", "bytea", nil), a, b, nullStrict)
}

// Concat converts reviewed built-in values to text and skips SQL NULL values.
func Concat(first Scalar, rest ...Scalar) Expr[string] {
	args := scalarArgs(append([]Scalar{first}, rest...)...)
	n := scalarNode{name: "concat", args: args, nulls: nullNever, stability: expressionStable,
		functions: []string{`pg_catalog.concat("any")`}}
	for _, a := range args {
		if !reviewedType(a.kind) || len(args) > 100 {
			n.err = scalarError(n.name, "1 to 100 reviewed built-in arguments", args)
		}
	}
	return scalarResult(Text(), n)
}

// EncodeFormat selects one of PostgreSQL's built-in byte encodings.
type EncodeFormat uint8

const (
	Hex EncodeFormat = iota + 1
	Base64
	Escape
)

// ConvertTo encodes text using a bound PostgreSQL encoding name.
func ConvertTo[V ~string](value Expr[V], encoding Expr[string]) Expr[[]byte] {
	arg := textOperand(encoding.scalarOperand())
	kind := typeID(tabula.CatalogType[string]("pg_catalog", "name", nil))
	encoded := scalarOperand{part: scalarNode{syntax: scalarCast, name: "encoding name", result: kind, args: []scalarOperand{arg}}, kind: kind, nullable: arg.nullable}
	return checkedCall(tabula.CatalogType[[]byte]("pg_catalog", "bytea", nil), "convert_to", nullStrict, expressionStable,
		[]string{"text", "name"}, textOperand(value.scalarOperand()), encoded)
}

// Encode renders bytea in the selected closed format.
func Encode(value Expr[[]byte], format EncodeFormat) Expr[string] {
	names := [...]string{"", "hex", "base64", "escape"}
	var name string
	if int(format) < len(names) {
		name = names[format]
	}
	v := checkedCall(Text(), "encode", nullStrict, expressionImmutable, []string{"bytea", "text"}, value.scalarOperand(), grammarText(name))
	if name == "" {
		n := v.part.(scalarNode)
		n.err = scalarError("encode", "Hex, Base64 or Escape", n.args)
		v.part = n
	}
	return v
}

// SHA256 hashes bytea using PostgreSQL's core sha256(bytea) function.
func SHA256(value Expr[[]byte]) Expr[[]byte] {
	return checkedCall(tabula.CatalogType[[]byte]("pg_catalog", "bytea", nil), "sha256", nullStrict, expressionImmutable,
		[]string{"bytea"}, value.scalarOperand())
}

// HashTextExtended returns PostgreSQL's native seeded text hash as int8.
func HashTextExtended[T, S any](value Expr[T], seed Expr[S]) Expr[int64] {
	return checkedCall(Int8(), "hashtextextended", nullStrict, expressionImmutable, []string{"text", "int8"},
		textOperand(value.scalarOperand()), seed.scalarOperand())
}

// Host returns the address of an exact PostgreSQL inet value as text.
func Host[V any](value Expr[V]) Expr[string] {
	n := scalarNode{name: "host", args: scalarArgs(value), functions: []string{"pg_catalog.host(inet)"}}
	if !nativeType(typeID(value.kind), "inet") {
		n.err = scalarError("host", "an exact pg_catalog.inet operand", n.args)
	}
	return scalarResult(Text(), n)
}

// --- Temporal & UUID ---

// DatePart is a closed EXTRACT or date_trunc unit.
type DatePart uint8

const (
	Microseconds DatePart = iota + 1
	Milliseconds
	Second
	Minute
	Hour
	Day
	Week
	Month
	Quarter
	Year
	Decade
	Century
	Millennium
	Epoch
	DOW
	ISODOW
	DOY
	ISOYear
	TimezoneSeconds
	TimezoneHour
	TimezoneMinute
)

func (u DatePart) sqlName() string {
	names := [...]string{"", "microseconds", "milliseconds", "second", "minute", "hour", "day", "week", "month", "quarter", "year",
		"decade", "century", "millennium", "epoch", "dow", "isodow", "doy", "isoyear", "timezone", "timezone_hour", "timezone_minute"}
	if int(u) >= len(names) {
		return ""
	}
	return names[u]
}

func grammarText(value string) scalarOperand {
	kind := typeID(Text())
	return scalarOperand{part: scalarNode{syntax: scalarKeyword, name: "'" + value + "'", result: kind, nulls: nullNever}, kind: kind}
}

// Now returns the PostgreSQL transaction start instant.
func Now() Expr[time.Time] {
	return checkedCall(Timestamptz(), "now", nullNever, expressionStable, nil)
}

// CurrentTimestamp returns CURRENT_TIMESTAMP, stable within the transaction.
func CurrentTimestamp() Expr[time.Time] {
	return scalarResult(Timestamptz(), scalarNode{syntax: scalarKeyword, name: "CURRENT_TIMESTAMP", nulls: nullNever, stability: expressionStable})
}

// CurrentDate returns CURRENT_DATE in the session time zone.
func CurrentDate() Expr[time.Time] {
	return scalarResult(tabula.CatalogType[time.Time]("pg_catalog", "date", nil), scalarNode{
		syntax: scalarKeyword, name: "CURRENT_DATE", nulls: nullNever, stability: expressionStable})
}

// DateTrunc truncates timestamp, timestamptz or interval, preserving its type.
func DateTrunc[V any](unit DatePart, value Expr[V]) Expr[V] { return dateTrunc(unit, value, nil) }

// DateTruncAt truncates timestamptz in an explicit, bound time zone.
func DateTruncAt(unit DatePart, value Expr[time.Time], zone Expr[string]) Expr[time.Time] {
	a := textOperand(zone.scalarOperand())
	return dateTrunc(unit, value, &a)
}

func dateTrunc[V any](unit DatePart, value Expr[V], zone *scalarOperand) Expr[V] {
	name := typeID(value.kind).Name
	args, types := []scalarOperand{grammarText(unit.sqlName()), value.scalarOperand()}, []string{"text", name}
	stability := expressionImmutable
	valid := nativeType(typeID(value.kind), "timestamp", "timestamptz", "interval") && unit >= Microseconds && unit <= Millennium && (name != "interval" || unit != Week)
	if name == "timestamptz" {
		stability = expressionStable
	}
	if zone != nil {
		valid = valid && name == "timestamptz"
		args, types = append(args, *zone), append(types, "text")
		stability = expressionImmutable
	}
	v := checkedCall(value.kind, "date_trunc", nullStrict, stability, types, args...)
	if !valid {
		n := v.part.(scalarNode)
		n.err = scalarError("date_trunc", "a supported unit and timestamp, timestamptz or interval (zone requires timestamptz)", args)
		v.part = n
	}
	return v
}

func withPGCatalogName[V any](kind tabula.PGType[V], name string) tabula.PGType[V] {
	info := typeInfo(kind)
	out := tabula.CatalogType[V](info.ID.Schema, name, nil)
	if info.ID.Encoder != nil {
		enc := info.ID.Encoder
		out = out.WithEncoder(func(v V) (any, error) { return enc.Encode(v) })
	}
	return out
}

// Timezone converts timestamp to timestamptz and vice versa, or preserves timetz.
func Timezone[V any](zone Expr[string], value Expr[V]) Expr[V] {
	kind := value.kind
	switch {
	case nativeType(typeID(value.kind), "timestamp"):
		kind = withPGCatalogName(kind, "timestamptz")
	case nativeType(typeID(value.kind), "timestamptz"):
		kind = withPGCatalogName(kind, "timestamp")
	}
	stability := expressionImmutable
	if nativeType(typeID(value.kind), "timetz") {
		stability = expressionStable
	}
	v := checkedCall(kind, "timezone", nullStrict, stability, []string{"text", typeID(value.kind).Name}, textOperand(zone.scalarOperand()), value.scalarOperand())
	if !nativeType(typeID(value.kind), "timestamp", "timestamptz", "timetz") {
		n := v.part.(scalarNode)
		n.err = scalarError("timezone", "timestamp, timestamptz or timetz", n.args)
		v.part = n
	}
	return v
}

// Extract returns the selected numeric field.
func Extract[R, V any](result tabula.PGType[R], unit DatePart, value Expr[V]) Expr[R] {
	stability := expressionImmutable
	if nativeType(typeID(value.kind), "timestamptz") {
		stability = expressionStable
	}
	v := checkedCall(result, "extract", nullStrict, stability, []string{"text", typeID(value.kind).Name}, grammarText(unit.sqlName()), value.scalarOperand())
	if !nativeType(typeID(result), "numeric") || !extractUnit(unit, typeID(value.kind)) {
		n := v.part.(scalarNode)
		n.err = scalarError("extract", "numeric result and a supported source/unit pair", n.args)
		v.part = n
	}
	return v
}

func extractUnit(unit DatePart, kind catalogType) bool {
	if unit.sqlName() == "" || !nativeType(kind, "date", "timestamp", "timestamptz", "time", "timetz", "interval") {
		return false
	}
	switch {
	case unit >= TimezoneSeconds:
		return nativeType(kind, "timestamptz", "timetz")
	case nativeType(kind, "time", "timetz"):
		return unit <= Hour || unit == Epoch
	case nativeType(kind, "date"):
		return unit >= Day
	case nativeType(kind, "interval"):
		return !slices.Contains([]DatePart{Week, DOW, ISODOW, DOY, ISOYear}, unit)
	default:
		return true
	}
}

// ToChar formats a native temporal or numeric value.
func ToChar[V any](value Expr[V], format Expr[string]) Expr[string] {
	arg := value.scalarOperand()
	if nativeType(arg.kind, "date") {
		kind := typeID(Timestamptz())
		arg = scalarOperand{part: scalarNode{syntax: scalarCast, name: "date to timestamptz", result: kind,
			args: []scalarOperand{arg}, stability: expressionStable}, kind: kind, nullable: arg.nullable}
	}
	v := checkedCall(Text(), "to_char", nullStrict, expressionStable, []string{arg.kind.Name, "text"}, arg, textOperand(format.scalarOperand()))
	if !nativeType(arg.kind, "timestamp", "timestamptz", "interval", "int4", "int8", "numeric", "float4", "float8") {
		n := v.part.(scalarNode)
		n.err = scalarError("to_char", "a native temporal or numeric formatting overload", n.args)
		v.part = n
	}
	return v
}

// GenRandomUUID generates a non-null UUID as string.
func GenRandomUUID() Expr[string] {
	return GenRandomUUIDAs(tabula.CatalogType[string]("pg_catalog", "uuid", nil))
}

// GenRandomUUIDAs generates a UUID using an explicitly declared result mapping.
func GenRandomUUIDAs[V any](result tabula.PGType[V]) Expr[V] {
	n := scalarNode{name: "gen_random_uuid", nulls: nullNever, stability: expressionVolatile, functions: []string{"pg_catalog.gen_random_uuid()"}}
	if !nativeType(typeID(result), "uuid") {
		n.err = scalarError(n.name, "a pg_catalog.uuid result", nil)
	}
	return scalarResult(result, n)
}

// --- JSON / JSONB ---

func jsonOperator[R any](result tabula.PGType[R], op string, document, operand scalarOperand, rhs string, both bool, nulls scalarNullRule) Expr[R] {
	n := scalarNode{syntax: scalarOperator, name: op, args: []scalarOperand{document, operand}, nulls: nulls}
	valid := nativeType(document.kind, "jsonb") || both && nativeType(document.kind, "json")
	if rhs == "text[]" {
		valid = valid && operand.kind.Element != nil && nativeType(*operand.kind.Element, "text")
	} else {
		valid = valid && nativeType(operand.kind, rhs)
	}
	if !valid {
		n.err = scalarError(op, "the declared JSON document and "+rhs+" operand", n.args)
	}
	return scalarResult(result, n)
}

func jsonResult(document scalarOperand) tabula.PGType[json.RawMessage] {
	if nativeType(document.kind, "json") {
		return scalarJSONKind("json")
	}
	return scalarJSONKind("jsonb")
}

func scalarJSONKind(name string) tabula.PGType[json.RawMessage] {
	return tabula.CatalogType[json.RawMessage]("pg_catalog", name, nil).WithEncoder(func(value json.RawMessage) (any, error) {
		if value == nil {
			return nil, nil
		}
		if !json.Valid(value) {
			return nil, fmt.Errorf("tabula: invalid JSON document")
		}
		return string(value), nil
	})
}

// JSONGet extracts an object member as json/jsonb.
func JSONGet[J any, K ~string](document Expr[J], key Expr[K]) Expr[json.RawMessage] {
	return jsonOperator(jsonResult(document.scalarOperand()), "->", document.scalarOperand(), key.scalarOperand(), "text", true, nullAlways)
}

// JSONGetAt extracts an array element as json/jsonb.
func JSONGetAt[J any](document Expr[J], index Expr[int32]) Expr[json.RawMessage] {
	return jsonOperator(jsonResult(document.scalarOperand()), "->", document.scalarOperand(), index.scalarOperand(), "int4", true, nullAlways)
}

// JSONGetText extracts an object member as text.
func JSONGetText[J any, K ~string](document Expr[J], key Expr[K]) Expr[string] {
	return jsonOperator(Text(), "->>", document.scalarOperand(), key.scalarOperand(), "text", true, nullAlways)
}

// JSONGetTextAt extracts an array element as text.
func JSONGetTextAt[J any](document Expr[J], index Expr[int32]) Expr[string] {
	return jsonOperator(Text(), "->>", document.scalarOperand(), index.scalarOperand(), "int4", true, nullAlways)
}

// JSONGetPath traverses a text-array path, returning nullable json/jsonb.
func JSONGetPath[J any](document Expr[J], path Expr[[]string]) Expr[json.RawMessage] {
	return jsonOperator(jsonResult(document.scalarOperand()), "#>", document.scalarOperand(), path.scalarOperand(), "text[]", true, nullAlways)
}

// JSONGetTextPath traverses a text-array path, returning nullable text.
func JSONGetTextPath[J any](document Expr[J], path Expr[[]string]) Expr[string] {
	return jsonOperator(Text(), "#>>", document.scalarOperand(), path.scalarOperand(), "text[]", true, nullAlways)
}

// JSONHasKey tests for a top-level JSONB key or string array element.
func JSONHasKey[J any, K ~string](document Expr[J], key Expr[K]) Pred {
	return jsonOperator(Bool(), "?", document.scalarOperand(), key.scalarOperand(), "text", false, nullStrict)
}

// JSONContains tests JSONB containment with @>.
func JSONContains[A, B any](a Expr[A], b Expr[B]) Pred {
	return jsonOperator(Bool(), "@>", a.scalarOperand(), b.scalarOperand(), "jsonb", false, nullStrict)
}

// JSONContainedBy tests JSONB containment with <@.
func JSONContainedBy[A, B any](a Expr[A], b Expr[B]) Pred {
	return jsonOperator(Bool(), "<@", a.scalarOperand(), b.scalarOperand(), "jsonb", false, nullStrict)
}

// JSONBCat concatenates JSONB using ||.
func JSONBCat[A, B any](a Expr[A], b Expr[B]) Expr[json.RawMessage] {
	return jsonOperator(scalarJSONKind("jsonb"), "||", a.scalarOperand(), b.scalarOperand(), "jsonb", false, nullStrict)
}

// JSONBDeleteKey deletes a top-level JSONB key.
func JSONBDeleteKey[J any, K ~string](document Expr[J], key Expr[K]) Expr[json.RawMessage] {
	return jsonOperator(scalarJSONKind("jsonb"), "-", document.scalarOperand(), key.scalarOperand(), "text", false, nullStrict)
}

// JSONBDeleteKeys deletes the supplied top-level JSONB keys.
func JSONBDeleteKeys[J any](document Expr[J], keys Expr[[]string]) Expr[json.RawMessage] {
	return jsonOperator(scalarJSONKind("jsonb"), "-", document.scalarOperand(), keys.scalarOperand(), "text[]", false, nullStrict)
}

// JSONBDeleteAt deletes a JSONB array element.
func JSONBDeleteAt[J any](document Expr[J], index Expr[int32]) Expr[json.RawMessage] {
	return jsonOperator(scalarJSONKind("jsonb"), "-", document.scalarOperand(), index.scalarOperand(), "int4", false, nullStrict)
}

// JSONBDeletePath deletes the value at a text-array path.
func JSONBDeletePath[J any](document Expr[J], path Expr[[]string]) Expr[json.RawMessage] {
	return jsonOperator(scalarJSONKind("jsonb"), "#-", document.scalarOperand(), path.scalarOperand(), "text[]", false, nullStrict)
}

// JSONTypeOf returns the native JSON value kind.
func JSONTypeOf[J any](document Expr[J]) Expr[string] {
	name := "jsonb"
	if nativeType(typeID(document.kind), "json") {
		name = "json"
	}
	return checkedCall(Text(), name+"_typeof", nullStrict, expressionImmutable, []string{name}, document.scalarOperand())
}

// JSONMember retains a text key and a heterogeneous value for JSONBuildObject.
type JSONMember struct{ key, value scalarOperand }

// JSONPair declares an object member.
func JSONPair[K ~string, V any](key Expr[K], value Expr[V]) JSONMember {
	return JSONMember{key.scalarOperand(), value.scalarOperand()}
}

// JSONBuildObject selects json_build_object or jsonb_build_object from result.
func JSONBuildObject[R any](result tabula.PGType[R], pairs ...JSONMember) Expr[R] {
	name := typeID(result).Name + "_build_object"
	n := scalarNode{name: name, nulls: nullNever, stability: expressionStable}
	if len(pairs) == 0 {
		n.functions = []string{"pg_catalog." + name + "()"}
	} else {
		n.functions = []string{"pg_catalog." + name + `("any")`}
	}
	valid := nativeType(typeID(result), "json", "jsonb") && len(pairs) <= 50
	for _, pair := range pairs {
		n.args = append(n.args, pair.key, pair.value)
		valid = valid && nativeType(pair.key.kind, "text") && reviewedType(pair.value.kind)
	}
	if !valid {
		n.err = scalarError("JSONBuildObject", "json/jsonb result and at most 50 text-key/reviewed-value pairs", n.args)
	}
	return scalarResult(result, n)
}

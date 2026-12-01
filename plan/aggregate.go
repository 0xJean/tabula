package plan

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/0xJean/tabula"
)

// aggregateCall represents one PostgreSQL aggregate invocation and its optional
// DISTINCT, ORDER BY, and FILTER modifiers.
type aggregateCall struct {
	fn          string
	args        []scalarOperand
	result      catalogType
	star, valid bool
	distinct    bool
	order       []RowTerm
	filter      *Pred
	err         error
}

func (a aggregateCall) nullableAfterJoin(map[*occurrence]bool) bool { return a.fn != "count" }

func (a aggregateCall) expressionTraits() expressionTraits {
	t := expressionTraits{
		identity:  "aggregate/" + a.fn + "/" + a.result.Qualified() + "/" + strconv.FormatBool(a.star) + "/" + strconv.FormatBool(a.distinct),
		aggregate: true,
	}
	// JSON's polymorphic conversion is catalog-STABLE. An unspecified input
	// order also cannot establish a reproducible result cursor.
	if a.fn == "json_agg" || a.fn == "jsonb_agg" || (a.fn == "string_agg" || a.fn == "array_agg") && len(a.order) == 0 {
		t.stability = expressionStable
	}
	for _, arg := range a.args {
		t.children = append(t.children, arg.part)
		t.identity += "/" + arg.kind.Qualified()
	}
	for _, order := range a.order {
		t.children = append(t.children, order.orderValue().part)
		t.identity += "/order/" + strconv.FormatBool(order.desc) + "/" + strconv.FormatBool(order.nullsFirst())
	}
	if a.filter != nil {
		t.identity += "/filter"
		t.children = append(t.children, a.filter.part)
	}
	return t
}

// CountAll counts all rows, including those with NULL values.
func CountAll() Expr[int64] {
	return Expr[int64]{aggregateCall{fn: "count", star: true, valid: true, result: typeID(Int8())}, Int8(), false}
}

// CountOf counts non-null values of the input expression.
func CountOf[V any](f Expr[V]) Expr[int64] {
	return Expr[int64]{aggregateCall{fn: "count", args: []scalarOperand{f.scalarOperand()}, valid: f.part != nil, result: typeID(Int8())}, Int8(), false}
}

// CountDistinct counts distinct non-NULL values using their native equality.
func CountDistinct[V any](value Expr[V]) Expr[int64] { return DistinctInputs(CountOf(value)) }

// MinOf computes the minimum of an expression. Empty or all-NULL input yields NULL.
func MinOf[V any](f Expr[V]) Expr[V] {
	return Expr[V]{aggregateCall{fn: "min", args: []scalarOperand{f.scalarOperand()}, valid: f.part != nil, result: typeID(f.kind)}, f.kind, true}
}

// MaxOf computes the maximum of an expression, with the same NULL contract as MinOf.
func MaxOf[V any](f Expr[V]) Expr[V] {
	return Expr[V]{aggregateCall{fn: "max", args: []scalarOperand{f.scalarOperand()}, valid: f.part != nil, result: typeID(f.kind)}, f.kind, true}
}

// SumOf sums a numeric or interval expression with its exact PostgreSQL result type.
func SumOf[V, R any](f Expr[V], result tabula.PGType[R]) Expr[R] {
	return numericAggregate("sum", f, result)
}

// AvgOf averages a numeric or interval expression with its exact PostgreSQL result type.
func AvgOf[V, R any](f Expr[V], result tabula.PGType[R]) Expr[R] {
	return numericAggregate("avg", f, result)
}

func numericAggregate[V, R any](fn string, f Expr[V], result tabula.PGType[R]) Expr[R] {
	name := typeID(f.kind).Name
	var want string
	switch name {
	case "int2", "int4":
		want = "int8"
		if fn == "avg" {
			want = "numeric"
		}
	case "int8", "numeric":
		want = "numeric"
	case "float4", "float8":
		want = name
		if fn == "avg" {
			want = "float8"
		}
	case "interval":
		want = "interval"
	}
	valid := f.part != nil && want != "" && typeID(f.kind).Schema == "pg_catalog" && typeID(result).Schema == "pg_catalog" && typeID(result).Name == want
	return Expr[R]{aggregateCall{fn: fn, args: []scalarOperand{f.scalarOperand()}, valid: valid, result: typeID(result)}, result, true}
}

// FilterWhere applies SQL FILTER to one aggregate.
func FilterWhere[V any](aggregate Expr[V], condition Pred) Expr[V] {
	a := modifiedAggregate(aggregate.part)
	if a.filter != nil {
		a.err = fmt.Errorf("tabula: duplicate aggregate FILTER")
	}
	a.filter = &condition
	aggregate.part = a
	return aggregate
}

// DistinctInputs removes duplicate argument tuples before aggregation.
func DistinctInputs[V any](aggregate Expr[V]) Expr[V] {
	a := modifiedAggregate(aggregate.part)
	if a.distinct {
		a.err = fmt.Errorf("tabula: duplicate aggregate DISTINCT")
	}
	a.distinct = true
	aggregate.part = a
	return aggregate
}

// AggregateOrder declares input order for string, array or JSON aggregation.
func AggregateOrder[V any](aggregate Expr[V], first RowTerm, rest ...RowTerm) Expr[V] {
	a := modifiedAggregate(aggregate.part)
	if len(a.order) != 0 {
		a.err = fmt.Errorf("tabula: duplicate aggregate ORDER BY")
	}
	a.order = slices.Concat([]RowTerm{first}, rest)
	aggregate.part = a
	return aggregate
}

func modifiedAggregate(part expressionPart) aggregateCall {
	a, ok := part.(aggregateCall)
	if !ok {
		return aggregateCall{err: fmt.Errorf("tabula: aggregate modifier requires a single aggregate root")}
	}
	return a
}

// StringAgg concatenates non-NULL text values with the bound text delimiter.
func StringAgg[A, B ~string](value Expr[A], delimiter Expr[B]) Expr[string] {
	return newAggregate("string_agg", Text(), value.scalarOperand(), delimiter.scalarOperand())
}

// ArrayAgg collects non-NULL scalar elements using the declared array codec.
func ArrayAgg[V any](element Expr[V]) Expr[[]V] {
	if typeID(element.kind).GoType == nil || typeID(element.kind).Element != nil {
		return Expr[[]V]{part: aggregateCall{err: fmt.Errorf("tabula: ArrayAgg needs a declared scalar element")}}
	}
	return ArrayAggAs(ArrayOf(element.kind), element)
}

// ArrayAggAs collects scalar elements into the exact declared array type.
func ArrayAggAs[R, V any](result tabula.PGType[R], element Expr[V]) Expr[R] {
	return newAggregate("array_agg", result, element.scalarOperand())
}

// JSONAgg collects typed values into a declared json or jsonb result codec.
func JSONAgg[R, V any](result tabula.PGType[R], value Expr[V]) Expr[R] {
	fn := "json_agg"
	if typeID(result).Name == "jsonb" {
		fn = "jsonb_agg"
	}
	return newAggregate(fn, result, value.scalarOperand())
}

// JSONBAgg is JSONAgg restricted to a declared pg_catalog.jsonb result.
func JSONBAgg[R, V any](result tabula.PGType[R], value Expr[V]) Expr[R] {
	return newAggregate("jsonb_agg", result, value.scalarOperand())
}

// BoolOr reports whether any non-NULL input is true.
func BoolOr(value Pred) Expr[bool] { return newAggregate("bool_or", Bool(), value.scalarOperand()) }

// BoolAnd reports whether every non-NULL input is true.
func BoolAnd(value Pred) Expr[bool] { return newAggregate("bool_and", Bool(), value.scalarOperand()) }

func newAggregate[R any](fn string, result tabula.PGType[R], args ...scalarOperand) Expr[R] {
	return Expr[R]{aggregateCall{fn: fn, args: args, result: typeID(result), valid: true}, result, true}
}

func (a aggregateCall) validate(outer map[*occurrence]bool) error {
	return a.validatePhase(outer, false)
}

func (a aggregateCall) validatePhase(outer map[*occurrence]bool, window bool) error {
	if a.err != nil {
		return a.err
	}
	if !a.valid || a.result.GoType == nil {
		return fmt.Errorf("tabula: invalid field or PostgreSQL overload for %s", a.fn)
	}
	if window && (a.distinct || len(a.order) != 0) {
		return fmt.Errorf("tabula: window aggregates cannot use DISTINCT or aggregate-local ORDER BY")
	}
	var argumentVisitor func(expressionPart) error
	if window {
		argumentVisitor = func(expressionPart) error { return nil }
	}
	for _, arg := range a.args {
		if arg.kind.GoType == nil {
			return fmt.Errorf("tabula: %s requires declared arguments", a.fn)
		}
		if err := checkRowExpr(arg.part, argumentVisitor); err != nil {
			return err
		}
	}
	if a.distinct {
		if a.star {
			return fmt.Errorf("tabula: DISTINCT requires non-star aggregate arguments")
		}
		for _, arg := range a.args {
			if !resultComparable(arg.kind) {
				return fmt.Errorf("tabula: DISTINCT aggregate requires comparable arguments, got %s", arg.kind.Qualified())
			}
		}
	}
	if len(a.order) > 0 && a.fn != "string_agg" && a.fn != "array_agg" && a.fn != "json_agg" && a.fn != "jsonb_agg" {
		return fmt.Errorf("tabula: aggregate ORDER BY requires an order-sensitive aggregate")
	}
	for _, term := range a.order {
		v := term.orderValue()
		if err := checkRowExpr(v.part, nil); err != nil {
			return err
		}
		if !resultComparable(v.kind) {
			return fmt.Errorf("tabula: aggregate order requires a comparable type")
		}
		if a.distinct && !slices.ContainsFunc(a.args, func(arg scalarOperand) bool { return sameExpression(arg.part, v.part) }) {
			return fmt.Errorf("tabula: DISTINCT aggregate ORDER BY must use its arguments")
		}
	}
	if a.filter != nil {
		if err := checkRowBool(*a.filter); err != nil {
			return err
		}
		if err := checkRowExpr(a.filter.part, argumentVisitor); err != nil {
			return err
		}
	}
	return a.checkSignature(outer)
}

func (a aggregateCall) checkSignature(outer map[*occurrence]bool) error {
	valid := true
	switch a.fn {
	case "string_agg":
		valid = len(a.args) == 2 && sameSQLType(a.args[0].kind, typeID(Text())) && sameSQLType(a.args[1].kind, typeID(Text()))
	case "bool_or", "bool_and":
		valid = len(a.args) == 1 && sameSQLType(a.args[0].kind, typeID(Bool()))
	case "array_agg":
		valid = len(a.args) == 1 && a.result.Element != nil && sameSQLType(*a.result.Element, a.args[0].kind) && a.result.Element.GoType == a.args[0].kind.GoType && arrayAggregateElement(a.args[0].kind)
		if valid && a.args[0].nullableWith(outer) {
			valid = a.result.GoType.Kind() == reflect.Slice && a.result.GoType.Elem().Kind() == reflect.Pointer && a.result.GoType.Elem().Elem() == a.args[0].kind.GoType
			if !valid {
				return fmt.Errorf("tabula: array_agg nullable input requires an array-of-nullable result codec")
			}
		}
	case "json_agg", "jsonb_agg":
		valid = len(a.args) == 1 && a.result.Schema == "pg_catalog" && a.result.Name == strings.TrimSuffix(a.fn, "_agg") && aggregateJSONInput(a.args[0].kind)
	case "min", "max":
		valid = len(a.args) == 1 && minMaxSupported(a.args[0].kind)
	}
	if !valid {
		return fmt.Errorf("tabula: invalid PostgreSQL argument or result type for %s", a.fn)
	}
	return nil
}

func minMaxSupported(t catalogType) bool {
	if t.Element != nil {
		return resultComparable(t)
	}
	return nativeType(t, "bpchar", "date", "float4", "float8", "inet", "int2", "int4", "int8",
		"interval", "money", "numeric", "oid", "pg_lsn", "text", "tid", "time", "timestamp", "timestamptz", "timetz", "xid8")
}

func arrayAggregateElement(t catalogType) bool {
	return nativeType(t, "bool", "int2", "int4", "int8", "oid", "float4", "float8", "text", "varchar", "bpchar")
}

func aggregateJSONInput(t catalogType) bool {
	if t.Element != nil {
		return aggregateJSONInput(*t.Element)
	}
	return resultComparable(t) || nativeType(t, "json")
}

func (a aggregateCall) render(c *typedCompiler) (string, error) { return a.renderCall(c, false) }

func (a aggregateCall) renderCall(c *typedCompiler, window bool) (string, error) {
	if err := a.validatePhase(nil, window); err != nil {
		return "", err
	}
	parts := make([]string, len(a.args))
	for i, arg := range a.args {
		part, err := arg.part.render(c)
		if err != nil {
			return "", err
		}
		parts[i] = part
	}
	args := strings.Join(parts, ", ")
	if a.star {
		args = "*"
	}
	if a.distinct {
		args = "DISTINCT " + args
	}
	if len(a.order) > 0 {
		order, err := (&rowOrdering{terms: a.order}).orderSQL(c)
		if err != nil {
			return "", err
		}
		args += order
	}
	query := "pg_catalog." + a.fn + "(" + args + ")"
	if a.filter != nil {
		filter, err := renderRowPredicate(c, *a.filter)
		if err != nil {
			return "", err
		}
		query += " FILTER (WHERE " + filter + ")"
	}
	c.requireNative(a.signature())
	return query, nil
}

func (a aggregateCall) signature() string {
	args := make([]string, len(a.args))
	for i, arg := range a.args {
		args[i] = arg.kind.Qualified()
	}
	switch a.fn {
	case "count":
		if !a.star {
			args = []string{`"any"`}
		}
	case "array_agg":
		args = []string{"anynonarray"}
	case "json_agg", "jsonb_agg":
		args = []string{"anyelement"}
	case "min", "max":
		if len(a.args) == 1 && a.args[0].kind.Element != nil {
			args = []string{"anyarray"}
		}
	}
	return "pg_catalog." + a.fn + "(" + strings.Join(args, ",") + ")"
}

// --- Grouping & Comparability ---

// resultComparable admits only closed native equality and ordering families.
func resultComparable(t catalogType) bool {
	if t.Element != nil {
		return resultComparable(*t.Element)
	}
	return nativeType(t, "bool", "int2", "int4", "int8", "oid", "float4", "float8", "numeric",
		"text", "varchar", "bpchar", "bytea", "uuid", "date", "time", "timetz",
		"timestamp", "timestamptz", "interval", "jsonb", "inet", "cidr", "macaddr", "macaddr8")
}

func groupOrderComparable(v scalarOperand) bool {
	if f, ok := v.part.(*fieldRef); ok {
		return f != nil && f.kind.GoType != nil
	}
	return resultComparable(v.kind)
}

func checkGroupKeys(groups []scalarOperand, sources map[*occurrence]bool) error {
	for i, group := range groups {
		if !groupOrderComparable(group) {
			return fmt.Errorf("tabula: GROUP BY operand %d requires a comparable native type, got %s", i+1, group.kind.Qualified())
		}
		if err := checkRowExpr(group.part, nil); err != nil {
			return fmt.Errorf("tabula: GROUP BY operand %d: %w", i+1, err)
		}
		if err := walkExpr(group.part, func(p expressionPart, _ expressionTraits) error {
			if f, ok := p.(*fieldRef); ok {
				if _, present := sources[f.source]; !present {
					return fmt.Errorf("tabula: expression field is outside its relation scope")
				}
			}
			return nil
		}); err != nil {
			return err
		}
		for _, earlier := range groups[:i] {
			if sameExpression(earlier.part, group.part) {
				return fmt.Errorf("tabula: duplicate GROUP BY expression")
			}
		}
	}
	return nil
}

func groupDetermined(p expressionPart, groups []scalarOperand) error {
	if slices.ContainsFunc(groups, func(g scalarOperand) bool { return sameExpression(g.part, p) }) {
		return nil
	}
	t, ok := expressionStructure(p)
	if !ok {
		return fmt.Errorf("tabula: unsupported or undeclared row expression")
	}
	if t.aggregate {
		return nil
	}
	if _, ok := p.(queryResultRef); ok {
		return fmt.Errorf("tabula: ungrouped exported result field")
	}
	if f, ok := p.(*fieldRef); ok {
		return fmt.Errorf("tabula: ungrouped field %q on occurrence %q", f.name, f.source.alias)
	}
	for _, child := range t.children {
		if err := groupDetermined(child, groups); err != nil {
			return err
		}
	}
	return nil
}

func groupingExpressions(project []Projection, having []Pred, order []RowTerm, groups []scalarOperand) (bool, error) {
	parts := make([]expressionPart, 0, len(project)+len(having)+len(order))
	for _, p := range project {
		parts = append(parts, p.part)
	}
	for _, p := range having {
		if err := checkRowExpr(p.part, func(expressionPart) error { return nil }); err != nil {
			return false, err
		}
		parts = append(parts, p.part)
	}
	for _, term := range order {
		parts = append(parts, term.orderValue().part)
	}
	aggregate := len(groups) > 0 || len(having) > 0 || slices.ContainsFunc(parts, hasAggregate)
	for _, part := range parts {
		if err := checkResultExpr(part, func(expressionPart) error { return nil }); err != nil {
			return false, err
		}
		if aggregate {
			if err := groupDetermined(part, groups); err != nil {
				return false, err
			}
		}
	}
	return aggregate, nil
}

func stableGroupValue(part expressionPart, keys []scalarOperand, exact bool) bool {
	for _, key := range keys {
		if sameExpression(part, key.part) {
			_, fixed := key.part.(*typedInput)
			return !exact || fixed || readOrderDeterminesValue(key.kind)
		}
	}
	traits, ok := expressionStructure(part)
	if !ok {
		return false
	}
	if traits.aggregate {
		return true
	}
	exact = true
	switch v := part.(type) {
	case rowNull, rowBoolTest, membership:
		exact = false
	case comparison:
		exact = v.op == "LIKE" || v.op == "ILIKE"
	}
	for _, child := range traits.children {
		if !stableGroupValue(child, keys, exact) {
			return false
		}
	}
	return true
}

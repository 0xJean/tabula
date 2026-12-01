package plan

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/0xJean/tabula"
)

// WriteStatement is a sealed declaration of a mutation. It does not execute SQL.
// A write plan checks its physical targets and registers all permitted forms.
type WriteStatement interface{ writeNode() statementNode }

// ResultStatement is a sealed declaration of a statement producing rows.
// A returning plan requires an actual write effect, even when its outer command
// is SELECT. A read declaration cannot obtain write authority through this type.
type ResultStatement interface{ resultNode() statementNode }

// The source walk precedes rendering: every block shares the final parameter
// layout, including a possible scope slot. No child can silently allocate its
// own $1 or omit an unreferenced modifying common table from its effect record.
type statementNode interface {
	statementSources() ([]rowSource, error)
	renderStatement(*statementContext) (statementResult, error)
}

type statementContext struct {
	compiler *typedCompiler
	block    *queryBlock
	position statementPosition
	// A nil output denotes an intermediate result without a Go decoder.
	output  *outputLayout
	indexes []int
}

type statementPosition uint8

const (
	statementRoot statementPosition = iota
	statementDerived
	statementScalar
	statementSetArm
	statementCommonTable
	statementRecursiveStep
)

type statementResult struct {
	sql     string
	fields  []queryResultField
	keys    []queryResultKey
	shape   tabula.StatementShape
	effects statementEffects
}

// Identity tokens are deliberately nonzero-sized. Two independent exports or
// effect declarations must never compare equal because of zero-sized addresses.
type queryFieldIdentity struct{ _ byte }

type queryResultField struct {
	id      *queryFieldIdentity
	name    string
	value   scalarOperand
	secret  bool
	origins []physicalColumn
	// Logical result evidence is separate from expression dependencies. A cast
	// cannot simultaneously claim the physical origin of its operand.
	lineage tabula.ResultLineage
	// Stored values may be read twice within one result row. Stability still
	// records their provenance and is not upgraded by materialization.
	stored    bool
	stability expressionStability
	proof     queryValueProof
}

type queryResultKey struct {
	fields      []*queryFieldIdentity
	keys        []tabula.KeyRequirement
	comparisons []tabula.ComparisonRequirement
}

func cloneQueryFields(fields []queryResultField) []queryResultField {
	out := slices.Clone(fields)
	for i := range out {
		out[i].origins = slices.Clone(out[i].origins)
		out[i].proof = out[i].proof.frozen()
	}
	return out
}

func cloneQueryKeys(keys []queryResultKey) []queryResultKey {
	out := slices.Clone(keys)
	for i := range out {
		out[i].fields = slices.Clone(out[i].fields)
		out[i].keys = appendKeyRequirements(nil, out[i].keys...)
		out[i].comparisons = slices.Clone(out[i].comparisons)
	}
	return out
}

func (r statementResult) frozen() statementResult {
	r.fields = cloneQueryFields(r.fields)
	r.keys = cloneQueryKeys(r.keys)
	r.shape = cloneShape(r.shape)
	r.effects = r.effects.Clone()
	return r
}

// AtExpr supplies one cursor component using the expression's declared codec.
// Its expression must match the corresponding projected order term.
func AtExpr[V any](expr Expr[V], value V) CursorValue {
	b := bindCatalogValue(typeID(expr.kind), nil, value)
	return CursorValue{expr: expr.scalarOperand(), value: b.value, err: b.err}
}

// NullAtExpr supplies a SQL NULL boundary for a nullable order expression.
func NullAtExpr[V any](expr Expr[V]) CursorValue { return CursorValue{expr: expr.scalarOperand()} }

func (v CursorValue) operand() scalarOperand {
	if f := v.field; f != nil {
		return scalarOperand{f, f.kind, f.nullable}
	}
	return v.expr
}

func (o *rowOrdering) termNullable(i int) bool {
	if o.nullable != nil {
		return o.nullable[i]
	}
	return o.terms[i].orderValue().nullable
}

// prepareOrderCursor stores descriptor indexes, not SELECT ordinals. Partial
// table projections can reorder columns without changing the decoded struct.
func prepareOrderCursor(o *rowOrdering, projection []Projection, outer map[*occurrence]bool) error {
	o.cursors = nil
	o.projectionIndexes = nil
	o.nullable = nil
	names := make(map[string]bool, len(o.terms))
	for i, term := range o.terms {
		v := term.orderValue()
		if !repeatableExpression(v.part) {
			return fmt.Errorf("tabula: keyset order requires repeatable expressions")
		}
		index := -1
		for _, projected := range projection {
			if sameExpression(v.part, projected.part) {
				index = projected.index
				break
			}
		}
		if index < 0 {
			return fmt.Errorf("tabula: keyset order expression %d must be projected", i+1)
		}
		name := "@after.expr." + strconv.Itoa(i+1)
		if f, ok := v.part.(*fieldRef); ok {
			name = "@after." + f.name
		}
		for names[name] {
			name += "." + strconv.Itoa(i+1)
		}
		names[name] = true
		o.cursors = append(o.cursors, &typedInput{name: name, kind: v.kind})
		o.projectionIndexes = append(o.projectionIndexes, index)
		o.nullable = append(o.nullable, v.nullableWith(outer))
	}
	return nil
}

func cursorForOrder(o *rowOrdering, values []CursorValue) (RowCursor, error) {
	if o == nil || len(values) != len(o.terms) || len(o.cursors) != len(o.terms) || len(o.terms) == 0 {
		return RowCursor{}, fmt.Errorf("tabula: unknown keyset order or incorrect cursor arity")
	}
	bindings := make([]Binding, len(values))
	for i, v := range values {
		if v.err != nil {
			return RowCursor{}, fmt.Errorf("tabula: encode cursor component %d: %w", i+1, v.err)
		}
		want, got := o.terms[i].orderValue(), v.operand()
		if !sameExpression(want.part, got.part) || !sameSQLType(want.kind, got.kind) || want.kind.GoType != got.kind.GoType || want.kind.Encoder != got.kind.Encoder || isNilBound(v.value) && !o.termNullable(i) {
			return RowCursor{}, fmt.Errorf("tabula: incompatible cursor component %d", i+1)
		}
		bindings[i] = Binding{input: o.cursors[i], value: v.value}
	}
	return RowCursor{o, bindings}, nil
}

func cursorFromRow[T, S any](owner *descriptor[T, S], o *rowOrdering, row T) (RowCursor, error) {
	if owner == nil || o == nil || len(o.projectionIndexes) != len(o.terms) {
		return RowCursor{}, fmt.Errorf("tabula: unknown keyset order")
	}
	values := make([]CursorValue, len(o.terms))
	for i, index := range o.projectionIndexes {
		kind := o.terms[i].orderValue().kind
		value := reflect.ValueOf(owner.Columns[index].Field(&row)).Elem()
		if value.Type() != kind.GoType && value.Kind() == reflect.Pointer {
			if value.IsNil() {
				values[i] = CursorValue{expr: o.terms[i].orderValue()}
				continue
			}
			value = value.Elem()
		}
		if value.Type() != kind.GoType {
			return RowCursor{}, fmt.Errorf("tabula: cursor result codec mismatch at component %d", i+1)
		}
		b := bindCatalogValue(kind, nil, value.Interface())
		values[i] = CursorValue{expr: o.terms[i].orderValue(), value: b.value, err: b.err}
	}
	return cursorForOrder(o, values)
}

// Distinct removes duplicates of the complete projection. ORDER BY must use
// projected expressions. It cannot be combined with DistinctOn or row locks.
func (q ReadSelect) Distinct() ReadSelect {
	if q.distinct {
		q.clauseErr = fmt.Errorf("tabula: duplicate DISTINCT declaration")
	}
	q.distinct = true
	return q
}

// DistinctOn selects one representative per expression tuple. OrderBy must
// start with those keys and establish a stable total winner order in each group.
// Joined winners conservatively require every occurrence's complete key.
func (q ReadSelect) DistinctOn(first Scalar, rest ...Scalar) ReadSelect {
	if len(q.distinctOn) > 0 {
		q.clauseErr = fmt.Errorf("tabula: duplicate DISTINCT ON declaration")
	}
	q.distinctOn = make([]scalarOperand, 0, 1+len(rest))
	for _, value := range slices.Concat([]Scalar{first}, rest) {
		if isNilBound(value) {
			q.clauseErr = fmt.Errorf("tabula: DISTINCT ON needs declared expressions")
			continue
		}
		q.distinctOn = append(q.distinctOn, value.scalarOperand())
	}
	return q
}

func (q ReadSelect) checkDistinct(groups []scalarOperand, aggregate bool, sources []rowSource) error {
	if q.clauseErr != nil {
		return q.clauseErr
	}
	if q.distinct && len(q.distinctOn) > 0 {
		return fmt.Errorf("tabula: DISTINCT and DISTINCT ON cannot be combined")
	}
	if q.distinct {
		for _, projection := range q.project {
			if !projectionComparable(projection) {
				return fmt.Errorf("tabula: DISTINCT requires comparable projected types")
			}
		}
		for _, term := range q.order {
			if !slices.ContainsFunc(q.project, func(p Projection) bool { return sameExpression(p.part, term.orderValue().part) }) {
				return fmt.Errorf("tabula: DISTINCT order expressions must be projected")
			}
		}
	}
	if len(q.distinctOn) == 0 {
		return nil
	}
	if len(q.order) < len(q.distinctOn) {
		return fmt.Errorf("tabula: DISTINCT ON requires a leading winner order")
	}
	for i, key := range q.distinctOn {
		if !resultComparable(key.kind) || !repeatableExpression(key.part) {
			return fmt.Errorf("tabula: DISTINCT ON keys require repeatable comparable expressions")
		}
		if err := checkRowExpr(key.part, func(expressionPart) error { return nil }); err != nil {
			return err
		}
		if aggregate {
			if err := groupDetermined(key.part, groups); err != nil {
				return err
			}
		}
		for _, earlier := range q.distinctOn[:i] {
			if sameExpression(key.part, earlier.part) {
				return fmt.Errorf("tabula: duplicate DISTINCT ON key")
			}
		}
		if !orderIncludes(q.order[:len(q.distinctOn)], key.part) {
			return fmt.Errorf("tabula: DISTINCT ON requires an equivalent leading winner order")
		}
	}
	for _, term := range q.order {
		if err := validateOrderTerm(term); err != nil {
			return err
		}
		if !repeatableExpression(term.orderValue().part) {
			return fmt.Errorf("tabula: DISTINCT ON winner order must be repeatable")
		}
	}
	if aggregate {
		for _, group := range groups {
			if !orderIncludes(q.order, group.part) {
				return fmt.Errorf("tabula: DISTINCT ON winner order requires the complete group key")
			}
		}
		return nil
	}
	for _, src := range sources {
		if len(src.keys) == 0 {
			return fmt.Errorf("tabula: DISTINCT ON winner requires a declared source key")
		}
		for _, key := range src.keys {
			if !slices.ContainsFunc(q.order, func(term RowTerm) bool {
				f, ok := term.orderValue().part.(*fieldRef)
				return ok && f.source == src.rel && f.name == key
			}) {
				return fmt.Errorf("tabula: DISTINCT ON winner order needs the complete key of occurrence %q", src.rel.alias)
			}
		}
	}
	return nil
}

func projectionComparable(p Projection) bool { return resultComparable(p.kind) }

func (q ReadSelect) distinctSQL(c *typedCompiler) (string, error) {
	if q.distinct {
		return "DISTINCT ", nil
	}
	if len(q.distinctOn) == 0 {
		return "", nil
	}
	parts := make([]string, len(q.distinctOn))
	for i, key := range q.distinctOn {
		part, err := key.part.render(c)
		if err != nil {
			return "", err
		}
		parts[i] = part
	}
	return "DISTINCT ON (" + strings.Join(parts, ", ") + ") ", nil
}

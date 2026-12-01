package plan

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/0xJean/tabula"
)

// ReadSource identifies a physical or query-result occurrence in a SELECT.
type ReadSource interface {
	readSource() (rowSource, error)
}

func (r Rel[T]) readSource() (rowSource, error) {
	if r.rows == nil {
		return rowSource{}, fmt.Errorf("tabula: undeclared read source")
	}
	return r.rows()
}

func (r RowSource[T, S]) readSource() (rowSource, error) {
	if r.owner == nil || r.rel == nil {
		return rowSource{}, fmt.Errorf("tabula: undeclared row source")
	}
	return r.rowSource, nil
}

// GroupField is a sealed grouping expression. Pass field.Expr(), field.Column(),
// or a computed expression.
type GroupField interface{ groupOperand() scalarOperand }

func (e Expr[V]) groupOperand() scalarOperand { return e.scalarOperand() }
func (c RowColumn) groupOperand() scalarOperand {
	if c.ref != nil {
		return scalarOperand{c.ref, c.ref.kind, c.ref.nullable}
	}
	return scalarOperand{}
}

type readJoin struct {
	kind   string
	source ReadSource
	on     Pred
}

// FirstMode declares how a read plan may select its first result.
type FirstMode uint8

const (
	FirstDisabled FirstMode = iota
	OrderedFirst
	UnorderedFirst
)

// ReadForms registers a bounded read for exact or first-row selection.
type ReadForms struct {
	Exact bool
	First FirstMode
}

type singleRead struct {
	ReadForms
	take      *typedInput
	unbounded bool
}

func newSingleRead(forms ReadForms, ordered, unbounded bool) (singleRead, error) {
	switch forms.First {
	case FirstDisabled:
	case OrderedFirst:
		if !ordered {
			return singleRead{}, errors.New("tabula: OrderedFirst requires a declared order")
		}
	case UnorderedFirst:
		if ordered {
			return singleRead{}, errors.New("tabula: UnorderedFirst requires an unordered read")
		}
	default:
		return singleRead{}, errors.New("tabula: unknown first-row mode")
	}
	s := singleRead{ReadForms: forms, unbounded: unbounded}
	if forms.Exact || forms.First != FirstDisabled {
		s.take = Input("@take", Int8()).input
	}
	return s, nil
}

func (s singleRead) form() string {
	switch {
	case s.Exact && s.First != FirstDisabled:
		return "single_first"
	case s.Exact:
		return "single"
	default:
		return "firstrow"
	}
}

func renderSingleLimit(c *typedCompiler, take *typedInput) (string, error) {
	if take == nil {
		return "", nil
	}
	slot, err := take.render(c)
	return " LIMIT " + slot, err
}

// ReadListSpec adds a finite list family to an explicit read. Budget covers
// every fixed, bounded and list shape, across all filters and scopes.
type ReadListSpec struct {
	Optional   []RowPredicate
	Orders     []RowOrder
	Pages      RowPages
	Forms      ReadForms
	ExactCount bool
	WithExists bool
	Budget     int
}

// ReadSelect is an immutable declaration of one explicit SELECT. Each method
// returns a new value. DefineRead freezes its SQL and verification metadata.
type ReadSelect struct {
	project       []Projection
	from          ReadSource
	joins         []readJoin
	where, having []Pred
	group         []GroupField
	order         []RowTerm
	lock          RowLock
	locks         []RowLock
	tables        []CommonTable
	set           *querySet
	limit         *queryLimit
	unscoped      bool
	forms         ReadForms
	distinct      bool
	distinctOn    []scalarOperand
	clauseErr     error
	list          *ReadListSpec
	listRepeated  bool
}

// Select projects expressions into a final output view or intermediate exports.
func Select(fields ...Projection) ReadSelect { return ReadSelect{project: slices.Clone(fields)} }

// From names the first physical or query-result occurrence.
func (q ReadSelect) From(source ReadSource) ReadSelect { q.from = source; return q }

// InnerJoin adds matching rows from an explicitly named right occurrence.
func (q ReadSelect) InnerJoin(right ReadSource, on Pred) ReadSelect {
	q.joins = append(slices.Clip(q.joins), readJoin{"INNER JOIN", right, on})
	return q
}

// LeftJoin preserves left rows when the right occurrence has no visible match.
func (q ReadSelect) LeftJoin(right ReadSource, on Pred) ReadSelect {
	q.joins = append(slices.Clip(q.joins), readJoin{"LEFT JOIN", right, on})
	return q
}

// CrossJoin returns the product of the visible rows of both sides.
func (q ReadSelect) CrossJoin(right ReadSource) ReadSelect {
	q.joins = append(slices.Clip(q.joins), readJoin{kind: "CROSS JOIN", source: right})
	return q
}

// InnerLateral joins a result whose Outer references see preceding inputs only.
func (q ReadSelect) InnerLateral(source QuerySource, on Pred) ReadSelect {
	q.joins = append(slices.Clip(q.joins), readJoin{"INNER JOIN LATERAL", source, on})
	return q
}

// LeftLateral preserves left rows and makes an empty right result nullable.
func (q ReadSelect) LeftLateral(source QuerySource, on Pred) ReadSelect {
	q.joins = append(slices.Clip(q.joins), readJoin{"LEFT JOIN LATERAL", source, on})
	return q
}

// CrossLateral declares an explicit lateral product.
func (q ReadSelect) CrossLateral(source QuerySource) ReadSelect {
	q.joins = append(slices.Clip(q.joins), readJoin{kind: "CROSS JOIN LATERAL", source: source})
	return q
}

// Where restricts rows before grouping. Multiple terms combine with AND.
func (q ReadSelect) Where(terms ...Pred) ReadSelect {
	q.where = slices.Concat(q.where, terms)
	return q
}

// GroupBy groups rows by declared typed expressions.
func (q ReadSelect) GroupBy(fields ...GroupField) ReadSelect {
	q.group = slices.Concat(q.group, fields)
	return q
}

// Having filters aggregate groups after grouping.
func (q ReadSelect) Having(terms ...Pred) ReadSelect {
	q.having = slices.Concat(q.having, terms)
	return q
}

// OrderBy declares the typed ordering expressions of this result.
func (q ReadSelect) OrderBy(terms ...RowTerm) ReadSelect {
	q.order = slices.Concat(q.order, terms)
	return q
}

// With attaches common-table declarations in lexical dependency order.
func (q ReadSelect) With(tables ...CommonTable) ReadSelect {
	q.tables = slices.Concat(q.tables, tables)
	return q
}

// WithForms selects the permitted bounded single-row reads.
func (q ReadSelect) WithForms(forms ReadForms) ReadSelect { q.forms = forms; return q }

// WithList adds separately selectable pages, optional filters, exact count and
// existence checks.
func (q ReadSelect) WithList(spec ReadListSpec) ReadSelect {
	q.listRepeated = q.list != nil
	spec.Optional = slices.Clone(spec.Optional)
	spec.Orders = slices.Clone(spec.Orders)
	for i := range spec.Orders {
		spec.Orders[i].Terms = slices.Clone(spec.Orders[i].Terms)
	}
	q.list = &spec
	return q
}

// Lock applies a row lock to one eligible occurrence of an ungrouped read.
func (q ReadSelect) Lock(lock RowLock) ReadSelect {
	q.lock = lock
	q.locks = nil
	return q
}

// AllowUnscoped also registers the form that omits column-scope predicates.
func (q ReadSelect) AllowUnscoped() ReadSelect { q.unscoped = true; return q }

// Distinct removes duplicates of the complete projection.
func (q ReadSelect) Distinct() ReadSelect {
	if q.distinct {
		q.clauseErr = fmt.Errorf("tabula: duplicate DISTINCT declaration")
	}
	q.distinct = true
	return q
}

// DistinctOn selects one representative per expression tuple.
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

type queryLimit struct {
	input   *typedInput
	ceiling int64
}

// Take bounds rows with an internal parameter. Negative bounds fail definition.
func (q ReadSelect) Take(n int64) ReadSelect {
	input := &typedInput{name: "@take", kind: typeID(Int8()), fixed: new(n)}
	q.limit = &queryLimit{input, n}
	return q
}

// Limit bounds rows with an int8 input and a nonnegative declared maximum.
func (q ReadSelect) Limit(input Slot[int64], ceiling int64) ReadSelect {
	q.limit = &queryLimit{input.input, ceiling}
	return q
}

func (q *queryLimit) render(c *typedCompiler) (string, error) {
	if q == nil {
		return "", nil
	}
	if q.input == nil || q.ceiling < 0 || !sameSQLType(q.input.kind, typeID(Int8())) {
		return "", fmt.Errorf("tabula: LIMIT requires an int8 input and a nonnegative ceiling")
	}
	clause, err := renderSingleLimit(c, q.input)
	if err != nil {
		return "", err
	}
	input := q.input
	if alias := c.inputAliases[input]; alias != nil {
		input = alias
	}
	if c.params.limits == nil {
		c.params.limits = make(map[*typedInput]int64)
	}
	if old, ok := c.params.limits[input]; !ok || q.ceiling < old {
		c.params.limits[input] = q.ceiling
	}
	return clause, nil
}

// ValueSelect is a one-column query with an implicit exported identity.
type ValueSelect[V any] struct {
	query ReadSelect
	value Expr[V]
}

// SelectValue starts a scalar-result query.
func SelectValue[V any](value Expr[V]) ValueSelect[V] {
	return ValueSelect[V]{Select(Export("value", value).Project()), value}
}

func (q ValueSelect[V]) From(source ReadSource) ValueSelect[V] {
	q.query = q.query.From(source)
	return q
}
func (q ValueSelect[V]) Where(terms ...Pred) ValueSelect[V] {
	q.query = q.query.Where(terms...)
	return q
}
func (q ValueSelect[V]) GroupBy(fields ...GroupField) ValueSelect[V] {
	q.query = q.query.GroupBy(fields...)
	return q
}
func (q ValueSelect[V]) Having(terms ...Pred) ValueSelect[V] {
	q.query = q.query.Having(terms...)
	return q
}
func (q ValueSelect[V]) OrderBy(terms ...RowTerm) ValueSelect[V] {
	q.query = q.query.OrderBy(terms...)
	return q
}
func (q ValueSelect[V]) InnerJoin(source ReadSource, on Pred) ValueSelect[V] {
	q.query = q.query.InnerJoin(source, on)
	return q
}
func (q ValueSelect[V]) LeftJoin(source ReadSource, on Pred) ValueSelect[V] {
	q.query = q.query.LeftJoin(source, on)
	return q
}
func (q ValueSelect[V]) CrossJoin(source ReadSource) ValueSelect[V] {
	q.query = q.query.CrossJoin(source)
	return q
}
func (q ValueSelect[V]) InnerLateral(source QuerySource, on Pred) ValueSelect[V] {
	q.query = q.query.InnerLateral(source, on)
	return q
}
func (q ValueSelect[V]) LeftLateral(source QuerySource, on Pred) ValueSelect[V] {
	q.query = q.query.LeftLateral(source, on)
	return q
}
func (q ValueSelect[V]) CrossLateral(source QuerySource) ValueSelect[V] {
	q.query = q.query.CrossLateral(source)
	return q
}
func (q ValueSelect[V]) With(tables ...CommonTable) ValueSelect[V] {
	q.query = q.query.With(tables...)
	return q
}
func (q ValueSelect[V]) Take(n int64) ValueSelect[V] { q.query = q.query.Take(n); return q }
func (q ValueSelect[V]) Limit(input Slot[int64], ceiling int64) ValueSelect[V] {
	q.query = q.query.Limit(input, ceiling)
	return q
}
func (q ValueSelect[V]) Distinct() ValueSelect[V] { q.query = q.query.Distinct(); return q }

// --- QuerySource, Exported & Outer ---

// QuerySource is an occurrence of a typed query result.
type QuerySource struct{ occurrence *queryOccurrence }

func (QuerySource) readSource() (rowSource, error) {
	return rowSource{}, fmt.Errorf("tabula: a query result requires the unified query compiler")
}

// As creates a distinct occurrence of the same result schema.
func (q QuerySource) As(alias string) QuerySource {
	if q.occurrence == nil {
		return QuerySource{}
	}
	return QuerySource{&queryOccurrence{alias: alias, node: q.occurrence.node, fields: cloneQueryFields(q.occurrence.fields)}}
}

// Derived exposes a SELECT as a typed result occurrence.
func Derived(alias string, query ReadSelect) QuerySource {
	return QuerySource{&queryOccurrence{alias: alias, node: query, fields: query.queryDeclaredFields()}}
}

// Exported identifies one intermediate output without a registered View.
type Exported[V any] struct {
	id     *queryFieldIdentity
	name   string
	value  Expr[V]
	unnest *unnestColumn
}

// Export names an intermediate output and retains its type, codec and origin.
func Export[V any](name string, value Expr[V]) Exported[V] {
	return Exported[V]{id: new(queryFieldIdentity), name: name, value: value}
}

// Project selects this exact exported identity into an intermediate result.
func (f Exported[V]) Project() Projection {
	return Projection{
		field: tabula.ShapeField{Name: f.name, Type: typeID(f.value.kind).Qualified(), Nullable: f.value.nullable},
		part:  f.value.part, compatible: f.id != nil && typedIdent(f.name), kind: typeID(f.value.kind), id: f.id,
	}
}

// From references this export on a result occurrence that actually supplies it.
func (f Exported[V]) From(source QuerySource) Expr[V] {
	return resultExpression(source, f.id, f.value.kind)
}

// ResultOf references a projected output handle on an intermediate source.
func ResultOf[V any](source QuerySource, field OutputField[V]) Expr[V] {
	return resultExpression(source, field.id, field.kind)
}

func resultExpression[V any](source QuerySource, id *queryFieldIdentity, kind tabula.PGType[V]) Expr[V] {
	ref := queryResultRef{source: source.occurrence, id: id}
	nullable := true
	if source.occurrence != nil {
		for _, f := range source.occurrence.fields {
			if f.id == id {
				nullable = f.value.nullable
			}
		}
	}
	return Expr[V]{part: ref, kind: kind, nullable: nullable}
}

type queryResultRef struct {
	source *queryOccurrence
	id     *queryFieldIdentity
}

func (r queryResultRef) field() (queryResultField, bool) {
	if r.source != nil {
		for _, f := range r.source.fields {
			if f.id == r.id && r.id != nil {
				return f, true
			}
		}
	}
	return queryResultField{}, false
}
func (r queryResultRef) expressionTraits() expressionTraits {
	f, ok := r.field()
	if !ok {
		return expressionTraits{identity: "undeclared result", stability: expressionVolatile}
	}
	return expressionTraits{identity: "query result", stability: f.stability}
}
func (r queryResultRef) nullableAfterJoin(map[*occurrence]bool) bool {
	f, ok := r.field()
	return !ok || f.value.nullable
}
func (r queryResultRef) render(c *typedCompiler) (string, error) {
	if c.block == nil {
		return "", fmt.Errorf("tabula: result field requires a query block")
	}
	f, err := c.block.resolveResult(r.source, r.id, 0)
	if err != nil {
		return "", err
	}
	c.hasSecret = c.hasSecret || f.secret
	return typedQuote(c.block.resultAliases[r.source]) + "." + typedQuote(f.name), nil
}

// Outer moves all references in value exactly one lexical query level outward.
func Outer[V any](value Expr[V]) Expr[V] {
	return Expr[V]{queryOuter{value.scalarOperand()}, value.kind, value.nullable}
}

type queryOuter struct{ value scalarOperand }

func (o queryOuter) expressionTraits() expressionTraits {
	return expressionTraits{identity: "outer", children: []expressionPart{o.value.part}}
}
func (o queryOuter) nullableAfterJoin(outer map[*occurrence]bool) bool {
	return o.value.nullableWith(outer)
}
func (o queryOuter) render(c *typedCompiler) (string, error) {
	if c.block == nil {
		return "", fmt.Errorf("tabula: Outer requires an enclosing query")
	}
	if hasAggregate(o.value.part) {
		return "", fmt.Errorf("tabula: export the outer aggregate before referencing it")
	}
	parent, err := c.block.ancestor(1)
	if err != nil {
		return "", err
	}
	previous := c.block
	c.block = parent
	defer func() { c.block = previous }()
	if o.value.part == nil {
		return "", fmt.Errorf("tabula: undeclared outer expression")
	}
	return o.value.part.render(c)
}

// --- Ordering, Pagination & Cursors ---

// RowTerm orders one declared typed expression.
type RowTerm struct {
	field *fieldRef
	desc  bool
	expr  scalarOperand
	nulls nullPlacement
}

type nullPlacement uint8

const (
	defaultNulls nullPlacement = iota
	firstNulls
	lastNulls
)

func (t RowTerm) orderValue() scalarOperand {
	if f := t.field; f != nil {
		return scalarOperand{f, f.kind, f.nullable}
	}
	return t.expr
}

func (t RowTerm) nullsFirst() bool {
	return t.nulls == firstNulls || t.nulls == defaultNulls && t.desc
}

// Asc orders a field from least to greatest.
func Asc[V any](f Field[V]) RowTerm { return RowTerm{field: f.ref} }

// Desc orders a field from greatest to least.
func Desc[V any](f Field[V]) RowTerm { return RowTerm{field: f.ref, desc: true} }

// AscExpr orders a typed expression from least to greatest.
func AscExpr[V any](value Expr[V]) RowTerm { return RowTerm{expr: value.scalarOperand()} }

// DescExpr orders a typed expression from greatest to least.
func DescExpr[V any](value Expr[V]) RowTerm {
	return RowTerm{expr: value.scalarOperand(), desc: true}
}

// NullsFirst places SQL NULL before non-NULL values, independently of direction.
func (t RowTerm) NullsFirst() RowTerm { t.nulls = firstNulls; return t }

// NullsLast places SQL NULL after non-NULL values, independently of direction.
func (t RowTerm) NullsLast() RowTerm { t.nulls = lastNulls; return t }

// RowOrder names one complete ordering, including its tie-breakers.
type RowOrder struct {
	Name  string
	Terms []RowTerm
}

// RowPages declares the allowed page forms and their inclusive bounds.
type RowPages struct {
	Unpaged, Offset, Keyset bool
	MaxLimit, MaxOffset     int64
}

func (p RowPages) includesUnpaged() bool { return p.Unpaged || !p.Offset && !p.Keyset }

// RowPage selects a registered page form.
type RowPage uint8

const (
	Unpaged RowPage = iota
	OffsetPage
	FirstPage
	AfterPage
)

// RowChoice selects precompiled list alternatives.
type RowChoice struct {
	Filters       []string
	Order         string
	Page          RowPage
	Limit, Offset int64
	After         RowCursor
}

// CursorValue is one typed field value at a keyset boundary.
type CursorValue struct {
	field *fieldRef
	value any
	err   error
	expr  scalarOperand
}

// At supplies one cursor component using the field's input codec.
func At[V any](field Field[V], value V) CursorValue {
	b := bindCatalogValue(typeID(field.kind), nil, value)
	return CursorValue{field: field.ref, value: b.value, err: b.err}
}

// NullAt supplies a SQL NULL boundary for a nullable order field.
func NullAt[V any](field Field[V]) CursorValue { return CursorValue{field: field.ref} }

// AtExpr supplies one cursor component using the expression's declared codec.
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

// RowCursor is a boundary issued for one plan and order.
type RowCursor struct {
	order    *rowOrdering
	bindings []Binding
}

type rowOrdering struct {
	name              string
	terms             []RowTerm
	cursors           []*typedInput
	projectionIndexes []int
	nullable          []bool
}

func (o *rowOrdering) termNullable(i int) bool {
	if o.nullable != nil {
		return o.nullable[i]
	}
	return o.terms[i].orderValue().nullable
}

func orderIncludes(terms []RowTerm, part expressionPart) bool {
	return slices.ContainsFunc(terms, func(t RowTerm) bool { return sameExpression(t.orderValue().part, part) })
}

func validateOrderTerm(t RowTerm) error {
	v := t.orderValue()
	if t.nulls > lastNulls || !groupOrderComparable(v) {
		return fmt.Errorf("tabula: ORDER BY requires a comparable native type, got %s", v.kind.Qualified())
	}
	return checkResultExpr(v.part, func(expressionPart) error { return nil })
}

func orderDirection(t RowTerm) string {
	direction := " ASC"
	if t.desc {
		direction = " DESC"
	}
	if t.nullsFirst() {
		return direction + " NULLS FIRST"
	}
	return direction + " NULLS LAST"
}

func (o *rowOrdering) orderSQL(c *typedCompiler) (string, error) {
	if o == nil {
		return "", nil
	}
	parts := make([]string, len(o.terms))
	for i, term := range o.terms {
		if err := validateOrderTerm(term); err != nil {
			return "", err
		}
		field, err := term.orderValue().part.render(c)
		if err != nil {
			return "", err
		}
		parts[i] = field + orderDirection(term)
	}
	return " ORDER BY " + strings.Join(parts, ", "), nil
}

func prepareOrderCursor(o *rowOrdering, projection []Projection, outer map[*occurrence]bool) error {
	o.cursors, o.projectionIndexes, o.nullable = nil, nil, nil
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

type rowDataForm struct {
	order *rowOrdering
	page  RowPage
	take  *typedInput
}

func orderedForm(form, order string) string {
	if order != "" {
		return form + ".sort." + order
	}
	return form
}

func dataForm(order string, page RowPage) string {
	form := orderedForm("data", order)
	switch page {
	case Unpaged:
		return form
	case FirstPage:
		return form + ".first"
	case AfterPage:
		return form + ".after"
	case OffsetPage:
		return form + ".offset"
	default:
		return ""
	}
}

type rowPagePlan struct {
	pages         RowPages
	orders        map[string]*rowOrdering
	limit, offset Slot[int64]
}

func (p *rowPagePlan) checkOrder(name string) error {
	if (name == "") != (len(p.orders) == 0) || name != "" && p.orders[name] == nil {
		return fmt.Errorf("tabula: unregistered row order %q", name)
	}
	return nil
}

func (p *rowPagePlan) forms(single singleRead) (map[string]rowDataForm, error) {
	if p.pages.MaxLimit < 0 || p.pages.MaxOffset < 0 ||
		(p.pages.Offset || p.pages.Keyset) != (p.pages.MaxLimit > 0) || !p.pages.Offset && p.pages.MaxOffset != 0 {
		return nil, fmt.Errorf("tabula: paged plans need a positive maximum limit and valid offset bounds")
	}
	p.limit, p.offset = Input("@limit", Int8()), Input("@offset", Int8())
	forms := make(map[string]rowDataForm)
	orders := slices.Sorted(maps.Keys(p.orders))
	if len(orders) == 0 {
		if p.pages.Offset || p.pages.Keyset {
			return nil, fmt.Errorf("tabula: pagination requires a declared order")
		}
		orders = []string{""}
	}
	for _, name := range orders {
		add := func(page RowPage) { forms[dataForm(name, page)] = rowDataForm{order: p.orders[name], page: page} }
		if single.take != nil {
			forms[orderedForm(single.form(), name)] = rowDataForm{order: p.orders[name], take: single.take}
		}
		if p.pages.includesUnpaged() {
			add(Unpaged)
		}
		if p.pages.Offset {
			add(OffsetPage)
		}
		if p.pages.Keyset {
			add(FirstPage)
			add(AfterPage)
		}
	}
	return forms, nil
}

func (p rowPagePlan) pageSQL(c *typedCompiler, data rowDataForm) (string, error) {
	if data.page == Unpaged {
		return renderSingleLimit(c, data.take)
	}
	limit, err := p.limit.input.render(c)
	if err != nil {
		return "", err
	}
	clause := " LIMIT " + limit
	if data.page == OffsetPage {
		offset, err := p.offset.input.render(c)
		if err != nil {
			return "", err
		}
		clause += " OFFSET " + offset
	}
	return clause, nil
}

func (p rowPagePlan) addPage(choice RowChoice, bindings []Binding) ([]Binding, error) {
	if choice.Limit > p.pages.MaxLimit || choice.Offset < 0 || choice.Offset > p.pages.MaxOffset ||
		(choice.Page != Unpaged && choice.Limit < 1) || (choice.Page == Unpaged && choice.Limit != 0) ||
		(choice.Page != OffsetPage && choice.Offset != 0) || (choice.Page == AfterPage) != (choice.After.order != nil) {
		return nil, fmt.Errorf("tabula: invalid row page or bound")
	}
	if choice.Page == AfterPage {
		if choice.After.order != p.orders[choice.Order] {
			return nil, fmt.Errorf("tabula: cursor belongs to a different plan or order")
		}
		bindings = append(bindings, choice.After.bindings...)
	}
	if choice.Page != Unpaged {
		bindings = append(bindings, BindValue(p.limit, choice.Limit))
	}
	if choice.Page == OffsetPage {
		bindings = append(bindings, BindValue(p.offset, choice.Offset))
	}
	return bindings, nil
}

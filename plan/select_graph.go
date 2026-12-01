package plan

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/0xJean/tabula"
)

// --- Common Table Expressions (CTEs & Recursive CTEs) ---

// Materialization selects PostgreSQL's explicit common-table strategy.
type Materialization uint8

const (
	DefaultMaterialization Materialization = iota
	Materialized
	NotMaterialized
)

// RecursiveUnion selects the supported recursive combination.
type RecursiveUnion uint8

const (
	RecursiveUnionDistinct RecursiveUnion = iota + 1
	RecursiveUnionAll
)

// CommonTable is an immutable named query declaration. Attach it using With.
type CommonTable struct{ node *commonTableNode }

type commonTableNode struct {
	name       string
	query      statementNode
	mode       Materialization
	fields     []queryResultField
	seed, step *ReadSelect
	combine    RecursiveUnion
	err        error
}

// CTE declares a read common table without registering a separate statement.
func CTE(name string, query ReadSelect, mode Materialization) CommonTable {
	c := commonTableFromStatement(name, query)
	c.node.mode = mode
	return c
}

func commonTableFromStatement(name string, node statementNode) CommonTable {
	c := &commonTableNode{name: name, query: node}
	if q, ok := node.(interface{ queryDeclaredFields() []queryResultField }); ok {
		c.fields = q.queryDeclaredFields()
	}
	return CommonTable{c}
}

// As exposes the common table's exact exported fields under a new occurrence.
func (c CommonTable) As(alias string) QuerySource {
	if c.node == nil {
		return QuerySource{}
	}
	fields := cloneQueryFields(c.node.fields)
	if c.node.mode == Materialized {
		for i := range fields {
			fields[i].stored = true
		}
	}
	return QuerySource{&queryOccurrence{alias: alias, node: commonTableReference{common: c.node}, fields: fields}}
}

// RecursiveCTE declares a bounded-by-query recursive relation.
func RecursiveCTE(name string, seed ReadSelect, combine RecursiveUnion, step func(QuerySource) ReadSelect) CommonTable {
	c := commonTableFromStatement(name, seed)
	c.node.seed = &seed
	c.node.combine = combine
	if step == nil {
		c.node.err = fmt.Errorf("tabula: recursive step is required")
		return c
	}
	for i := range c.node.fields {
		c.node.fields[i].value.nullable = true
	}
	self := c.As(name)
	self.occurrence.node = commonTableReference{common: c.node, self: true}
	next := step(self)
	c.node.step = &next
	return c
}

type commonTableReference struct {
	common *commonTableNode
	self   bool
}

func (commonTableReference) statementSources() ([]rowSource, error) { return nil, nil }

func (r commonTableReference) renderStatement(ctx *statementContext) (statementResult, error) {
	for b := ctx.block; b != nil; b = b.parent {
		if result, ok := b.common[r.common]; ok {
			return result.frozen(), nil
		}
	}
	return statementResult{}, fmt.Errorf("tabula: common table is not attached or is a forward dependency")
}

func commonTableSources(tables []CommonTable) ([]rowSource, error) {
	var result []rowSource
	for _, table := range tables {
		if table.node == nil || isNilBound(table.node.query) {
			return nil, fmt.Errorf("tabula: undeclared common table")
		}
		sources, err := table.node.query.statementSources()
		if err != nil {
			return nil, err
		}
		result = append(result, sources...)
		if table.node.step != nil {
			sources, err = table.node.step.statementSources()
			if err != nil {
				return nil, err
			}
			result = append(result, sources...)
		}
	}
	return uniqueQuerySources(result), nil
}

func renderCommonTables(ctx *statementContext, tables []CommonTable) (string, statementEffects, error) {
	effects := statementEffects{}
	var clauses []string
	names := make(map[string]bool)
	recursive := false
	for _, table := range tables {
		n := table.node
		if n == nil || !typedIdent(n.name) || names[n.name] || n.mode > NotMaterialized {
			return "", effects, fmt.Errorf("tabula: invalid or duplicate common table")
		}
		if n.err != nil {
			return "", effects, n.err
		}
		names[n.name] = true
		barrier, err := queryBarrier(ctx.block)
		if err != nil {
			return "", effects, err
		}
		barrier.parent = ctx.block.parent
		child := &statementContext{compiler: ctx.compiler, block: barrier, position: statementCommonTable}
		var result statementResult
		alias := ctx.compiler.queryAlias()
		if n.seed != nil {
			recursive = true
			result, err = n.renderRecursive(child, alias)
		} else {
			result, err = n.query.renderStatement(child)
		}
		if err != nil {
			return "", effects, err
		}
		if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectWrite != 0 {
			if ctx.position != statementRoot {
				return "", effects, fmt.Errorf("tabula: modifying common tables belong only to the statement root")
			}
			result.effects.WriteCTE = true
		}
		effects, err = combineStatementEffects(effects, result.effects)
		if err != nil {
			return "", effects, err
		}
		if n.mode == Materialized {
			for i := range result.fields {
				result.fields[i].stored = true
			}
		}
		binding := result.frozen()
		binding.sql = typedQuote(alias)
		ctx.block.common[n] = binding
		ctx.compiler.queryShapes = append(ctx.compiler.queryShapes, result.shape)
		mode := ""
		switch n.mode {
		case Materialized:
			mode = "MATERIALIZED "
		case NotMaterialized:
			mode = "NOT MATERIALIZED "
		}
		clauses = append(clauses, typedQuote(alias)+" AS "+mode+"("+result.sql+")")
	}
	if len(clauses) == 0 {
		return "", effects, nil
	}
	prefix := "WITH "
	if recursive {
		prefix += "RECURSIVE "
	}
	return prefix + strings.Join(clauses, ", ") + " ", effects, nil
}

func (n *commonTableNode) renderRecursive(ctx *statementContext, name string) (statementResult, error) {
	if n.step == nil || (n.combine != RecursiveUnionAll && n.combine != RecursiveUnionDistinct) {
		return statementResult{}, fmt.Errorf("tabula: unsupported recursive combination")
	}
	seed, err := n.seed.renderStatement(ctx)
	if err != nil {
		return statementResult{}, err
	}
	if tabula.ShapeEffects(seed.effects.Bits)&tabula.EffectWrite != 0 {
		return statementResult{}, fmt.Errorf("tabula: recursive seed must be read-only")
	}
	ctx.block.common[n] = statementResult{sql: typedQuote(name), fields: cloneQueryFields(n.fields), effects: statementEffects{Bits: uint8(tabula.EffectRead)}}
	ctx.block.recursive = n
	stepCtx := *ctx
	stepCtx.position = statementRecursiveStep
	step, err := n.step.renderStatement(&stepCtx)
	if err != nil {
		return statementResult{}, err
	}
	if err = matchQueryFields(seed.fields, step.fields); err != nil {
		return statementResult{}, err
	}
	if tabula.ShapeEffects(step.effects.Bits)&tabula.EffectWrite != 0 {
		return statementResult{}, fmt.Errorf("tabula: recursive step must be read-only")
	}
	op := " UNION "
	if n.combine == RecursiveUnionAll {
		op = " UNION ALL "
	}
	seed.sql = "(" + seed.sql + ")" + op + "(" + step.sql + ")"
	seed.keys = nil
	for i := range seed.fields {
		seed.fields[i].lineage = tabula.ResultLineage{}
		seed.fields[i].value.nullable = true
		seed.fields[i].stability = max(seed.fields[i].stability, step.fields[i].stability)
		seed.fields[i].origins = append(seed.fields[i].origins, step.fields[i].origins...)
		seed.fields[i].secret = seed.fields[i].secret || step.fields[i].secret
	}
	return seed, nil
}

func queryBarrier(parent *queryBlock) (*queryBlock, error) {
	if parent == nil {
		return nil, fmt.Errorf("tabula: query needs an enclosing registry")
	}
	barrier, err := newQueryBlock(nil, parent.issuer)
	if err != nil {
		return nil, err
	}
	var chain []*queryBlock
	for p := parent; p != nil; p = p.parent {
		chain = append(chain, p)
	}
	for i := len(chain) - 1; i >= 0; i-- {
		for n, r := range chain[i].common {
			barrier.common[n] = r
		}
	}
	return barrier, nil
}

// --- Set Operations ---

type querySet struct {
	operation string
	arms      []ReadSelect
}

func setQuery(operation string, a, b ReadSelect, rest []ReadSelect) ReadSelect {
	return ReadSelect{set: &querySet{operation, slices.Concat([]ReadSelect{a, b}, rest)}}
}

// Union removes duplicates from the combined query results.
func Union(a, b ReadSelect, rest ...ReadSelect) ReadSelect { return setQuery("UNION", a, b, rest) }

// UnionAll preserves every input row and its multiplicity.
func UnionAll(a, b ReadSelect, rest ...ReadSelect) ReadSelect {
	return setQuery("UNION ALL", a, b, rest)
}

// Intersect returns distinct rows present in every input.
func Intersect(a, b ReadSelect, rest ...ReadSelect) ReadSelect {
	return setQuery("INTERSECT", a, b, rest)
}

// IntersectAll preserves the minimum multiplicity of matching rows.
func IntersectAll(a, b ReadSelect, rest ...ReadSelect) ReadSelect {
	return setQuery("INTERSECT ALL", a, b, rest)
}

// Except removes matching rows from the first input and eliminates duplicates.
func Except(a, b ReadSelect, rest ...ReadSelect) ReadSelect { return setQuery("EXCEPT", a, b, rest) }

// ExceptAll subtracts matching multiplicities, in declared arm order.
func ExceptAll(a, b ReadSelect, rest ...ReadSelect) ReadSelect {
	return setQuery("EXCEPT ALL", a, b, rest)
}

func (q ReadSelect) renderSet(ctx *statementContext) (statementResult, error) {
	if q.from != nil || len(q.joins)+len(q.project)+len(q.where)+len(q.group)+len(q.having)+len(q.order) > 0 || q.distinct || len(q.distinctOn) > 0 || q.hasRowLocks() {
		return statementResult{}, fmt.Errorf("tabula: use Derived for clauses on a set result")
	}
	var result statementResult
	var sql []string
	var arms []statementResult
	for i, arm := range q.set.arms {
		if arm.hasRowLocks() {
			return statementResult{}, fmt.Errorf("tabula: a set arm cannot declare a row lock")
		}
		child := *ctx
		child.position = statementSetArm
		next, err := arm.renderStatement(&child)
		if err != nil {
			return statementResult{}, err
		}
		if tabula.ShapeEffects(next.effects.Bits)&tabula.EffectWrite != 0 {
			return statementResult{}, fmt.Errorf("tabula: set arms must be read-only")
		}
		if i == 0 {
			result = next.frozen()
		} else {
			if err := matchQueryFields(result.fields, next.fields); err != nil {
				return statementResult{}, err
			}
			for j, f := range next.fields {
				result.fields[j].value.nullable = result.fields[j].value.nullable || f.value.nullable
				result.fields[j].stability = max(result.fields[j].stability, f.stability)
				result.fields[j].stored = result.fields[j].stored && f.stored
				result.fields[j].origins = append(result.fields[j].origins, f.origins...)
				result.fields[j].secret = result.fields[j].secret || f.secret
			}
		}
		sql = append(sql, "("+next.sql+")")
		arms = append(arms, next)
	}
	result.sql = "(" + strings.Join(sql, " "+q.set.operation+" ") + ")"
	for i := range result.fields {
		result.fields[i].lineage = tabula.ResultLineage{}
	}
	result.keys = querySetResultKeys(q.set.operation, arms, result.fields)
	if q.limit != nil {
		for i := range result.fields {
			result.fields[i].proof.valid = false
		}
	}
	if q.set.operation != "UNION ALL" {
		for _, field := range result.fields {
			if !resultComparable(field.value.kind) {
				return statementResult{}, fmt.Errorf("tabula: set equality requires comparable output types")
			}
		}
	}
	limit, err := q.limit.render(ctx.compiler)
	result.sql += limit
	return result, err
}

func matchQueryFields(a, b []queryResultField) error {
	if len(a) != len(b) || len(a) == 0 {
		return fmt.Errorf("tabula: set arms require matching nonempty output arity")
	}
	for i := range a {
		if !sameQueryType(a[i].value.kind, b[i].value.kind) {
			return fmt.Errorf("tabula: set output %d requires exactly matching SQL and Go types and codecs", i+1)
		}
	}
	return nil
}

func sameQueryType(a, b catalogType) bool {
	if !sameSQLType(a, b) || a.GoType != b.GoType || a.Encoder != b.Encoder {
		return false
	}
	return a.Element == nil || sameQueryType(*a.Element, *b.Element)
}

// --- Subqueries ---

// ComparisonOp is a closed native comparison used by ANY and ALL subqueries.
type ComparisonOp uint8

const (
	CompareEqual ComparisonOp = iota + 1
	CompareNotEqual
	CompareLess
	CompareLessEqual
	CompareGreater
	CompareGreaterEqual
)

func (o ComparisonOp) sql() string {
	ops := [...]string{"", "=", "<>", "<", "<=", ">", ">="}
	if int(o) >= len(ops) {
		return ""
	}
	return ops[o]
}

// ScalarSubquery returns the sole value or SQL NULL for an empty result.
func ScalarSubquery[V any](query ValueSelect[V]) Expr[V] {
	return Expr[V]{queryExpression{query: query.query, mode: "scalar", result: typeID(query.value.kind)}, query.value.kind, true}
}

// ExistsQuery reports whether the declared query has any result row.
func ExistsQuery(query ReadSelect) Pred {
	return Pred{queryExpression{query: query, mode: "exists", result: typeID(Bool())}, Bool(), false}
}

// InQuery tests native equality against a one-column query, retaining SQL NULL.
func InQuery[V any](value Expr[V], query ValueSelect[V]) Pred {
	return AnyQuery(CompareEqual, value, query)
}

// AnyQuery compares against any row. Empty input yields false.
func AnyQuery[V any](op ComparisonOp, value Expr[V], query ValueSelect[V]) Pred {
	return Pred{queryExpression{query: query.query, mode: "ANY", result: typeID(Bool()), left: value.scalarOperand(), comparison: op}, Bool(), true}
}

// AllQuery compares against every row. Empty input yields true.
func AllQuery[V any](op ComparisonOp, value Expr[V], query ValueSelect[V]) Pred {
	return Pred{queryExpression{query: query.query, mode: "ALL", result: typeID(Bool()), left: value.scalarOperand(), comparison: op}, Bool(), true}
}

// ArraySubquery builds an ordered one-dimensional array.
func ArraySubquery[V any](query ValueSelect[V]) Expr[[]V] {
	var kind tabula.PGType[[]V]
	if typeID(query.value.kind).GoType != nil && typeID(query.value.kind).Element == nil {
		kind = ArrayOf(query.value.kind)
	}
	return ArraySubqueryAs(kind, query)
}

// ArraySubqueryAs supplies an exact array mapping, including nullable elements.
func ArraySubqueryAs[R, V any](result tabula.PGType[R], query ValueSelect[V]) Expr[R] {
	return Expr[R]{queryExpression{query: query.query, mode: "array", result: typeID(result)}, result, false}
}

type queryExpression struct {
	query      ReadSelect
	mode       string
	result     catalogType
	left       scalarOperand
	comparison ComparisonOp
}

func (e queryExpression) expressionTraits() expressionTraits {
	t := expressionTraits{identity: "subquery/" + e.mode, stability: expressionStable}
	if e.left.part != nil {
		t.children = []expressionPart{e.left.part}
	}
	return t
}
func (e queryExpression) nullableAfterJoin(map[*occurrence]bool) bool {
	return e.mode != "exists" && e.mode != "array"
}
func (e queryExpression) render(c *typedCompiler) (string, error) {
	if c.block == nil {
		return "", fmt.Errorf("tabula: subquery requires a lexical query block")
	}
	q := e.query
	if e.mode == "exists" && len(q.project) == 0 && q.set == nil {
		q.project = []Projection{{id: new(queryFieldIdentity), field: tabula.ShapeField{Name: "exists", Type: typeID(Int4()).Qualified()}, part: queryOne{}, kind: typeID(Int4()), compatible: true}}
	}
	var lhs string
	var err error
	if e.left.part != nil {
		lhs, err = e.left.part.render(c)
		if err != nil {
			return "", err
		}
	}
	result, err := q.renderStatement(&statementContext{compiler: c, block: c.block, position: statementScalar})
	if err != nil {
		return "", err
	}
	if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectWrite != 0 {
		return "", fmt.Errorf("tabula: a subquery cannot contain write effects")
	}
	c.queryShapes = append(c.queryShapes, result.shape)
	if e.mode == "exists" {
		return "EXISTS (" + result.sql + ")", nil
	}
	if len(result.fields) != 1 {
		return "", fmt.Errorf("tabula: scalar query requires exactly one output")
	}
	field := result.fields[0].value
	switch e.mode {
	case "scalar":
		if !sameQueryType(e.result, field.kind) {
			return "", fmt.Errorf("tabula: scalar query result type mismatch")
		}
		return "(" + result.sql + ")", nil
	case "array":
		if e.result.Element == nil || field.kind.Element != nil || !sameQueryType(*e.result.Element, field.kind) {
			return "", fmt.Errorf("tabula: ARRAY query requires an exact scalar element mapping")
		}
		elem := e.result.GoType
		if elem == nil || elem.Kind() != reflect.Slice {
			return "", fmt.Errorf("tabula: ARRAY query requires an array codec")
		}
		representation := elem.Elem()
		if representation != field.kind.GoType && (representation.Kind() != reflect.Pointer || representation.Elem() != field.kind.GoType) {
			return "", fmt.Errorf("tabula: ARRAY query element Go representation mismatch")
		}
		if field.nullable && (representation.Kind() != reflect.Pointer || representation.Elem() != field.kind.GoType) {
			return "", fmt.Errorf("tabula: nullable ARRAY query element requires ArrayOfNullable")
		}
		return "ARRAY(" + result.sql + ")", nil
	default:
		op := e.comparison.sql()
		if op == "" || !sameSQLType(e.left.kind, field.kind) || !readComparable(field.kind) {
			return "", fmt.Errorf("tabula: quantified query requires a supported native comparison of exact types")
		}
		if err := requireReadComparison(c, field.kind, compareOpWord(op)); err != nil {
			return "", err
		}
		return "(" + lhs + " OPERATOR(pg_catalog." + op + ") " + e.mode + " (" + result.sql + "))", nil
	}
}

type queryOne struct{}

func (queryOne) expressionTraits() expressionTraits {
	return expressionTraits{identity: "exists projection"}
}
func (queryOne) nullableAfterJoin(map[*occurrence]bool) bool { return false }
func (queryOne) render(*typedCompiler) (string, error)       { return "1", nil }

// --- UNNEST ---

// UnnestInput is a sealed array-column or ordinality declaration.
type UnnestInput interface {
	unnestInput() (*unnestColumn, queryResultField)
}

type unnestColumn struct {
	array   scalarOperand
	ordinal bool
}

func (f Exported[V]) unnestInput() (*unnestColumn, queryResultField) {
	return f.unnest, queryResultField{id: f.id, name: f.name, value: f.value.scalarOperand()}
}

// UnnestColumn declares one array and its exact scalar element mapping.
func UnnestColumn[A, V any](name string, array Expr[A], element tabula.PGType[V]) Exported[V] {
	f := Export(name, Expr[V]{kind: element, nullable: true})
	f.unnest = &unnestColumn{array: array.scalarOperand()}
	return f
}

// UnnestOrdinality declares the non-null int8 position within one expansion.
func UnnestOrdinality(name string) Exported[int64] {
	f := Export(name, Expr[int64]{kind: Int8()})
	f.unnest = &unnestColumn{ordinal: true}
	return f
}

// Unnest expands parallel heterogeneous arrays using qualified native overloads.
func Unnest(alias string, first UnnestInput, rest ...UnnestInput) QuerySource {
	n := unnestQuery{}
	for _, input := range slices.Concat([]UnnestInput{first}, rest) {
		if isNilBound(input) {
			n.err = fmt.Errorf("tabula: undeclared UNNEST input")
			continue
		}
		column, field := input.unnestInput()
		n.columns = append(n.columns, column)
		n.fields = append(n.fields, field)
	}
	return QuerySource{&queryOccurrence{alias: alias, node: n, fields: cloneQueryFields(n.fields)}}
}

type unnestQuery struct {
	columns []*unnestColumn
	fields  []queryResultField
	err     error
}

func (n unnestQuery) statementSources() ([]rowSource, error) {
	var parts []expressionPart
	for _, column := range n.columns {
		if column != nil && !column.ordinal {
			parts = append(parts, column.array.part)
		}
	}
	return queryExpressionSources(parts...)
}

func (n unnestQuery) renderStatement(ctx *statementContext) (statementResult, error) {
	if n.err != nil {
		return statementResult{}, n.err
	}
	var calls []string
	ordinal := -1
	fields := cloneQueryFields(n.fields)
	ordinalProof := queryValueProof{valid: true, exact: true}
	for i, column := range n.columns {
		if column == nil {
			return statementResult{}, fmt.Errorf("tabula: UNNEST accepts only array and ordinality declarations")
		}
		if column.ordinal {
			if ordinal >= 0 {
				return statementResult{}, fmt.Errorf("tabula: duplicate UNNEST ordinality")
			}
			ordinal = i
			continue
		}
		if column.array.kind.Element == nil || !sameQueryType(*column.array.kind.Element, fields[i].value.kind) {
			return statementResult{}, fmt.Errorf("tabula: UNNEST requires its exact scalar element type and codec")
		}
		if err := checkRowExpr(column.array.part, nil); err != nil {
			return statementResult{}, err
		}
		sql, err := column.array.part.render(ctx.compiler)
		if err != nil {
			return statementResult{}, err
		}
		calls = append(calls, "pg_catalog.unnest("+sql+")")
		fields[i].origins, fields[i].secret, fields[i].stability = queryResolvedProvenance(ctx.compiler, column.array.part)
		fields[i].proof = queryUnnestValueProof(ctx.compiler, column.array)
		ordinalProof = ordinalProof.combine(fields[i].proof)
	}
	if len(calls) == 0 {
		return statementResult{}, fmt.Errorf("tabula: UNNEST requires at least one array")
	}
	sql := "ROWS FROM (" + strings.Join(calls, ", ") + ")"
	if ordinal >= 0 {
		sql += " WITH ORDINALITY"
		fields[ordinal].proof = ordinalProof
		for _, field := range fields {
			fields[ordinal].stability = max(fields[ordinal].stability, field.stability)
			fields[ordinal].secret = fields[ordinal].secret || field.secret
		}
	}
	ctx.compiler.requireNative("pg_catalog.unnest(anyarray)")
	return statementResult{sql: sql, fields: fields, effects: statementEffects{Bits: uint8(tabula.EffectRead)}}, nil
}

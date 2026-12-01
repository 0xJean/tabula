package plan

import (
	"fmt"
	"slices"

	"github.com/0xJean/tabula"
)

// RowAssignment assigns a typed expression to a field on the target occurrence.
type RowAssignment struct {
	field *fieldRef
	part  expressionPart
	valid bool
}

// Assign sets a column to a compatible expression, evaluated on the old row.
func Assign[V any](field Field[V], value Expr[V]) RowAssignment {
	return RowAssignment{field.ref, value.part, sameSQLType(typeID(field.kind), typeID(value.kind)) &&
		field.ref != nil && (!value.nullable || field.ref.nullable)}
}

type defaultAssignment struct{}

func (defaultAssignment) render(*typedCompiler) (string, error) {
	return "", fmt.Errorf("tabula: DEFAULT is legal only as a write assignment")
}

// DefaultOf assigns PostgreSQL DEFAULT to this exact column. It is deliberately
// not an Expr and cannot escape into predicates or general SQL expressions.
func DefaultOf[V any](field Field[V]) RowAssignment {
	return RowAssignment{field: field.ref, part: defaultAssignment{}, valid: field.ref != nil}
}

// RowSet names a complete, ordered set of simultaneous assignments.
type RowSet struct {
	Name        string
	Assignments []RowAssignment
}

// RowVersion compares the existing version with a required input.
type RowVersion struct {
	field *fieldRef
	input *typedInput
	valid bool
}

// ExpectVersion declares a version check for every shape of a mutation.
// Updates also increment each matching row's version.
func ExpectVersion[V any](field Field[V], expected Slot[V]) RowVersion {
	return RowVersion{field.ref, expected.input, sameSQLType(typeID(field.kind), typeID(expected.kind))}
}

// WriteChoice selects a named assignment set (for UpdateStatement.Sets) and
// optional WHERE predicates (for UpdateStatement.Optional / DeleteStatement.Optional).
type WriteChoice struct {
	Set     string
	Filters []string
}

// InsertStatement declares a fixed INSERT without executing it. Values appends
// one row; DefaultValues and FromSelect select the other native input forms.
type InsertStatement struct{ node writeDeclaration }

// UpdateStatement declares an UPDATE with explicit assignments and matching.
type UpdateStatement struct{ node writeDeclaration }

// DeleteStatement declares a physical DELETE on a descriptor permitting it.
type DeleteStatement struct{ node writeDeclaration }

type writeDeclaration struct {
	target        rowSource
	columns       []*fieldRef
	command       string
	id            *statementEffectIdentity
	rows          [][]RowAssignment
	defaults      bool
	selection     *ReadSelect
	insert        []RowColumn
	set           []RowAssignment
	sets          []RowSet
	where         []Pred
	optional      []RowPredicate
	all           bool
	version       RowVersion
	matches       []writeMatch
	conflict      conflictAction
	tables        []CommonTable
	returning     []Projection
	unscoped      bool
	allowUnscoped bool
	budget        int
	batch         []int
	aliases       []map[*typedInput]*typedInput
	err           error
}

type writeMatch struct {
	source ReadSource
	on     Pred
}

func newWriteDeclaration[T, S any](src RowSource[T, S], command string) writeDeclaration {
	n := writeDeclaration{target: src.rowSource, command: command, id: new(statementEffectIdentity)}
	if src.owner == nil || src.rel == nil {
		n.err = fmt.Errorf("tabula: a declared write target is required")
		return n
	}
	for i, col := range src.owner.Columns {
		n.columns = append(n.columns, columnTypedRef(col, src.rel, src.columnType(i)))
	}
	return n
}

// InsertInto starts a typed insertion into exactly this physical occurrence.
func InsertInto[T, S any](src RowSource[T, S]) InsertStatement {
	return InsertStatement{newWriteDeclaration(src, "INSERT")}
}

// UpdateOf starts a typed update. Where or AllRows is required.
func UpdateOf[T, S any](src RowSource[T, S]) UpdateStatement {
	return UpdateStatement{newWriteDeclaration(src, "UPDATE")}
}

// DeleteFrom starts a physical deletion. It requires AllowDelete and a fixed
// predicate or AllRows; the descriptor's live-row filter remains in force.
func DeleteFrom[T, S any](src RowSource[T, S]) DeleteStatement {
	return DeleteStatement{newWriteDeclaration(src, "DELETE")}
}

func (q InsertStatement) writeNode() statementNode { return q.node }
func (q UpdateStatement) writeNode() statementNode { return q.node }
func (q DeleteStatement) writeNode() statementNode { return q.node }

// --- InsertStatement Clauses ---

// Values appends one fixed VALUES row. Every row names the same ordered target
// columns. Repeated Slot identities within a row share one parameter.
func (q InsertStatement) Values(values ...RowAssignment) InsertStatement {
	q.node.rows = append(slices.Clip(q.node.rows), slices.Clone(values))
	return q
}

// DefaultValues requests PostgreSQL DEFAULT VALUES, including its native
// generated/default/identity behavior. Column-scoped insertion supplies scope.
func (q InsertStatement) DefaultValues() InsertStatement {
	q.node.defaults = true
	return q
}

// Columns names the ordered targets of FromSelect.
func (q InsertStatement) Columns(first RowColumn, rest ...RowColumn) InsertStatement {
	q.node.insert = slices.Concat([]RowColumn{first}, rest)
	return q
}

// FromSelect inserts the entire typed SELECT result. The declared SQL types,
// codecs, nullability and arity must agree with Columns before registration.
func (q InsertStatement) FromSelect(query ReadSelect) InsertStatement {
	q.node.selection = &query
	return q
}

// Batch declares the finite VALUES row counts accepted by ExecBatch/AllBatch.
// It requires one Values template and a size of 1 for every possible remainder.
// All chunks execute within one operation savepoint.
func (q InsertStatement) Batch(first int, rest ...int) InsertStatement {
	q.node.batch = slices.Concat([]int{first}, rest)
	return q
}

// Version applies an optimistic version premise to an ON CONFLICT update.
// The insertion's initializer remains an explicit assignment or database default.
func (q InsertStatement) Version(version RowVersion) InsertStatement {
	q.node.version = version
	return q
}

// UnscopedOnly declares an insertion usable only on an unscoped session. A
// column-scoped target then requires an explicit assignment to its scope column.
func (q InsertStatement) UnscopedOnly() InsertStatement { q.node.unscoped = true; return q }

// With attaches common tables to the outer INSERT.
func (q InsertStatement) With(tables ...CommonTable) InsertStatement {
	q.node.tables = slices.Concat(q.node.tables, tables)
	return q
}

// --- ON CONFLICT ---

// ConflictTarget identifies inferred columns or a named catalog constraint.
// Partial inference predicates use Lit constants and standard Pred combinators.
type ConflictTarget struct {
	columns      []RowColumn
	constraint   string
	predicate    Pred
	predicateSet bool
	declared     bool
}

// ConflictColumns selects an immediate unique index inferred by PostgreSQL.
// Readiness checks its actual EXPLAIN arbiter and catalog properties.
func ConflictColumns(first RowColumn, rest ...RowColumn) ConflictTarget {
	return ConflictTarget{columns: slices.Concat([]RowColumn{first}, rest), declared: true}
}

// ConflictConstraint selects a named constraint on the insertion target.
// The name is an identifier, never SQL text.
func ConflictConstraint(name string) ConflictTarget {
	return ConflictTarget{constraint: name, declared: true}
}

// WhereIndex adds a fixed schema predicate for partial-index inference.
// It accepts only non-secret target columns, Lit constants, comparisons,
// IsNull/IsNotNull/IsTrue/IsFalse, And, Or and Not. Runtime Inputs fail.
func (t ConflictTarget) WhereIndex(predicate Pred) ConflictTarget {
	t.predicate = predicate
	t.predicateSet = true
	return t
}

type conflictAction struct {
	target ConflictTarget
	mode   string
	set    []RowAssignment
	where  []Pred
}

// OnConflict selects an inference target. Follow it with DoNothing or DoUpdate.
func (q InsertStatement) OnConflict(target ConflictTarget) InsertStatement {
	target.declared = true
	q.node.conflict.target = target
	return q
}

// DoNothing ignores conflicts. With no OnConflict target it retains the
// INSERT-only path, requiring no SELECT privilege on the target.
func (q InsertStatement) DoNothing() InsertStatement {
	q.node.conflict.mode = "NOTHING"
	q.node.conflict.set = nil
	return q
}

// DoUpdate updates conflicts using one fixed ordered assignment list. It
// requires an explicit immediate unique arbiter and preserves protected fields.
func (q InsertStatement) DoUpdate(first RowAssignment, rest ...RowAssignment) InsertStatement {
	q.node.conflict.mode = "UPDATE"
	q.node.conflict.set = slices.Concat([]RowAssignment{first}, rest)
	return q
}

// UpdateWhere restricts the conflict update. A false/NULL condition leaves the
// existing row untouched and produces no RETURNING row for that input.
func (q InsertStatement) UpdateWhere(first Pred, rest ...Pred) InsertStatement {
	q.node.conflict.where = slices.Concat(q.node.conflict.where, []Pred{first}, rest)
	return q
}

type excludedReference struct{ field *fieldRef }

// Excluded reads the proposed value of a target column after BEFORE INSERT
// triggers. It is legal only inside that exact target's ON CONFLICT update arm.
func Excluded[V any](field Field[V]) Expr[V] {
	return Expr[V]{part: excludedReference{field.ref}, kind: field.kind,
		nullable: field.ref == nil || field.ref.nullable}
}

func (e excludedReference) expressionTraits() expressionTraits {
	return expressionTraits{identity: "excluded", children: []expressionPart{e.field}}
}
func (e excludedReference) nullableAfterJoin(map[*occurrence]bool) bool {
	return e.field == nil || e.field.nullable
}
func (e excludedReference) render(c *typedCompiler) (string, error) {
	if e.field == nil || c.conflictTarget == nil || e.field.source != c.conflictTarget {
		return "", fmt.Errorf("tabula: EXCLUDED requires the exact ON CONFLICT target")
	}
	if c.block != nil {
		if err := c.block.resolvePhysical(e.field.source, 0); err != nil {
			return "", err
		}
	}
	if err := c.read(e.field); err != nil {
		return "", err
	}
	return "excluded." + typedQuote(e.field.name), nil
}

// --- UpdateStatement Clauses ---

// Set declares the complete ordered UPDATE assignment list. Expressions read
// the old row. Protected keys, once, scope and version fields cannot be assigned.
func (q UpdateStatement) Set(first RowAssignment, rest ...RowAssignment) UpdateStatement {
	q.node.set = slices.Concat([]RowAssignment{first}, rest)
	return q
}

// Sets registers finite named assignment sets selectable at runtime via
// WriteChoice.Set in ExecFor, AllFor, or IterFor. Cannot be combined with Set.
func (q UpdateStatement) Sets(first RowSet, rest ...RowSet) UpdateStatement {
	q.node.sets = slices.Concat(q.node.sets, []RowSet{first}, rest)
	return q
}

// Where appends fixed predicates to the UPDATE.
func (q UpdateStatement) Where(first Pred, rest ...Pred) UpdateStatement {
	q.node.where = slices.Concat(q.node.where, []Pred{first}, rest)
	return q
}

// Optional registers named optional WHERE predicates selectable via WriteChoice.Filters.
func (q UpdateStatement) Optional(preds ...RowPredicate) UpdateStatement {
	q.node.optional = slices.Concat(q.node.optional, preds)
	return q
}

// AllRows explicitly permits updating every authorized live row.
func (q UpdateStatement) AllRows() UpdateStatement { q.node.all = true; return q }

// Version adds the descriptor's optimistic version check and automatic increment.
func (q UpdateStatement) Version(version RowVersion) UpdateStatement {
	q.node.version = version
	return q
}

// From adds an explicitly matched UPDATE source. Value-bearing matches require
// an immediate non-null unique catalog key or a proven relational result key.
func (q UpdateStatement) From(source ReadSource, on Pred) UpdateStatement {
	q.node.matches = append(slices.Clip(q.node.matches), writeMatch{source, on})
	return q
}

// UnscopedOnly declares an update usable only on an unscoped session.
func (q UpdateStatement) UnscopedOnly() UpdateStatement { q.node.unscoped = true; return q }

// AllowUnscoped registers both the column-scoped and unscoped forms.
func (q UpdateStatement) AllowUnscoped() UpdateStatement { q.node.allowUnscoped = true; return q }

// Budget overrides the default shape registration budget (256).
func (q UpdateStatement) Budget(n int) UpdateStatement { q.node.budget = n; return q }

// With attaches common tables to the outer UPDATE.
func (q UpdateStatement) With(tables ...CommonTable) UpdateStatement {
	q.node.tables = slices.Concat(q.node.tables, tables)
	return q
}

// --- DeleteStatement Clauses ---

// Where appends fixed predicates to the DELETE.
func (q DeleteStatement) Where(first Pred, rest ...Pred) DeleteStatement {
	q.node.where = slices.Concat(q.node.where, []Pred{first}, rest)
	return q
}

// Optional registers named optional WHERE predicates selectable via WriteChoice.Filters.
func (q DeleteStatement) Optional(preds ...RowPredicate) DeleteStatement {
	q.node.optional = slices.Concat(q.node.optional, preds)
	return q
}

// AllRows explicitly permits deleting every authorized live row.
func (q DeleteStatement) AllRows() DeleteStatement { q.node.all = true; return q }

// Version adds the descriptor's optimistic version check to a physical DELETE.
func (q DeleteStatement) Version(version RowVersion) DeleteStatement {
	q.node.version = version
	return q
}

// Using adds an explicitly matched DELETE source. Matching uniqueness is
// required when returned expressions depend on that source.
func (q DeleteStatement) Using(source ReadSource, on Pred) DeleteStatement {
	q.node.matches = append(slices.Clip(q.node.matches), writeMatch{source, on})
	return q
}

// UnscopedOnly declares a deletion usable only on an unscoped session.
func (q DeleteStatement) UnscopedOnly() DeleteStatement { q.node.unscoped = true; return q }

// AllowUnscoped registers both the column-scoped and unscoped forms.
func (q DeleteStatement) AllowUnscoped() DeleteStatement { q.node.allowUnscoped = true; return q }

// Budget overrides the default shape registration budget (256).
func (q DeleteStatement) Budget(n int) DeleteStatement { q.node.budget = n; return q }

// With attaches common tables to the outer DELETE.
func (q DeleteStatement) With(tables ...CommonTable) DeleteStatement {
	q.node.tables = slices.Concat(q.node.tables, tables)
	return q
}

// --- Returning & Modifying CTE Constructors ---

type writeResult struct{ node writeDeclaration }

func (q writeResult) resultNode() statementNode { return q.node }

// WithReturning adds one ordered result projection to a write. No read limit
// or extra execution is introduced. Exported fields support intermediate CTEs.
func WithReturning(query WriteStatement, fields ...Projection) ResultStatement {
	if isNilBound(query) {
		return writeResult{writeDeclaration{err: fmt.Errorf("tabula: RETURNING requires a write")}}
	}
	node, ok := query.writeNode().(writeDeclaration)
	if !ok {
		return writeResult{writeDeclaration{err: fmt.Errorf("tabula: unsupported RETURNING write")}}
	}
	node.returning = slices.Clone(fields)
	if len(fields) == 0 {
		node.err = fmt.Errorf("tabula: RETURNING requires at least one field")
	}
	return writeResult{node}
}

// WriteCTE declares a modifying common table whose RETURNING schema may be
// referenced by later common tables and the outer statement. Reuse preserves
// the same effect identity; independent writes to one physical table fail.
func WriteCTE(name string, query ResultStatement) CommonTable {
	if isNilBound(query) {
		return commonTableFromStatement(name, writeDeclaration{err: fmt.Errorf("tabula: WriteCTE requires a write result")})
	}
	node, ok := query.resultNode().(writeDeclaration)
	if !ok || len(node.returning) == 0 {
		return commonTableFromStatement(name, writeDeclaration{err: fmt.Errorf("tabula: WriteCTE requires a modifying RETURNING statement")})
	}
	node.id = new(statementEffectIdentity)
	return commonTableFromStatement(name, node)
}

// EffectCTE declares an effect-only modifying common table. It executes even
// when unreferenced and cannot be used as a FROM source.
func EffectCTE(name string, query WriteStatement) CommonTable {
	if isNilBound(query) {
		return commonTableFromStatement(name, writeDeclaration{err: fmt.Errorf("tabula: EffectCTE requires a write")})
	}
	node, ok := query.writeNode().(writeDeclaration)
	if !ok {
		return commonTableFromStatement(name, writeDeclaration{err: fmt.Errorf("tabula: EffectCTE requires a modifying statement")})
	}
	node.id = new(statementEffectIdentity)
	return commonTableFromStatement(name, node)
}

// --- Plan Registration Entry Points ---

// DefineWrite registers a write owned by its outer physical target. It panics
// on declaration errors; the Try partner publishes nothing on failure.
func DefineWrite[T, S any](owner RowSource[T, S], name string, query WriteStatement, observe ...tabula.StatementOption) *WritePlan[S] {
	p, err := TryDefineWrite(owner, name, query, observe...)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineWrite atomically registers all declared scope, set, filter, and batch forms.
func TryDefineWrite[T, S any](owner RowSource[T, S], name string, query WriteStatement, observe ...tabula.StatementOption) (*WritePlan[S], error) {
	if owner.owner == nil || isNilBound(query) {
		return nil, fmt.Errorf("tabula: DefineWrite requires a declared owner and write")
	}
	node, ok := query.writeNode().(writeDeclaration)
	if !ok || node.target.rel != owner.rel || len(node.returning) != 0 {
		return nil, fmt.Errorf("tabula: DefineWrite owner must be the outer physical target")
	}
	if node.unscoped && node.allowUnscoped {
		return nil, fmt.Errorf("tabula: UnscopedOnly and AllowUnscoped cannot be combined")
	}
	nodes, batch, hasSets, err := writeForms(node)
	if err != nil {
		return nil, err
	}
	spec := RowFilter{
		Optional:      node.optional,
		AllowUnscoped: node.allowUnscoped,
		Budget:        node.budget,
		Observe:       observe,
	}
	family, err := compileWriteFamily(owner.owner, nil, name, nodes, node.unscoped, spec, false)
	if err != nil {
		return nil, err
	}
	p := &WritePlan[S]{
		family:  family,
		batch:   batch,
		hasSets: hasSets,
		bindCall: func(session tabula.Session[S], shape *compiledShape, method tabula.CallMethod, values []Binding) (tabula.AuthorizedStatement, error) {
			return bindShapeCall(owner.owner, shape, session, method, values, family.meta.Quiet, false)
		},
		validate: func(session tabula.Session[S], shape *compiledShape, method tabula.CallMethod, values []Binding) error {
			return validateWriteBindings(owner.owner, session, shape, method, values)
		},
	}
	p.bind = func(session tabula.Session[S]) *BoundWritePlan[S] {
		execution := bindRowExecution(owner.owner, family, session)
		return bindWritePlan(p, session, execution)
	}
	return p, nil
}

// DefineReturning registers a write result. A read-only SELECT is rejected,
// even if supplied through the sealed ResultStatement interface.
func DefineReturning[T, S any](out *tabula.View[T, S], name string, query ResultStatement, observe ...tabula.StatementOption) *ReturningPlan[T, S] {
	p, err := TryDefineReturning(out, name, query, observe...)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineReturning atomically registers all write-result forms.
func TryDefineReturning[T, S any](out *tabula.View[T, S], name string, query ResultStatement, observe ...tabula.StatementOption) (*ReturningPlan[T, S], error) {
	owner := planView(out)
	if owner == nil || isNilBound(query) {
		return nil, fmt.Errorf("tabula: DefineReturning requires an output view and result statement")
	}
	return compileReturning(owner, nil, name, query.resultNode(), observe)
}

// DefineTableReturning decodes selected target fields into the mapped table's
// row type. Unselected fields retain their Go zero values.
func DefineTableReturning[T, S any](source RowSource[T, S], name string, query WriteStatement,
	selection TableSelection, observe ...tabula.StatementOption,
) *ReturningPlan[T, S] {
	p, err := TryDefineTableReturning(source, name, query, selection, observe...)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineTableReturning registers a partial mapped write result atomically.
func TryDefineTableReturning[T, S any](source RowSource[T, S], name string, query WriteStatement,
	selection TableSelection, observe ...tabula.StatementOption,
) (*ReturningPlan[T, S], error) {
	if source.owner == nil || isNilBound(query) {
		return nil, fmt.Errorf("tabula: mapped RETURNING requires a declared source and write")
	}
	n, ok := query.writeNode().(writeDeclaration)
	if !ok || n.target.rel != source.rel {
		return nil, fmt.Errorf("tabula: mapped RETURNING source must be the write target")
	}
	indexes, projections, err := source.tableProjection(selection)
	if err != nil {
		return nil, err
	}
	n.returning = projections
	return compileReturning(source.owner, indexes, name, n, observe)
}

func compileReturning[T, S any](owner *descriptor[T, S], indexes []int, name string, node statementNode,
	observe []tabula.StatementOption,
) (*ReturningPlan[T, S], error) {
	nodes := map[string]statementNode{"write": node}
	var batch *writeBatch
	var hasSets bool
	unscoped := false
	spec := RowFilter{Observe: observe}
	if write, ok := node.(writeDeclaration); ok {
		if write.unscoped && write.allowUnscoped {
			return nil, fmt.Errorf("tabula: UnscopedOnly and AllowUnscoped cannot be combined")
		}
		var err error
		nodes, batch, hasSets, err = writeForms(write)
		if err != nil {
			return nil, err
		}
		unscoped = write.unscoped
		spec.Optional = write.optional
		spec.AllowUnscoped = write.allowUnscoped
		spec.Budget = write.budget
	}
	if read, ok := node.(ReadSelect); ok {
		if read.list != nil || read.forms != (ReadForms{}) {
			return nil, fmt.Errorf("tabula: write results cannot contain read execution families")
		}
		spec.AllowUnscoped = read.unscoped
	}
	family, err := compileWriteFamily(owner, indexes, name, nodes, unscoped, spec, true)
	if err != nil {
		return nil, err
	}
	return &ReturningPlan[T, S]{owner: owner, indexes: slices.Clone(indexes), family: family, batch: batch, hasSets: hasSets}, nil
}

package plan

import (
	"fmt"
	"slices"

	"github.com/0xJean/tabula"
)

type RowAssignment struct {
	field *fieldRef
	part  expressionPart
	valid bool
}

func Assign[V any](field Field[V], value Expr[V]) RowAssignment {
	return RowAssignment{field.ref, value.part, sameSQLType(typeID(field.kind), typeID(value.kind)) &&
		field.ref != nil && (!value.nullable || field.ref.nullable)}
}

type defaultAssignment struct{}

func (defaultAssignment) render(*typedCompiler) (string, error) {
	return "", fmt.Errorf("tabula: DEFAULT is legal only as a write assignment")
}

func DefaultOf[V any](field Field[V]) RowAssignment {
	return RowAssignment{field: field.ref, part: defaultAssignment{}, valid: field.ref != nil}
}

type RowSet struct {
	Name        string
	Assignments []RowAssignment
}

type RowVersion struct {
	field *fieldRef
	input *typedInput
	valid bool
}

func ExpectVersion[V any](field Field[V], expected Slot[V]) RowVersion {
	return RowVersion{field.ref, expected.input, sameSQLType(typeID(field.kind), typeID(expected.kind))}
}

type WriteChoice struct {
	Set     string
	Filters []string
}

type InsertStatement struct{ node writeDeclaration }

type UpdateStatement struct{ node writeDeclaration }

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

func InsertInto[T, S any](src RowSource[T, S]) InsertStatement {
	return InsertStatement{newWriteDeclaration(src, "INSERT")}
}

func UpdateOf[T, S any](src RowSource[T, S]) UpdateStatement {
	return UpdateStatement{newWriteDeclaration(src, "UPDATE")}
}

func DeleteFrom[T, S any](src RowSource[T, S]) DeleteStatement {
	return DeleteStatement{newWriteDeclaration(src, "DELETE")}
}

func (q InsertStatement) writeNode() statementNode { return q.node }
func (q UpdateStatement) writeNode() statementNode { return q.node }
func (q DeleteStatement) writeNode() statementNode { return q.node }

func (q InsertStatement) Values(values ...RowAssignment) InsertStatement {
	q.node.rows = append(slices.Clip(q.node.rows), slices.Clone(values))
	return q
}

func (q InsertStatement) DefaultValues() InsertStatement {
	q.node.defaults = true
	return q
}

func (q InsertStatement) Columns(first RowColumn, rest ...RowColumn) InsertStatement {
	q.node.insert = slices.Concat([]RowColumn{first}, rest)
	return q
}

func (q InsertStatement) FromSelect(query ReadSelect) InsertStatement {
	q.node.selection = &query
	return q
}

func (q InsertStatement) Batch(first int, rest ...int) InsertStatement {
	q.node.batch = slices.Concat([]int{first}, rest)
	return q
}

func (q InsertStatement) Version(version RowVersion) InsertStatement {
	q.node.version = version
	return q
}

func (q InsertStatement) UnscopedOnly() InsertStatement { q.node.unscoped = true; return q }

func (q InsertStatement) With(tables ...CommonTable) InsertStatement {
	q.node.tables = slices.Concat(q.node.tables, tables)
	return q
}

type ConflictTarget struct {
	columns      []RowColumn
	constraint   string
	predicate    Pred
	predicateSet bool
	declared     bool
}

func ConflictColumns(first RowColumn, rest ...RowColumn) ConflictTarget {
	return ConflictTarget{columns: slices.Concat([]RowColumn{first}, rest), declared: true}
}

func ConflictConstraint(name string) ConflictTarget {
	return ConflictTarget{constraint: name, declared: true}
}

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

func (q InsertStatement) OnConflict(target ConflictTarget) InsertStatement {
	target.declared = true
	q.node.conflict.target = target
	return q
}

func (q InsertStatement) DoNothing() InsertStatement {
	q.node.conflict.mode = "NOTHING"
	q.node.conflict.set = nil
	return q
}

func (q InsertStatement) DoUpdate(first RowAssignment, rest ...RowAssignment) InsertStatement {
	q.node.conflict.mode = "UPDATE"
	q.node.conflict.set = slices.Concat([]RowAssignment{first}, rest)
	return q
}

func (q InsertStatement) UpdateWhere(first Pred, rest ...Pred) InsertStatement {
	q.node.conflict.where = slices.Concat(q.node.conflict.where, []Pred{first}, rest)
	return q
}

type excludedReference struct{ field *fieldRef }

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

func (q UpdateStatement) Set(first RowAssignment, rest ...RowAssignment) UpdateStatement {
	q.node.set = slices.Concat([]RowAssignment{first}, rest)
	return q
}

func (q UpdateStatement) Sets(first RowSet, rest ...RowSet) UpdateStatement {
	q.node.sets = slices.Concat(q.node.sets, []RowSet{first}, rest)
	return q
}

func (q UpdateStatement) Where(first Pred, rest ...Pred) UpdateStatement {
	q.node.where = slices.Concat(q.node.where, []Pred{first}, rest)
	return q
}

func (q UpdateStatement) Optional(preds ...RowPredicate) UpdateStatement {
	q.node.optional = slices.Concat(q.node.optional, preds)
	return q
}

func (q UpdateStatement) AllRows() UpdateStatement { q.node.all = true; return q }

func (q UpdateStatement) Version(version RowVersion) UpdateStatement {
	q.node.version = version
	return q
}

func (q UpdateStatement) From(source ReadSource, on Pred) UpdateStatement {
	q.node.matches = append(slices.Clip(q.node.matches), writeMatch{source, on})
	return q
}

func (q UpdateStatement) UnscopedOnly() UpdateStatement { q.node.unscoped = true; return q }

func (q UpdateStatement) AllowUnscoped() UpdateStatement { q.node.allowUnscoped = true; return q }

func (q UpdateStatement) Budget(n int) UpdateStatement { q.node.budget = n; return q }

func (q UpdateStatement) With(tables ...CommonTable) UpdateStatement {
	q.node.tables = slices.Concat(q.node.tables, tables)
	return q
}

func (q DeleteStatement) Where(first Pred, rest ...Pred) DeleteStatement {
	q.node.where = slices.Concat(q.node.where, []Pred{first}, rest)
	return q
}

func (q DeleteStatement) Optional(preds ...RowPredicate) DeleteStatement {
	q.node.optional = slices.Concat(q.node.optional, preds)
	return q
}

func (q DeleteStatement) AllRows() DeleteStatement { q.node.all = true; return q }

func (q DeleteStatement) Version(version RowVersion) DeleteStatement {
	q.node.version = version
	return q
}

func (q DeleteStatement) Using(source ReadSource, on Pred) DeleteStatement {
	q.node.matches = append(slices.Clip(q.node.matches), writeMatch{source, on})
	return q
}

func (q DeleteStatement) UnscopedOnly() DeleteStatement { q.node.unscoped = true; return q }

func (q DeleteStatement) AllowUnscoped() DeleteStatement { q.node.allowUnscoped = true; return q }

func (q DeleteStatement) Budget(n int) DeleteStatement { q.node.budget = n; return q }

func (q DeleteStatement) With(tables ...CommonTable) DeleteStatement {
	q.node.tables = slices.Concat(q.node.tables, tables)
	return q
}

type writeResult struct{ node writeDeclaration }

func (q writeResult) resultNode() statementNode { return q.node }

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

func DefineWrite[T, S any](owner RowSource[T, S], name string, query WriteStatement, observe ...tabula.StatementOption) *WritePlan[S] {
	p, err := TryDefineWrite(owner, name, query, observe...)
	if err != nil {
		panic(err)
	}
	return p
}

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

func DefineReturning[T, S any](out *tabula.View[T, S], name string, query ResultStatement, observe ...tabula.StatementOption) *ReturningPlan[T, S] {
	p, err := TryDefineReturning(out, name, query, observe...)
	if err != nil {
		panic(err)
	}
	return p
}

func TryDefineReturning[T, S any](out *tabula.View[T, S], name string, query ResultStatement, observe ...tabula.StatementOption) (*ReturningPlan[T, S], error) {
	owner := planView(out)
	if owner == nil || isNilBound(query) {
		return nil, fmt.Errorf("tabula: DefineReturning requires an output view and result statement")
	}
	return compileReturning(owner, nil, name, query.resultNode(), observe)
}

func DefineTableReturning[T, S any](source RowSource[T, S], name string, query WriteStatement,
	selection TableSelection, observe ...tabula.StatementOption,
) *ReturningPlan[T, S] {
	p, err := TryDefineTableReturning(source, name, query, selection, observe...)
	if err != nil {
		panic(err)
	}
	return p
}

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

package plan

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/internal/planrt"
)

type occurrence struct {
	issuer      *statementIssuer
	entry       *registration
	table       physicalName
	alias       string
	scope       tabula.RelationScope
	scopeColumn string
	scopeSecret bool
	scopeGoType reflect.Type
	mode        tabula.WriteMode
	readOnly    bool
	allowDelete bool
	canUpdate   func(string) bool
}

// Rel identifies one occurrence of a physical table in a query. Two occurrences
// are distinct even when they use the same descriptor and alias.
type Rel[T any] struct {
	source *occurrence
	column func(string) (column[T], bool)
	rows   func() (rowSource, error)
}

// FromTable declares an occurrence of a registered, schema-qualified Table.
// The requested strategy must match the descriptor's declared enforcement.
func FromTable[T, K, S any](t *tabula.Table[T, K, S], alias string, scope tabula.RelationScope) Rel[T] {
	tb := planTable(t)
	if tb == nil || tb.Entry == nil || !typedIdent(alias) {
		panic("plan.FromTable: a registered table and valid alias are required")
	}
	declaredScope := relationScopeFromKind(tb.RelationScopeKind)
	if tb.RelationScopeKind == 0 || scope != declaredScope {
		panic("plan.FromTable: scope does not match the table declaration")
	}
	name, err := parsePhysicalName(tb.Name)
	if err != nil {
		panic(err)
	}
	src := &occurrence{
		issuer: tb.Issuer, entry: tb.Entry, table: name, alias: alias, scope: scope,
		mode: tabula.WriteMode(tb.WriteMode), readOnly: tb.ReadOnly, allowDelete: tb.AllowDelete, canUpdate: tb.AllowsUpdate,
	}
	if tb.ScopeIdx >= 0 {
		src.scopeColumn = tb.Columns[tb.ScopeIdx].Name
		src.scopeSecret = tb.Columns[tb.ScopeIdx].Secret
		src.scopeGoType = tb.Columns[tb.ScopeIdx].GoType
	}
	state := &struct {
		once sync.Once
		src  rowSource
		err  error
	}{}
	return Rel[T]{source: src, rows: func() (rowSource, error) {
		state.once.Do(func() { state.src, state.err = tableRowSource(tb, src, nil, nil) })
		return state.src, state.err
	}, column: func(name string) (column[T], bool) {
		i, ok := tb.ByName[name]
		if !ok {
			return column[T]{}, false
		}
		return tb.Columns[i], true
	}}
}

func (src *occurrence) checkCommand(command string) error {
	var allowed bool
	switch command {
	case "SELECT":
		allowed = src.mode == tabula.WriteDefault || src.mode == tabula.WriteUpdateOnly
	case "INSERT":
		allowed = src.mode == tabula.WriteDefault || src.mode == tabula.WriteInsertOnly
	case "UPDATE":
		allowed = src.mode == tabula.WriteDefault || src.mode == tabula.WriteUpdateOnly
	case "DELETE":
		allowed = src.mode == tabula.WriteDefault && src.allowDelete
	default:
		return fmt.Errorf("tabula: unsupported command %q for %s", command, src.table.SQL())
	}
	if command != "SELECT" && src.readOnly {
		return fmt.Errorf("%w: %s on %s", tabula.ErrReadOnly, command, src.table.SQL())
	}
	if !allowed {
		return fmt.Errorf("%w: %s on %s", tabula.ErrOperationDenied, command, src.table.SQL())
	}
	return nil
}

type fieldRef struct {
	source   *occurrence
	name     string
	kind     catalogType
	nullable bool
	secret   bool
}

// Field is a typed column on exactly one relation occurrence.
type Field[V any] struct {
	ref  *fieldRef
	kind tabula.PGType[V]
}

// Column retains the field's occurrence and type in a heterogeneous column list.
func (f Field[V]) Column() RowColumn { return RowColumn{ref: f.ref} }

// RowColumn identifies a typed physical column in selections, conflict targets
// or GROUP BY lists.
type RowColumn struct{ ref *fieldRef }

func matchesColumnType(field, value reflect.Type) bool {
	return field != nil && value != nil && (field == value || field.Kind() == reflect.Pointer && field.Elem() == value)
}

// FieldOf resolves a descriptor column at definition time. The Go value type
// must match. A pointer field may be read as its nullable element type.
func FieldOf[R, V any](r Rel[R], name string, kind tabula.PGType[V]) Field[V] {
	id := typeID(kind)
	if r.source == nil || r.column == nil || id.GoType == nil {
		panic("plan.FieldOf: an occurrence and a valid type are required")
	}
	c, ok := r.column(name)
	if !ok || !typedIdent(name) {
		panic(fmt.Sprintf("plan.FieldOf: unknown column %q", name))
	}
	if !matchesColumnType(c.GoType, id.GoType) {
		panic(fmt.Sprintf("plan.FieldOf: column %q holds %v, declared %v", name, c.GoType, id.GoType))
	}
	return Field[V]{ref: columnTypedRef(c, r.source, id), kind: kind}
}

// Slot is the identity of a typed input. Reusing it in a statement reuses the
// parameter position. Two Input calls always allocate distinct inputs.
type Slot[V any] struct {
	input *typedInput
	kind  tabula.PGType[V]
}

type typedInput struct {
	name   string
	kind   catalogType
	secret bool
	fixed  *int64
}

// Input declares one named input at definition time.
func Input[V any](name string, kind tabula.PGType[V]) Slot[V] {
	id := typeID(kind)
	if !typedIdent(name) || id.GoType == nil {
		panic("plan.Input: a named input and a PostgreSQL type are required")
	}
	return Slot[V]{input: &typedInput{name: name, kind: id}, kind: kind}
}

// Binding supplies the canonical value of one Slot. It can be reused across
// statements and sessions. Byte and array inputs snapshot their slice
// containers. Custom encoders own the stability of other returned values.
type Binding struct {
	input *typedInput
	value any
	err   error
}

func bindCatalogValue(kind catalogType, input *typedInput, value any) Binding {
	encoded, err := kind.EncodeValue(value)
	if err != nil {
		return Binding{input: input, err: err}
	}
	return Binding{input: input, value: encoded}
}

// BindValue pairs an input with a value of its declared Go type, running its
// encoder once. An encoding error is reported before a statement uses it.
func BindValue[V any](slot Slot[V], value V) Binding {
	return bindCatalogValue(typeID(slot.kind), slot.input, value)
}

// parameterLayout is built in emitted SQL order and frozen with a shape.
// A scope value, when needed, always occupies $1. The nil input is private
// to the scope slot and can never be supplied by a caller binding.
type parameterLayout struct {
	scoped    bool
	scopeType catalogType
	positions map[*typedInput]int
	order     []*typedInput
	limits    map[*typedInput]int64
}

func newParameterLayout(scoped bool) *parameterLayout {
	return &parameterLayout{scoped: scoped, positions: make(map[*typedInput]int)}
}

func (l *parameterLayout) parameter(input *typedInput) (string, error) {
	if input == nil {
		return "", fmt.Errorf("tabula: undeclared input")
	}
	position, ok := l.positions[input]
	if !ok {
		position = len(l.order)
		if l.scoped {
			position++
		}
		if position >= 65535 {
			return "", fmt.Errorf("tabula: PostgreSQL parameter limit exceeded")
		}
		l.positions[input] = position
		l.order = append(l.order, input)
	}
	return "$" + strconv.Itoa(position+1), nil
}

func (l *parameterLayout) snapshotName(input *typedInput) string {
	// Every parameter label carries its 1-based position so independent
	// declarations remain unambiguous and values stay private.
	return "@" + strconv.Itoa(l.positions[input]+1) + ":" + input.name
}

func (l *parameterLayout) frozen() *parameterLayout {
	return &parameterLayout{scoped: l.scoped, scopeType: l.scopeType, positions: maps.Clone(l.positions), order: slices.Clone(l.order), limits: maps.Clone(l.limits)}
}

func (l *parameterLayout) bind(scope any, bindings []Binding) ([]any, error) {
	count := len(l.order)
	if l.scoped {
		count++
	}
	args := make([]any, count)
	if l.scoped {
		args[0] = scope
	}
	seen := make([]bool, count)
	for _, b := range bindings {
		index, ok := l.positions[b.input]
		if !ok {
			return nil, fmt.Errorf("tabula: binding does not belong to this shape")
		}
		if seen[index] {
			return nil, fmt.Errorf("tabula: duplicate binding for %q", b.input.name)
		}
		if b.err != nil {
			return nil, fmt.Errorf("tabula: encode input %q: %w", b.input.name, b.err)
		}
		seen[index] = true
		args[index] = b.input.kind.Snapshot(b.value)
	}
	for _, input := range l.order {
		if input.fixed != nil {
			args[l.positions[input]] = *input.fixed
			seen[l.positions[input]] = true
		}
		if !seen[l.positions[input]] {
			return nil, fmt.Errorf("tabula: missing binding for %q", input.name)
		}
	}
	for input, ceiling := range l.limits {
		value, ok := args[l.positions[input]].(int64)
		if !ok || value < 0 || value > ceiling {
			return nil, fmt.Errorf("tabula: limit %q must be between zero and %d", input.name, ceiling)
		}
	}
	return args, nil
}

// ColumnMapping overrides one table column's type. Construct it with ColumnType.
type ColumnMapping struct {
	name string
	typ  planrt.DefaultType
}

// ColumnType declares the exact PostgreSQL type and input codec of a column.
// Its Go type must match the field or the element of a pointer field.
func ColumnType[V any](name string, kind tabula.PGType[V]) ColumnMapping {
	return ColumnMapping{name: name, typ: defaultInfo(tabula.TypeMapping(kind))}
}

func columnDefaultType[T any](col column[T], defaults map[reflect.Type]planrt.DefaultType) planrt.DefaultType {
	t := col.GoType
	if d, ok := defaults[t]; ok {
		return d
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
		if d, ok := defaults[t]; ok {
			return d
		}
	}
	if col.NeedsColumnType {
		return planrt.DefaultType{}
	}
	switch t {
	case reflect.TypeFor[bool]():
		return defaultInfo(tabula.TypeMapping(Bool()))
	case reflect.TypeFor[int16]():
		return defaultInfo(tabula.TypeMapping(tabula.CatalogType[int16]("pg_catalog", "int2", nil)))
	case reflect.TypeFor[int32]():
		return defaultInfo(tabula.TypeMapping(Int4()))
	case reflect.TypeFor[int64]():
		return defaultInfo(tabula.TypeMapping(Int8()))
	case reflect.TypeFor[float32]():
		return defaultInfo(tabula.TypeMapping(tabula.CatalogType[float32]("pg_catalog", "float4", nil)))
	case reflect.TypeFor[float64]():
		return defaultInfo(tabula.TypeMapping(tabula.CatalogType[float64]("pg_catalog", "float8", nil)))
	case reflect.TypeFor[string]():
		return defaultInfo(tabula.TypeMapping(Text()))
	case reflect.TypeFor[[]byte]():
		return defaultInfo(tabula.TypeMapping(tabula.CatalogType[[]byte]("pg_catalog", "bytea", nil)))
	case reflect.TypeFor[time.Time]():
		return defaultInfo(tabula.TypeMapping(Timestamptz()))
	default:
		return planrt.DefaultType{}
	}
}

func columnTypedRef[T any](col column[T], src *occurrence, kind catalogType) *fieldRef {
	return &fieldRef{source: src, name: col.Name, kind: kind, nullable: col.Nullable, secret: col.Secret}
}

// TableLayout holds the column types and scan targets of one registered table.
// Multiple aliases share the immutable layout and have distinct occurrences.
type TableLayout[T, S any] struct {
	owner *descriptor[T, S]
	types []planrt.DefaultType
	as    func(string) RowSource[T, S]
}

// MapTable declares a layout for a registered physical table. It panics on
// invalid declarations. Mapping or aliasing a table registers no statements.
func MapTable[T, K, S any](table *tabula.Table[T, K, S], overrides ...ColumnMapping) *TableLayout[T, S] {
	layout, err := TryMapTable(table, overrides...)
	if err != nil {
		panic(err)
	}
	return layout
}

// TryMapTable checks column overrides and resolves conventional types. Fields
// without a mapping can be omitted from a projection. A scope or soft-delete
// field used by the source must have a mapping.
func TryMapTable[T, K, S any](table *tabula.Table[T, K, S], overrides ...ColumnMapping) (*TableLayout[T, S], error) {
	tb := planTable(table)
	if tb == nil || tb.Entry == nil || tb.RelationScopeKind == 0 {
		return nil, fmt.Errorf("plan.MapTable: a registered physical table with a declared scope is required")
	}
	if _, err := parsePhysicalName(tb.Name); err != nil {
		return nil, err
	}
	declaredScope := relationScopeFromKind(tb.RelationScopeKind)
	types := make([]planrt.DefaultType, len(tb.Columns))
	for _, o := range overrides {
		i, ok := tb.ByName[o.name]
		if !ok || !typedIdent(o.name) {
			return nil, fmt.Errorf("plan.MapTable: unknown column %q", o.name)
		}
		if types[i].Kind.GoType != nil {
			return nil, fmt.Errorf("plan.MapTable: duplicate type for column %q", o.name)
		}
		field, value := tb.Columns[i].GoType, o.typ.Kind.GoType
		if !matchesColumnType(field, value) {
			return nil, fmt.Errorf("plan.MapTable: column %q holds %s, declared %v", o.name, field, value)
		}
		types[i] = o.typ
	}
	for i, col := range tb.Columns {
		if types[i].Kind.GoType == nil {
			types[i] = columnDefaultType(col, tb.DefaultTypes)
		}
		if i == tb.DeletedIdx || i == tb.ScopeIdx && declaredScope == tabula.ByScopeColumn() {
			if !typedIdent(col.Name) || types[i].Kind.GoType == nil {
				return nil, fmt.Errorf("plan.MapTable: declare a PostgreSQL type for column %q", col.Name)
			}
		}
	}
	var live rowLivePolicy
	if tb.DeletedIdx >= 0 {
		var err error
		live, err = deleteRowLivePolicy(tb.Delete, types[tb.DeletedIdx].Kind)
		if err != nil {
			return nil, err
		}
	}
	as := func(alias string) RowSource[T, S] {
		rel := FromTable(table, alias, declaredScope)
		src, err := tableRowSource(tb, rel.source, types, &live)
		if err != nil {
			panic(err)
		}
		rel.rows = func() (rowSource, error) { return src, nil }
		return RowSource[T, S]{owner: tb.Owner, relation: rel, types: types, rowSource: src}
	}
	return &TableLayout[T, S]{owner: tb.Owner, types: types, as: as}, nil
}

// As creates a fresh occurrence using the table's declared scope and live-row
// policy. Reuse the returned source for fields, projections and joins.
func (layout *TableLayout[T, S]) As(alias string) RowSource[T, S] {
	if layout == nil || layout.as == nil {
		panic("plan.TableLayout.As: a declared layout is required")
	}
	return layout.as(alias)
}

// TableField identifies a typed column of one registered table across aliases.
type TableField[T, V any] struct {
	issuer *statementIssuer
	entry  *registration
	col    column[T]
	kind   tabula.PGType[V]
}

// MappedColumn resolves a layout field once. V must match its declared value
// type. A pointer field mapped through its element is referenced with that
// element type and retains its SQL nullability.
func MappedColumn[V, T, S any](layout *TableLayout[T, S], name string) TableField[T, V] {
	if layout == nil || layout.owner == nil {
		panic("plan.MappedColumn: a declared layout is required")
	}
	i, ok := layout.owner.ByName[name]
	if !ok || !typedIdent(name) {
		panic(fmt.Sprintf("plan.MappedColumn: unknown column %q", name))
	}
	d := layout.types[i]
	kind, ok := d.Typ.(tabula.PGType[V])
	if !ok {
		panic(fmt.Sprintf("plan.MappedColumn: column %q is mapped to %v, requested %s", name, d.Kind.GoType, reflect.TypeFor[V]()))
	}
	return TableField[T, V]{issuer: layout.owner.Issuer, entry: layout.owner.Entry,
		col: layout.owner.Columns[i], kind: kind}
}

// On selects this column on an occurrence of the same registered table.
func (f TableField[T, V]) On(rel Rel[T]) Field[V] {
	if rel.source == nil || rel.source.entry != f.entry || rel.source.issuer != f.issuer {
		panic("plan.TableField.On: the occurrence must belong to the mapped table")
	}
	return Field[V]{ref: columnTypedRef(f.col, rel.source, typeID(f.kind)), kind: f.kind}
}

// Input creates a distinct input with the field's declared type, codec and
// secret flag, including when its expression is used on another relation.
func (f TableField[T, V]) Input(name string) Slot[V] {
	slot := Input(name, f.kind)
	slot.input.secret = f.col.Secret
	return slot
}

// RowSource ties a single occurrence to its descriptor's keys and live-row policy.
type RowSource[T, S any] struct {
	owner    *descriptor[T, S]
	relation Rel[T]
	types    []planrt.DefaultType
	rowSource
}

// Rel returns this source's occurrence with its declared scope and live-row
// policy. Repeated calls identify the same occurrence.
func (src RowSource[T, S]) Rel() Rel[T] { return src.relation }

type rowSource struct {
	rel       *occurrence
	keys      []string
	protected map[string]bool
	scopeType catalogType
	deleted   *fieldRef
	rowLivePolicy
	version string
}

type rowLivePolicy struct {
	liveOp    string
	liveValue Binding
}

func deleteRowLivePolicy(d planrt.DeleteInfo, kind catalogType) (rowLivePolicy, error) {
	switch d.Kind {
	case planrt.DeleteTimestamp:
		return rowLivePolicy{liveOp: "IS NULL"}, nil
	case planrt.DeleteBool:
		if !sameSQLType(kind, typeID(Bool())) {
			return rowLivePolicy{}, fmt.Errorf("tabula: boolean soft deletion requires a pg_catalog.bool column")
		}
		return rowLivePolicy{liveOp: "= FALSE"}, nil
	case planrt.DeleteStatus:
		op, value := "<>", d.DeletedVal
		if d.AliveVal.IsValid() {
			op, value = "=", d.AliveVal
		}
		b := bindCatalogValue(kind, &typedInput{name: "@live", kind: kind}, value.Interface())
		if b.err != nil {
			return rowLivePolicy{}, fmt.Errorf("tabula: encoding the declared soft-delete value: %w", b.err)
		}
		return rowLivePolicy{liveOp: op, liveValue: b}, nil
	default:
		return rowLivePolicy{}, nil
	}
}

func tableRowSource[T, S any](tb *planrt.Table[T, S], rel *occurrence, types []planrt.DefaultType, live *rowLivePolicy) (rowSource, error) {
	if tb == nil || rel == nil || tb.Entry != rel.entry {
		return rowSource{}, fmt.Errorf("plan.MapTable: the occurrence must belong to the table")
	}
	src := rowSource{rel: rel, protected: make(map[string]bool)}
	for _, col := range tb.Columns {
		src.protected[col.Name] = !col.Updatable || col.Role == planrt.RoleVersion
		switch col.Role {
		case planrt.RoleKey:
			src.keys = append(src.keys, col.Name)
		case planrt.RoleVersion:
			src.version = col.Name
		}
	}
	special := func(i int) (*fieldRef, error) {
		col := tb.Columns[i]
		if !typedIdent(col.Name) {
			return nil, fmt.Errorf("plan.MapTable: invalid scope or soft-delete column %q", col.Name)
		}
		var kind catalogType
		if types != nil {
			kind = types[i].Kind
		} else {
			kind = columnDefaultType(col, tb.DefaultTypes).Kind
		}
		if kind.GoType == nil {
			return nil, fmt.Errorf("plan.MapTable: declare a PostgreSQL type for column %q with MapTable/ColumnType", col.Name)
		}
		return columnTypedRef(col, rel, kind), nil
	}
	if rel.scope == tabula.ByScopeColumn() {
		scope, err := special(tb.ScopeIdx)
		if err != nil {
			return rowSource{}, err
		}
		src.scopeType = scope.kind
	}
	if tb.DeletedIdx >= 0 {
		deleted, err := special(tb.DeletedIdx)
		if err != nil {
			return rowSource{}, err
		}
		src.deleted = deleted
		if live != nil {
			src.rowLivePolicy = *live
		} else {
			src.rowLivePolicy, err = deleteRowLivePolicy(tb.Delete, deleted.kind)
			if err != nil {
				return rowSource{}, err
			}
		}
	}
	return src, nil
}

func (src rowSource) where(c *typedCompiler, predicates []Pred) ([]string, error) {
	scope, err := c.scopePredicate(src.rel, src.scopeType)
	if err != nil {
		return nil, err
	}
	var terms []string
	if scope != "" {
		terms = append(terms, scope)
	}
	if src.deleted != nil {
		col, err := src.deleted.render(c)
		if err != nil {
			return nil, err
		}
		op := src.liveOp
		if op == "= FALSE" {
			op, err = c.comparisonOperator(src.deleted.kind, "=")
			op += " FALSE"
		} else {
			op, err = c.comparisonOperator(src.deleted.kind, op)
		}
		if err != nil {
			return nil, err
		}
		term := col + " " + op
		if src.liveValue.input != nil {
			value, err := src.liveValue.input.render(c)
			if err != nil {
				return nil, err
			}
			term += " " + value
		}
		terms = append(terms, "("+term+")")
	}
	for _, pred := range predicates {
		if err := checkRowExpr(pred.part, nil); err != nil {
			return nil, err
		}
		part, err := renderRowPredicate(c, pred)
		if err != nil {
			return nil, err
		}
		terms = append(terms, part)
	}
	return terms, nil
}

func whereSQL(terms []string) string {
	if len(terms) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(terms, " AND ")
}

// TableSelection is an ordered projection into a physical row struct.
// Construct it with SelectAll or SelectColumns.
type TableSelection struct {
	all     bool
	columns []RowColumn
}

// SelectAll projects every physical column in descriptor order.
func SelectAll() TableSelection { return TableSelection{all: true} }

// SelectColumns projects distinct columns of one occurrence in the supplied
// order. Each returned row has zero values for its unselected fields.
func SelectColumns(first RowColumn, rest ...RowColumn) TableSelection {
	return TableSelection{columns: slices.Concat([]RowColumn{first}, rest)}
}

func (src RowSource[T, S]) columnType(i int) catalogType {
	if src.types != nil {
		return src.types[i].Kind
	}
	col := src.owner.Columns[i]
	switch {
	case src.rel.scope == tabula.ByScopeColumn() && col.Name == src.rel.scopeColumn:
		return src.scopeType
	case src.deleted != nil && col.Name == src.deleted.name:
		return src.deleted.kind
	default:
		return columnDefaultType(col, src.owner.DefaultTypes).Kind
	}
}

func (src RowSource[T, S]) tableProjection(selection TableSelection) ([]int, []Projection, error) {
	columns := selection.columns
	if selection.all {
		columns = make([]RowColumn, len(src.owner.Columns))
		for i, col := range src.owner.Columns {
			kind := src.columnType(i)
			if kind.GoType == nil || !typedIdent(col.Name) {
				return nil, nil, fmt.Errorf("plan.TableSelection: column %q needs a catalog name and a declared PostgreSQL type", col.Name)
			}
			columns[i] = RowColumn{ref: columnTypedRef(col, src.rel, kind)}
		}
	}
	if len(columns) == 0 {
		return nil, nil, fmt.Errorf("plan.TableSelection: a table selection is required")
	}
	seen := make(map[string]bool, len(columns))
	indexes := make([]int, len(columns))
	project := make([]Projection, len(columns))
	for j, selected := range columns {
		f := selected.ref
		if f == nil || f.source != src.rel || seen[f.name] {
			return nil, nil, fmt.Errorf("plan.TableSelection: select distinct columns of the source occurrence")
		}
		seen[f.name] = true
		i := src.owner.ByName[f.name]
		if src.types != nil && !selection.all {
			mapped := src.types[i].Kind
			if mapped.GoType != nil {
				if !mapped.CompatibleColumn(f.kind) {
					return nil, nil, fmt.Errorf("plan.TableSelection: selected type conflicts with the layout for %q", f.name)
				}
				if f.kind.VarcharLength == 0 {
					f = columnTypedRef(src.owner.Columns[i], src.rel, mapped)
				}
			}
		}
		indexes[j] = i
		project[j] = Projection{
			target: src.owner.Entry, index: i, compatible: true, part: f, kind: f.kind, secret: f.secret,
			id:    new(queryFieldIdentity),
			field: tabula.ShapeField{Name: f.name, Type: f.kind.Qualified(), Nullable: f.nullable},
		}
	}
	return indexes, project, nil
}

// OutputField is a named projection target on a registered View.
type OutputField[V any] struct {
	target *registration
	name   string
	index  int
	kind   tabula.PGType[V]
	null   bool
	secret bool
	id     *queryFieldIdentity
}

// Output resolves a view column and checks its Go type at definition time.
func Output[T, S, V any](view *tabula.View[T, S], name string, kind tabula.PGType[V]) OutputField[V] {
	owner := planView(view)
	id := typeID(kind)
	if owner == nil || owner.Entry == nil || id.GoType == nil {
		panic("plan.Output: a registered view and a valid type are required")
	}
	i, ok := owner.ByName[name]
	if !ok || !typedIdent(name) {
		panic(fmt.Sprintf("plan.Output: unknown output %q", name))
	}
	col := owner.Columns[i]
	if col.GoType != id.GoType && (col.GoType.Kind() != reflect.Pointer || col.GoType.Elem() != id.GoType) {
		panic(fmt.Sprintf("plan.Output: output %q holds %v, declared %v", name, col.GoType, id.GoType))
	}
	return OutputField[V]{owner.Entry, name, i, kind, col.Nullable, col.Secret, new(queryFieldIdentity)}
}

// Projection assigns a typed expression to one output column.
type Projection struct {
	target     *registration
	index      int
	field      tabula.ShapeField
	part       expressionPart
	compatible bool
	kind       catalogType
	id         *queryFieldIdentity
	secret     bool
}

// Project pairs an output target with an expression of the same Go value type.
// Compilation also checks the PostgreSQL types, nullability and output order.
func Project[V any](target OutputField[V], value Expr[V]) Projection {
	targetID := typeID(target.kind)
	valID := typeID(value.kind)
	field := tabula.ShapeField{Name: target.name, Type: targetID.Qualified(), Nullable: value.nullable}
	compatible := sameSQLType(targetID, valID) && (!value.nullable || target.null)
	return Projection{target.target, target.index, field, value.part, compatible, valID, target.id, target.secret}
}

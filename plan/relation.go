package plan

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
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
	return Rel[T]{source: src, rows: func() (rowSource, error) { return tableRowSource(tb, src, nil, nil) }, column: func(name string) (column[T], bool) {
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
	names     map[string]*typedInput
	order     []*typedInput
	graph     bool
	limits    map[*typedInput]int64
}

func newParameterLayout(scoped bool) *parameterLayout {
	return &parameterLayout{scoped: scoped, positions: make(map[*typedInput]int), names: make(map[string]*typedInput)}
}

func (l *parameterLayout) parameter(input *typedInput) (string, error) {
	if input == nil {
		return "", fmt.Errorf("tabula: undeclared input")
	}
	if existing := l.names[input.name]; !l.graph && existing != nil && existing != input {
		return "", fmt.Errorf("tabula: distinct inputs share the name %q", input.name)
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
		l.names[input.name] = input
		l.order = append(l.order, input)
	}
	return "$" + strconv.Itoa(position+1), nil
}

func (l *parameterLayout) frozen() *parameterLayout {
	return &parameterLayout{scoped: l.scoped, scopeType: l.scopeType, positions: maps.Clone(l.positions), order: slices.Clone(l.order), graph: l.graph, limits: maps.Clone(l.limits)}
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
	var special []int
	for i, col := range tb.Columns {
		if types[i].Kind.GoType == nil {
			types[i] = columnDefaultType(col, tb.DefaultTypes)
		}
		if i == tb.DeletedIdx || i == tb.ScopeIdx && declaredScope == tabula.ByScopeColumn() {
			if !typedIdent(col.Name) || types[i].Kind.GoType == nil {
				return nil, fmt.Errorf("plan.MapTable: declare a PostgreSQL type for column %q", col.Name)
			}
			special = append(special, i)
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
		columns := make([]RowColumn, len(special))
		for j, i := range special {
			columns[j] = RowColumn{ref: columnTypedRef(tb.Columns[i], rel.source, types[i].Kind)}
		}
		src := newRowSource(tb, rel, columns, &live)
		src.types = types
		return src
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

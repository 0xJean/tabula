package plan

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/0xJean/tabula"
)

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

// DefineTableRows registers a read owned by its physical table and decodes
// into that table's row type. Supply at most one ReadForms declaration.
// It panics on a declaration error.
func DefineTableRows[T, S any](src RowSource[T, S], name string, spec RowsSpec, columns TableSelection, forms ...ReadForms) *RowsPlan[T, S] {
	p, err := TryDefineTableRows(src, name, spec, columns, forms...)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineTableRows registers every shape of a table-backed read together.
// An invalid source, selection or plan leaves the registry untouched.
func TryDefineTableRows[T, S any](src RowSource[T, S], name string, spec RowsSpec, columns TableSelection, forms ...ReadForms) (*RowsPlan[T, S], error) {
	if src.owner == nil || src.rel == nil {
		return nil, fmt.Errorf("plan.DefineTableRows: a declared row source is required")
	}
	var policy ReadForms
	switch len(forms) {
	case 0:
	case 1:
		policy = forms[0]
	default:
		return nil, fmt.Errorf("plan.DefineTableRows: supply at most one ReadForms declaration")
	}
	indexes, project, err := src.tableProjection(columns)
	if err != nil {
		return nil, err
	}
	return compileRowsPlan(src.owner, indexes, name, src, spec, policy, project)
}

func (src RowSource[T, S]) tableProjection(selection TableSelection) ([]int, []Projection, error) {
	columns := selection.columns
	if selection.all {
		columns = make([]RowColumn, len(src.owner.Columns))
		for i, col := range src.owner.Columns {
			kind := src.columnType(i)
			if kind.GoType == nil || !typedIdent(col.Name) {
				return nil, nil, fmt.Errorf("plan.DefineTableRows: column %q needs a catalog name and a declared PostgreSQL type", col.Name)
			}
			columns[i] = RowColumn{ref: columnTypedRef(col, src.rel, kind)}
		}
	}
	if len(columns) == 0 {
		return nil, nil, fmt.Errorf("plan.DefineTableRows: a table selection is required")
	}
	seen := make(map[string]bool, len(columns))
	indexes := make([]int, len(columns))
	project := make([]Projection, len(columns))
	for j, selected := range columns {
		f := selected.ref
		if f == nil || f.source != src.rel || seen[f.name] {
			return nil, nil, fmt.Errorf("plan.DefineTableRows: select distinct columns of the source occurrence")
		}
		seen[f.name] = true
		i := src.owner.ByName[f.name]
		if src.types != nil && !selection.all {
			mapped := src.types[i].Kind
			if mapped.GoType != nil {
				if !mapped.CompatibleColumn(f.kind) {
					return nil, nil, fmt.Errorf("plan.DefineTableRows: selected type conflicts with the layout for %q", f.name)
				}
				if f.kind.VarcharLength == 0 {
					f = columnTypedRef(src.owner.Columns[i], src.rel, mapped)
				}
			}
		}
		indexes[j] = i
		project[j] = Projection{target: src.owner.Entry, index: i, compatible: true, part: f, kind: f.kind, secret: f.secret,
			field: tabula.ShapeField{Name: f.name, Type: f.kind.Qualified(), Nullable: f.nullable}}
	}
	return indexes, project, nil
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

type projectedOrderValue struct{ alias, name string }

func (v projectedOrderValue) render(*typedCompiler) (string, error) {
	return typedQuote(v.alias) + "." + typedQuote(v.name), nil
}
func (v projectedOrderValue) expressionTraits() expressionTraits {
	return expressionTraits{identity: "result/" + v.alias + "/" + v.name}
}
func (v projectedOrderValue) nullableAfterJoin(map[*occurrence]bool) bool { return false }

func projectedRowOrder(o *rowOrdering, project []Projection, alias string) *rowOrdering {
	result := *o
	result.terms = slices.Clone(o.terms)
	for i := range result.terms {
		term := &result.terms[i]
		value := term.orderValue()
		for _, projection := range project {
			if sameExpression(projection.part, value.part) {
				term.field = nil
				term.expr = scalarOperand{projectedOrderValue{alias, projection.field.Name}, value.kind, o.termNullable(i)}
				break
			}
		}
	}
	return &result
}

// Original field-only group seeks are equivalent below GROUP BY and retain
// their snapshot. Computed or aggregate order values use the result boundary.
func complexRowOrder(o *rowOrdering, groups []RowColumn) bool {
	for _, group := range groups {
		if group.ref == nil {
			return true
		}
	}
	return slices.ContainsFunc(o.terms, func(t RowTerm) bool { return t.field == nil })
}

func (o *rowOrdering) needsResultProof(groups []RowColumn) bool {
	return complexRowOrder(o, groups) || slices.ContainsFunc(o.terms, func(t RowTerm) bool { return t.nulls != defaultNulls })
}

func rowGroupFields(groups []RowColumn) []GroupField {
	fields := make([]GroupField, len(groups))
	for i, group := range groups {
		fields[i] = group
	}
	return fields
}

// Unlocked row plans register an exact count for every filter choice.
func checkRowCountStability(spec RowsSpec) error {
	q := ReadSelect{group: rowGroupFields(spec.GroupBy), list: &ReadListSpec{Optional: spec.Optional}}
	if spec.Where.part != nil {
		q.where = []Pred{spec.Where}
	}
	return q.checkCountStability()
}

const defaultShapeBudget = 256

type shapeChoice struct {
	name   string
	values []string
}

type shapeAlternative struct{ choice, value string }

// enumerateShapes preserves option and alternative order. Reachability can
// exclude a whole prefix, for example when a selected operation has no order.
// It returns no partial list if the plan exceeds its registration budget.
func enumerateShapes(plan string, budget int, choices []shapeChoice, reachable func([]shapeAlternative) bool) ([][]shapeAlternative, error) {
	if budget == 0 {
		budget = defaultShapeBudget
	}
	if budget < 1 || plan == "" {
		return nil, fmt.Errorf("tabula: a plan name and positive shape budget are required")
	}
	names := make(map[string]bool)
	counts := make([]string, 0, len(choices))
	for _, c := range choices {
		if c.name == "" || names[c.name] || len(c.values) == 0 {
			return nil, fmt.Errorf("tabula: plan %q has an empty or duplicate choice %q", plan, c.name)
		}
		names[c.name] = true
		seen := make(map[string]bool)
		for _, v := range c.values {
			if v == "" || seen[v] {
				return nil, fmt.Errorf("tabula: plan %q choice %q has an empty or duplicate alternative %q", plan, c.name, v)
			}
			seen[v] = true
		}
		counts = append(counts, c.name+"="+strconv.Itoa(len(c.values)))
	}
	var rows [][]shapeAlternative
	path := make([]shapeAlternative, len(choices))
	var visit func(int) error
	visit = func(i int) error {
		if reachable != nil && !reachable(path[:i]) {
			return nil
		}
		if i == len(choices) {
			if len(rows) == budget {
				selected := make([]string, len(path))
				for j, alt := range path {
					selected[j] = alt.choice + "=" + alt.value
				}
				return fmt.Errorf("tabula: plan %q exceeds %d shapes at [%s], alternatives [%s]",
					plan, budget, strings.Join(selected, ", "), strings.Join(counts, ", "))
			}
			rows = append(rows, slices.Clone(path))
			return nil
		}
		for _, v := range choices[i].values {
			path[i] = shapeAlternative{choices[i].name, v}
			if err := visit(i + 1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(0); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("tabula: plan %q has no reachable shapes", plan)
	}
	return rows, nil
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

func (c *typedCompiler) project(owner *outputLayout, projections []Projection) ([]string, []tabula.ShapeField, error) {
	return c.projectFields(owner, projections, nil)
}

func (c *typedCompiler) projectFields(owner *outputLayout, projections []Projection, indexes []int) ([]string, []tabula.ShapeField, error) {
	if owner == nil || owner.entry == nil || len(projections) == 0 {
		return nil, nil, fmt.Errorf("tabula: a registered output and at least one projected field are required")
	}
	width := len(owner.secrets)
	if indexes != nil {
		width = len(indexes)
	}
	if len(projections) != width {
		return nil, nil, fmt.Errorf("tabula: expected %d projected fields, got %d", width, len(projections))
	}
	selects := make([]string, len(projections))
	fields := make([]tabula.ShapeField, len(projections))
	for i, projection := range projections {
		index := i
		if indexes != nil {
			index = indexes[i]
		}
		if index < 0 || index >= len(owner.secrets) || projection.target != owner.entry || projection.index != index || !projection.compatible || projection.part == nil {
			return nil, nil, fmt.Errorf("tabula: incompatible projection for output %q at position %d", projection.field.Name, i+1)
		}
		c.hasSecret = c.hasSecret || owner.secrets[index]
		part, err := projection.part.render(c)
		if err != nil {
			return nil, nil, err
		}
		selects[i] = part + " AS " + typedQuote(projection.field.Name)
		fields[i] = projection.field
	}
	return selects, fields, nil
}

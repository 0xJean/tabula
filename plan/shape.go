package plan

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/internal/planrt"
)

const defaultShapeBudget = 256

type shapeChoice struct {
	name   string
	values []string
}

type shapeAlternative struct{ choice, value string }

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

type RowPredicate struct {
	Name string
	When Pred
}

type RowFilter struct {
	Where         Pred
	Optional      []RowPredicate
	AllowUnscoped bool
	Budget        int
	Observe       []tabula.StatementOption
}

func rowLabel(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
			continue
		}
		return false
	}
	return true
}

type rowVariant struct{ scope, filters, form string }

type rowFamily struct {
	scope   tabula.RelationScope
	live    []Binding
	filters []string
	shapes  map[rowVariant]*compiledShape
	meta    stmtMeta
}

func (f *rowFamily) variant(unscoped bool, filters []string, form string) (*compiledShape, error) {
	enabled := make([]string, 0, len(filters))
	for _, name := range f.filters {
		if slices.Contains(filters, name) {
			enabled = append(enabled, name)
		}
	}
	scope := "global"
	switch f.scope {
	case tabula.ByScopeColumn():
		scope = "scoped"
		if unscoped {
			scope = "unscoped"
		}
	case tabula.ByRLS():
		scope = "rls"
	}
	shape := f.shapes[rowVariant{scope, strings.Join(enabled, "+"), form}]
	if len(enabled) != len(filters) || shape == nil {
		return nil, fmt.Errorf("tabula: unregistered row plan choice")
	}
	return shape, nil
}

func compileSourceFamily[T, S any](
	d *descriptor[T, S],
	name string,
	sources []rowSource,
	spec RowFilter,
	forms []string,
	reachable func([]shapeAlternative) bool,
	render func(*typedCompiler, string, []Pred) (string, tabula.StatementShape, error),
) (*rowFamily, error) {
	if d == nil || d.Entry == nil || !rowLabel(name) {
		return nil, fmt.Errorf("tabula: a registered owner and named plan are required")
	}
	family := &rowFamily{scope: tabula.Global(), shapes: make(map[rowVariant]*compiledShape), meta: ownerStatementMeta(d, "", spec.Observe)}
	var scopeType catalogType
	for _, src := range sources {
		if src.rel == nil || src.rel.issuer != d.Issuer {
			return nil, fmt.Errorf("tabula: plan source must belong to the owner's registry")
		}
		if src.rel.scope == tabula.ByScopeColumn() {
			if scopeType.GoType != nil && !sameSQLType(scopeType, src.scopeType) {
				return nil, fmt.Errorf("tabula: incompatible scope column types in plan %q", name)
			}
			if scopeType.GoType != nil && !d.HasScopeID && scopeType.Encoder != src.scopeType.Encoder {
				return nil, fmt.Errorf("tabula: joined scope columns must share an encoder or declare RegistryConfig.ScopeID in plan %q", name)
			}
			scopeType, family.scope = src.scopeType, tabula.ByScopeColumn()
		} else if src.rel.scope == tabula.ByRLS() && family.scope != tabula.ByScopeColumn() {
			family.scope = tabula.ByRLS()
		}
		if src.liveValue.input != nil && !slices.ContainsFunc(family.live, func(b Binding) bool { return b.input == src.liveValue.input }) {
			family.live = append(family.live, src.liveValue)
		}
	}
	scopes := []string{"global"}
	switch family.scope {
	case tabula.ByScopeColumn():
		scopes = []string{"scoped"}
		if spec.AllowUnscoped {
			scopes = append(scopes, "unscoped")
		}
	case tabula.ByRLS():
		scopes = []string{"rls"}
	}
	choices := []shapeChoice{{"scope", scopes}}
	for _, p := range spec.Optional {
		if !rowLabel(p.Name) || p.When.part == nil {
			return nil, fmt.Errorf("tabula: invalid optional predicate %q in plan %q", p.Name, name)
		}
		family.filters = append(family.filters, p.Name)
		choices = append(choices, shapeChoice{"filter." + p.Name, []string{"off", "on"}})
	}
	choices = append(choices, shapeChoice{"form", forms})
	paths, err := enumerateShapes(name, spec.Budget, choices, reachable)
	if err != nil {
		return nil, err
	}
	shapes := make([]*compiledShape, 0, len(paths))
	for _, path := range paths {
		scope, form := path[0].value, path[len(path)-1].value
		var enabled []string
		var predicates []Pred
		if spec.Where.part != nil {
			predicates = append(predicates, spec.Where)
		}
		for i, p := range spec.Optional {
			if path[i+1].value == "on" {
				enabled = append(enabled, p.Name)
				predicates = append(predicates, p.When)
			}
		}
		filters := strings.Join(enabled, "+")
		key := name + "." + scope + "." + form
		if filters != "" {
			key += ".where." + filters
		}
		c, err := newQueryCompiler(scope == "scoped", d.Issuer, sources)
		if err != nil {
			return nil, err
		}
		query, meta, err := render(c, form, predicates)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		if c.params.scoped && c.scopeType.GoType == nil {
			hasScoped := false
			for src := range c.usedSources {
				if src.scope == tabula.ByScopeColumn() {
					hasScoped = true
					break
				}
			}
			if !hasScoped {
				c, err = newQueryCompiler(false, d.Issuer, sources)
				if err != nil {
					return nil, err
				}
				query, meta, err = render(c, form, predicates)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", key, err)
				}
			}
		}
		c.hasSecret = c.hasSecret || family.meta.Secret
		shape, err := c.finishShape(key, query, scopeType, meta)
		if err != nil {
			return nil, err
		}
		shape.compiled.WriteEffects = statementEffects{Bits: uint8(meta.Effects)}
		for _, live := range family.live {
			if pos, ok := shape.layout.positions[live.input]; ok {
				shape.shape.Inputs[pos].Secret = true
			}
		}
		shapes = append(shapes, shape)
		family.shapes[rowVariant{scope, filters, form}] = shape
	}
	if err := registerShapes(d, name, shapes); err != nil {
		return nil, err
	}
	return family, nil
}

type compiledShape struct {
	compiled *planrt.CompiledShape
	sources  []*occurrence
	layout   *parameterLayout
	shape    tabula.StatementShape
	columns  map[physicalColumn]catalogType
}

func (s *compiledShape) checkSources(issuer *statementIssuer) error {
	used := make(map[string]bool)
	for _, src := range s.sources {
		if src == nil || src.issuer != issuer {
			return fmt.Errorf("tabula: shape %q refers to a foreign physical relation", s.compiled.Key)
		}
		table := src.table.SQL()
		found, updates := false, false
		for _, access := range s.shape.Access {
			if access.Relation == table {
				found = true
				if err := src.checkCommand(access.Command); err != nil {
					return err
				}
				if access.Command != "SELECT" && s.shape.Effects&tabula.EffectWrite == 0 {
					return fmt.Errorf("tabula: shape %q requires a write effect for %s", s.compiled.Key, access.Command)
				}
				updates = updates || access.Command == "UPDATE"
				if src.mode == tabula.WriteInsertOnly && len(s.shape.Result) > 0 &&
					(len(s.compiled.WriteEffects.Writes) == 0 || s.compiled.WriteEffects.Returns(src.table)) {
					return fmt.Errorf("%w: insert-only %s cannot return rows", tabula.ErrOperationDenied, table)
				}
			}
		}
		if !found {
			return fmt.Errorf("tabula: shape %q is missing access metadata for %s", s.compiled.Key, table)
		}
		used[table] = true
		if slices.Contains(s.shape.AnyColumnUpdate, table) {
			if err := src.checkCommand("UPDATE"); err != nil {
				return err
			}
		}
		if updates && src.mode == tabula.WriteUpdateOnly {
			if err := src.checkUpdateGrants(s.shape.Privileges); err != nil {
				return err
			}
		}
	}
	for _, access := range s.shape.Access {
		if !used[access.Relation] {
			return fmt.Errorf("tabula: shape %q names an undeclared relation %s", s.compiled.Key, access.Relation)
		}
	}
	return nil
}

func (src *occurrence) checkUpdateGrants(grants []tabula.DefinedPrivilege) error {
	table := src.table.SQL()
	found := false
	for _, grant := range grants {
		if grant.Table != table || grant.Privilege != "UPDATE" {
			continue
		}
		if len(grant.Columns) == 0 {
			return fmt.Errorf("%w: UPDATE on %s requires column-level grants", tabula.ErrOperationDenied, table)
		}
		for _, col := range grant.Columns {
			if !src.canUpdate(col) {
				return fmt.Errorf("%w: UPDATE on %s.%s", tabula.ErrOperationDenied, table, typedQuote(col))
			}
		}
		found = true
	}
	if !found {
		return fmt.Errorf("%w: missing UPDATE columns for %s", tabula.ErrOperationDenied, table)
	}
	return nil
}

func registerShapes[T, S any](owner *descriptor[T, S], planName string, shapes []*compiledShape) error {
	if owner == nil || owner.Entry == nil || planName == "" || len(shapes) == 0 {
		return fmt.Errorf("tabula: a registered owner, plan name and compiled shape are required")
	}
	specs := make([]planrt.ShapeRegistration, len(shapes))
	for i, s := range shapes {
		if s == nil || s.compiled == nil || s.layout == nil || s.compiled.Key == "" || s.compiled.SQL == "" || s.shape.Effects == 0 || s.compiled.Authority != nil {
			return fmt.Errorf("tabula: incomplete shape in plan %q", planName)
		}
		shape := s
		specs[i] = planrt.ShapeRegistration{
			Compiled: shape.compiled,
			Shape:    shape.shape,
			Columns:  shape.columns,
			Check:    shape.checkSources,
		}
	}
	return owner.RegisterShapes(planName, specs)
}

func bindShapeCall[T, S any](
	owner *descriptor[T, S],
	shape *compiledShape,
	s tabula.Session[S],
	method tabula.CallMethod,
	values []Binding,
	quiet, allSecret bool,
) (tabula.AuthorizedStatement, error) {
	if owner == nil || shape == nil || shape.compiled == nil || shape.layout == nil {
		return tabula.AuthorizedStatement{}, tabula.ErrStatementAuthority
	}
	if err := owner.ValidateAuth(s, shape.compiled, uint8(method), shape.layout.scoped); err != nil {
		return tabula.AuthorizedStatement{}, err
	}
	var scope any
	if shape.layout.scoped {
		var err error
		scope, err = owner.EncodeScope(s, shape.layout.scopeType)
		if err != nil {
			return tabula.AuthorizedStatement{}, err
		}
	}
	args, err := shape.layout.bind(scope, values)
	if err != nil {
		return tabula.AuthorizedStatement{}, err
	}
	if owner.AdaptArray != nil {
		if shape.layout.scoped && shape.layout.scopeType.Element != nil {
			args[0] = owner.AdaptArray(args[0])
		}
		for _, slot := range shape.layout.order {
			if slot.kind.Element != nil {
				i := shape.layout.positions[slot]
				args[i] = owner.AdaptArray(args[i])
			}
		}
	}
	secret := make([]bool, len(shape.shape.Inputs))
	for i, input := range shape.shape.Inputs {
		secret[i] = input.Secret
	}
	raw, err := owner.Authorize(s, shape.compiled, uint8(method), args, secret, quiet, allSecret, shape.layout.scoped)
	if err != nil {
		return tabula.AuthorizedStatement{}, err
	}
	return raw.(tabula.AuthorizedStatement), nil
}

func (c *typedCompiler) finishShape(key, query string, scopeType catalogType, meta tabula.StatementShape) (*compiledShape, error) {
	if key == "" || query == "" || meta.Effects == 0 {
		return nil, fmt.Errorf("tabula: incomplete typed statement")
	}
	if c.params.scoped && scopeType.GoType == nil {
		return nil, fmt.Errorf("tabula: shape %q needs the PostgreSQL type of its scope column", key)
	}
	meta.UnscopedOnly = false
	schemas, forced := slices.Clone(meta.SchemaUsage), slices.Clone(meta.ForceRLS)
	if len(c.functions) > 0 {
		schemas = append(schemas, "pg_catalog")
		for _, signature := range slices.Sorted(maps.Keys(c.functions)) {
			meta.Privileges = append(meta.Privileges, tabula.DefinedPrivilege{Function: signature, Privilege: "EXECUTE"})
		}
	}
	columnTypes := maps.Clone(c.reads)
	activeFrom := make([]*occurrence, 0, len(c.usedSources))
	for _, src := range c.from {
		if c.usedSources[src] || len(c.usedSources) == 0 && c.queryReads[src.table] {
			activeFrom = append(activeFrom, src)
		}
	}
	for _, src := range activeFrom {
		schemas = append(schemas, src.table.Schema)
		switch src.scope {
		case tabula.ByRLS():
			forced = append(forced, src.table.SQL())
		case tabula.ByScopeColumn():
			if c.params.scoped && !c.sources[src] {
				return nil, fmt.Errorf("tabula: missing scope predicate for relation %q", src.alias)
			}
			meta.UnscopedOnly = !c.params.scoped
		}
	}
	for _, slot := range c.params.order {
		schemas = append(schemas, slot.kind.Schema)
	}
	if c.params.scoped {
		if !sameSQLType(c.scopeType, scopeType) {
			return nil, fmt.Errorf("tabula: scope slot type differs from its declaration")
		}
		c.params.scopeType = scopeType
		schemas = append(schemas, scopeType.Schema)
	}
	slices.Sort(schemas)
	slices.Sort(forced)
	meta.SchemaUsage, meta.ForceRLS = slices.Compact(schemas), slices.Compact(forced)
	meta.PhysicalColumns = nil
	for col, kind := range columnTypes {
		rel, name, typ, mod := col.Snapshot(kind)
		meta.PhysicalColumns = append(meta.PhysicalColumns, tabula.ShapeColumn{Relation: rel, Name: name, Type: typ, TypeMod: mod})
	}
	slices.SortFunc(meta.PhysicalColumns, func(a, b tabula.ShapeColumn) int {
		return cmp.Or(cmp.Compare(a.Relation, b.Relation), cmp.Compare(a.Name, b.Name))
	})
	meta.Inputs = nil
	if c.params.scoped {
		meta.Inputs = append(meta.Inputs, tabula.ShapeInput{Name: "scope", Type: scopeType.Qualified(), Scope: true, Secret: c.hasSecret})
	}
	for _, slot := range c.params.order {
		meta.Inputs = append(meta.Inputs, tabula.ShapeInput{Name: c.params.snapshotName(slot), Type: slot.kind.Qualified(), Secret: c.hasSecret || slot.secret})
	}
	frozen := meta.Clone()
	return &compiledShape{
		compiled: &planrt.CompiledShape{
			Key:          key,
			SQL:          query,
			Effects:      uint8(frozen.Effects),
			HasResult:    len(frozen.Result) != 0,
			UnscopedOnly: frozen.UnscopedOnly,
		},
		shape:   frozen,
		layout:  c.params.frozen(),
		columns: columnTypes,
		sources: slices.Clone(activeFrom),
	}, nil
}

func withPrivateBindings(values, private []Binding, shapes ...*compiledShape) []Binding {
	out := slices.Clip(values)
	for _, value := range private {
		if slices.ContainsFunc(shapes, func(shape *compiledShape) bool {
			_, used := shape.layout.positions[value.input]
			return used
		}) {
			out = append(out, value)
		}
	}
	return out
}

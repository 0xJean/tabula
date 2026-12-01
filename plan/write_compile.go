package plan

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/0xJean/tabula"
)

func compileWriteFamily[T, S any](owner *descriptor[T, S], indexes []int, name string,
	nodes map[string]statementNode, unscoped bool, spec RowFilter, returning bool,
) (*rowFamily, error) {
	if owner == nil || owner.Entry == nil || !rowLabel(name) || len(nodes) == 0 {
		return nil, fmt.Errorf("tabula: a registered owner and named write family are required")
	}
	family := &rowFamily{scope: tabula.Global(), shapes: make(map[rowVariant]*compiledShape), meta: ownerStatementMeta(owner, "", spec.Observe)}
	forms := slices.Sorted(maps.Keys(nodes))
	var sources []rowSource
	seen := make(map[*occurrence]bool)
	for _, form := range forms {
		leaves, err := nodes[form].statementSources()
		if err != nil {
			return nil, err
		}
		for _, leaf := range leaves {
			if leaf.rel == nil || leaf.rel.issuer != owner.Issuer {
				return nil, fmt.Errorf("tabula: write sources must belong to one registry")
			}
			if !seen[leaf.rel] {
				seen[leaf.rel] = true
				sources = append(sources, leaf)
			}
		}
	}
	for _, predicate := range spec.Optional {
		leaves, err := queryExpressionSources(predicate.When.part)
		if err != nil {
			return nil, err
		}
		for _, leaf := range leaves {
			if leaf.rel == nil || leaf.rel.issuer != owner.Issuer {
				return nil, fmt.Errorf("tabula: optional write sources must belong to one registry")
			}
			if !seen[leaf.rel] {
				seen[leaf.rel] = true
				sources = append(sources, leaf)
			}
		}
	}
	var scopeType catalogType
	for _, src := range sources {
		if src.rel.scope == tabula.ByScopeColumn() {
			if scopeType.GoType != nil && (!sameSQLType(scopeType, src.scopeType) ||
				!owner.HasScopeID && scopeType.Encoder != src.scopeType.Encoder) {
				return nil, fmt.Errorf("tabula: write graph scope types or encoders disagree")
			}
			scopeType, family.scope = src.scopeType, tabula.ByScopeColumn()
		} else if src.rel.scope == tabula.ByRLS() && family.scope != tabula.ByScopeColumn() {
			family.scope = tabula.ByRLS()
		}
		if src.liveValue.input != nil && !slices.ContainsFunc(family.live, func(b Binding) bool { return b.input == src.liveValue.input }) {
			family.live = append(family.live, src.liveValue)
		}
	}
	scope := "global"
	if family.scope == tabula.ByScopeColumn() {
		scope = "scoped"
		if unscoped {
			scope = "unscoped"
		}
	} else if family.scope == tabula.ByRLS() {
		scope = "rls"
	}
	scopes := []string{scope}
	if scope == "scoped" && spec.AllowUnscoped {
		scopes = append(scopes, "unscoped")
	}
	choices := []shapeChoice{{"scope", scopes}}
	for _, pred := range spec.Optional {
		if !rowLabel(pred.Name) || pred.When.part == nil {
			return nil, fmt.Errorf("tabula: invalid optional mutation predicate")
		}
		family.filters = append(family.filters, pred.Name)
		choices = append(choices, shapeChoice{"filter." + pred.Name, []string{"off", "on"}})
	}
	choices = append(choices, shapeChoice{"form", forms})
	paths, err := enumerateShapes(name, spec.Budget, choices, nil)
	if err != nil {
		return nil, err
	}
	var shapes []*compiledShape
	for _, path := range paths {
		scope := path[0].value
		form := path[len(path)-1].value
		node := nodes[form]
		var filters []string
		for i, pred := range spec.Optional {
			if path[i+1].value == "on" {
				filters = append(filters, pred.Name)
				n, ok := node.(writeDeclaration)
				if !ok {
					return nil, fmt.Errorf("tabula: optional write predicates require a mutation")
				}
				n.where = append(slices.Clip(n.where), pred.When)
				node = n
			}
		}
		actual, err := node.statementSources()
		if err != nil {
			return nil, err
		}
		c, err := newQueryCompiler(scope == "scoped", owner.Issuer, actual)
		if err != nil {
			return nil, err
		}
		block, err := newQueryBlock(nil, owner.Issuer)
		if err != nil {
			return nil, err
		}
		ctx := &statementContext{compiler: c, block: block, position: statementRoot}
		if returning {
			ctx.output, ctx.indexes = ownerOutputLayout(owner), indexes
		}
		result, err := node.renderStatement(ctx)
		if err != nil {
			return nil, err
		}
		if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectWrite == 0 || (len(result.fields) != 0) != returning {
			return nil, fmt.Errorf("tabula: write registration requires an actual write effect and matching result form")
		}
		if write, ok := node.(writeDeclaration); ok {
			for _, aliases := range write.aliases {
				for _, live := range family.live {
					if alias := aliases[live.input]; alias != nil {
						delete(aliases, live.input)
						live.input = alias
						family.live = append(family.live, live)
					}
				}
			}
			result.shape = mergeQueryShapes(c, result.shape)
		}
		if returning {
			result.shape.ResultLineage = queryResultLineage(result.fields)
		}
		key := name + "." + scope + "." + form
		if len(filters) != 0 {
			key += ".where." + strings.Join(filters, "+")
		}
		c.hasSecret = c.hasSecret || family.meta.Secret
		shape, err := c.finishShape(key, result.sql, scopeType, result.shape)
		if err != nil {
			return nil, err
		}
		shape.compiled.WriteEffects = result.effects
		shape.compiled.FixedMethod = uint8(tabula.CallExec)
		if returning {
			shape.compiled.FixedMethod = uint8(tabula.CallReturningEach)
		}
		shape.shape.UnscopedOnly = shape.shape.UnscopedOnly || unscoped
		shape.compiled.UnscopedOnly = shape.shape.UnscopedOnly
		for _, live := range family.live {
			if position, used := shape.layout.positions[live.input]; used {
				shape.shape.Inputs[position].Secret = true
			}
		}
		shapes = append(shapes, shape)
		family.shapes[rowVariant{scope, strings.Join(filters, "+"), form}] = shape
	}
	if err := registerShapes(owner, name, shapes); err != nil {
		return nil, err
	}
	return family, nil
}

// --- writeDeclaration Compilation ---

func (n writeDeclaration) queryDeclaredFields() []queryResultField {
	return (ReadSelect{project: n.returning}).queryDeclaredFields()
}

func (n writeDeclaration) statementSources() ([]rowSource, error) {
	if n.err != nil {
		return nil, n.err
	}
	sources, err := commonTableSources(n.tables)
	if err != nil {
		return nil, err
	}
	sources = append(sources, n.target)
	if n.selection != nil {
		more, err := n.selection.statementSources()
		if err != nil {
			return nil, err
		}
		sources = append(sources, more...)
	}
	for _, match := range n.matches {
		more, err := Select().From(match.source).statementSources()
		if err != nil {
			return nil, err
		}
		sources = append(sources, more...)
	}
	more, err := queryExpressionSources(n.expressionParts()...)
	return append(sources, more...), err
}

func (n writeDeclaration) expressionParts() []expressionPart {
	var parts []expressionPart
	assignments := slices.Concat(n.set, n.conflict.set)
	for _, set := range n.sets {
		assignments = append(assignments, set.Assignments...)
	}
	for _, row := range n.rows {
		assignments = append(assignments, row...)
	}
	for _, a := range assignments {
		if _, def := a.part.(defaultAssignment); !def {
			parts = append(parts, a.part)
		}
	}
	for _, pred := range slices.Concat(n.where, n.conflict.where) {
		parts = append(parts, pred.part)
	}
	for _, match := range n.matches {
		parts = append(parts, match.on.part)
	}
	for _, projection := range n.returning {
		parts = append(parts, projection.part)
	}
	return parts
}

func (n writeDeclaration) renderStatement(ctx *statementContext) (statementResult, error) {
	if n.err != nil {
		return statementResult{}, n.err
	}
	if n.target.rel == nil || ctx == nil || ctx.compiler == nil {
		return statementResult{}, fmt.Errorf("tabula: a write target and compiler are required")
	}
	if ctx.position != statementRoot && ctx.position != statementCommonTable {
		return statementResult{}, fmt.Errorf("tabula: a modifying statement requires the top-level statement or WITH")
	}
	if ctx.position != statementRoot && (len(n.batch) != 0 || n.unscoped || n.allowUnscoped || len(n.sets) != 0 || len(n.optional) != 0 || n.budget != 0) {
		return statementResult{}, fmt.Errorf("tabula: nested writes cannot contain batch, optional, set-family or unscoped execution families")
	}
	if err := n.target.rel.checkCommand(n.command); err != nil {
		return statementResult{}, err
	}
	if n.command != "INSERT" || n.conflict.mode == "UPDATE" {
		if err := n.checkVersion(); err != nil {
			return statementResult{}, err
		}
	}
	c := ctx.compiler
	shapeStart := len(c.queryShapes)
	block, err := newQueryBlock(ctx.block, n.target.rel.issuer)
	if err != nil {
		return statementResult{}, err
	}
	local := *ctx
	local.block = block
	prior := c.block
	c.block = block
	defer func() { c.block = prior }()
	prefix, effects, err := renderCommonTables(&local, n.tables)
	if err != nil {
		return statementResult{}, err
	}
	if err := block.addPhysical(n.target.rel); err != nil {
		return statementResult{}, err
	}
	block.physicalAliases[n.target.rel] = c.queryAlias()
	meta := tabula.StatementShape{Effects: tabula.EffectWrite, Access: []tabula.ShapeAccess{{Relation: n.target.rel.table.SQL(), Command: n.command}}}
	var query string
	if n.command == "INSERT" {
		query, err = n.renderInsert(&local, &meta)
	} else {
		query, err = n.renderMutation(&local, &meta)
	}
	if err != nil {
		return statementResult{}, err
	}
	var fields []queryResultField
	if len(n.returning) != 0 {
		if n.target.rel.mode == tabula.WriteInsertOnly {
			return statementResult{}, fmt.Errorf("%w: insert-only targets cannot RETURNING", tabula.ErrOperationDenied)
		}
		for _, projection := range n.returning {
			if err := checkRowExpr(projection.part, nil); err != nil {
				return statementResult{}, err
			}
		}
		var columns []string
		columns, fields, err = c.projectQueryFields(ctx.output, n.returning, ctx.indexes)
		if err != nil {
			return statementResult{}, err
		}
		meta.Result = queryShapeFields(fields)
		meta.ReturningRelations = []string{n.target.rel.table.SQL()}
		meta.ResultLineage = queryResultLineage(fields)
		query += " RETURNING " + strings.Join(columns, ", ")
	}
	meta = writeReadRequirements(c, meta)
	own := statementEffects{Bits: uint8(tabula.EffectWrite), Writes: []statementWrite{{
		ID: n.id, Target: n.target.rel.table, Command: n.command, Returning: len(n.returning) != 0,
	}}}
	if n.conflict.mode == "UPDATE" {
		own.Writes = append(own.Writes, statementWrite{ID: n.id, Target: n.target.rel.table,
			Command: "UPDATE", Returning: len(n.returning) != 0})
	}
	effects, err = combineStatementEffects(effects, own)
	if err != nil {
		return statementResult{}, err
	}
	for _, shape := range c.queryShapes[shapeStart:] {
		effects.Bits |= uint8(shape.Effects)
	}
	effects.Bits |= uint8(meta.Effects)
	meta.Effects |= tabula.ShapeEffects(effects.Bits)
	keys := queryProjectionKeys(c, ReadSelect{from: writeKeySource{n.target}, project: n.returning}, fields)
	return statementResult{sql: prefix + query, fields: fields, keys: keys, shape: meta, effects: effects}, nil
}

func (n writeDeclaration) targetSQL(c *typedCompiler) string {
	return n.target.rel.table.SQL() + " AS " + typedQuote(c.block.physicalAliases[n.target.rel])
}

type writeKeySource struct{ source rowSource }

func (s writeKeySource) readSource() (rowSource, error) { return s.source, nil }

func (n writeDeclaration) checkVersion() error {
	v, src := n.version, n.target
	if (src.version == "") != (v == (RowVersion{})) || src.version != "" &&
		(!v.valid || v.field == nil || v.field.source != src.rel || v.field.name != src.version || v.input == nil) {
		return fmt.Errorf("%w: expected version input must match the descriptor's version field", tabula.ErrOperationDenied)
	}
	if v.field != nil && !nativeType(v.field.kind, "int2", "int4", "int8") {
		return fmt.Errorf("tabula: expected a PostgreSQL integer version field")
	}
	return nil
}

func (n writeDeclaration) recordTarget(c *typedCompiler, field *fieldRef) error {
	if field == nil || field.source != n.target.rel || field.kind.GoType == nil {
		return fmt.Errorf("tabula: write target requires a mapped column of its occurrence")
	}
	if err := (physicalColumn{Table: field.source.table, Name: field.name}).Record(c.reads, field.kind); err != nil {
		return err
	}
	c.hasSecret = c.hasSecret || field.secret
	return nil
}

// --- INSERT Rendering ---

func (n writeDeclaration) renderInsert(ctx *statementContext, meta *tabula.StatementShape) (string, error) {
	c := ctx.compiler
	forms := 0
	if len(n.rows) != 0 {
		forms++
	}
	if n.defaults {
		forms++
	}
	if n.selection != nil {
		forms++
	}
	if forms != 1 || len(n.insert) != 0 && n.selection == nil {
		return "", fmt.Errorf("tabula: INSERT requires exactly one VALUES, DEFAULT VALUES or SELECT input")
	}
	var columns []*fieldRef
	if n.selection != nil {
		for _, col := range n.insert {
			columns = append(columns, col.ref)
		}
	} else if len(n.rows) != 0 {
		for _, a := range n.rows[0] {
			columns = append(columns, a.field)
		}
	}
	scoped := c.params.scoped && n.target.rel.scope == tabula.ByScopeColumn()
	names, err := n.insertColumns(c, columns, scoped)
	if err != nil {
		return "", err
	}
	if scoped {
		c.sources[n.target.rel] = true
		c.scopeType = n.target.scopeType
		c.hasSecret = c.hasSecret || n.target.rel.scopeSecret
		if err := (physicalColumn{Table: n.target.rel.table, Name: n.target.rel.scopeColumn}).Record(c.reads, n.target.scopeType); err != nil {
			return "", err
		}
		names = append([]string{n.target.rel.scopeColumn}, names...)
	}
	query := "INSERT INTO " + n.targetSQL(c)
	if len(names) != 0 {
		quoted := make([]string, len(names))
		for i, name := range names {
			quoted[i] = typedQuote(name)
		}
		query += " (" + strings.Join(quoted, ", ") + ")"
	}
	meta.Privileges = append(meta.Privileges, tabula.DefinedPrivilege{Table: n.target.rel.table.SQL(), Privilege: "INSERT", Columns: slices.Clone(names)})
	var input string
	switch {
	case n.selection != nil:
		input, err = n.renderInsertSelect(ctx, columns, scoped)
	case n.defaults:
		input = "DEFAULT VALUES"
		if scoped {
			input = "VALUES (" + n.target.scopeType.Cast("$1") + ")"
		}
	default:
		input, err = n.renderInsertValues(c, columns, scoped)
	}
	if err != nil {
		return "", err
	}
	var defaults []string
	for _, col := range n.columns {
		if !slices.Contains(names, col.name) {
			defaults = append(defaults, col.name)
		}
	}
	for _, row := range n.rows {
		for _, a := range row {
			if _, def := a.part.(defaultAssignment); def && !slices.Contains(defaults, a.field.name) {
				defaults = append(defaults, a.field.name)
			}
		}
	}
	meta.Defaults = append(meta.Defaults, tabula.DefaultRequirement{
		Relation: n.target.rel.table.SQL(), Columns: defaults,
		IncludesOmitted: true, InsertColumns: slices.Clone(names),
	})
	conflict, err := n.renderConflict(c, meta)
	return query + " " + input + conflict, err
}

func (n writeDeclaration) insertColumns(c *typedCompiler, columns []*fieldRef, scoped bool) ([]string, error) {
	if !n.defaults && len(columns) == 0 {
		return nil, fmt.Errorf("tabula: insertion requires ordered target columns")
	}
	var names []string
	for _, field := range columns {
		if field == nil || field.source != n.target.rel || slices.Contains(names, field.name) {
			return nil, fmt.Errorf("tabula: insertion requires distinct columns of its target")
		}
		if scoped && field.name == n.target.rel.scopeColumn {
			return nil, fmt.Errorf("%w: scoped insertion supplies the session scope", tabula.ErrOperationDenied)
		}
		if err := n.recordTarget(c, field); err != nil {
			return nil, err
		}
		names = append(names, field.name)
	}
	if n.target.rel.scope == tabula.ByScopeColumn() && !scoped &&
		(!n.unscoped || !slices.Contains(names, n.target.rel.scopeColumn)) {
		return nil, fmt.Errorf("tabula: unscoped insertion requires UnscopedOnly and an explicit scope value")
	}
	return names, nil
}

func (n writeDeclaration) renderInsertValues(c *typedCompiler, columns []*fieldRef, scoped bool) (string, error) {
	rows := make([]string, len(n.rows))
	prior, prefix := c.inputAliases, c.inputPrefix
	previousBlock := c.block
	block := *previousBlock
	block.physical, block.results = make(map[*occurrence]bool), make(map[*queryOccurrence]bool)
	c.block = &block
	defer func() {
		c.inputAliases, c.inputPrefix = prior, prefix
		c.block = previousBlock
	}()
	for i, row := range n.rows {
		if len(row) != len(columns) {
			return "", fmt.Errorf("tabula: VALUES rows require identical ordered targets")
		}
		if len(n.aliases) != 0 {
			c.inputAliases = n.aliases[i]
			c.inputPrefix = "@row." + strconv.Itoa(i+1) + "."
		}
		var parts []string
		if scoped {
			parts = append(parts, n.target.scopeType.Cast("$1"))
		}
		for j, a := range row {
			if !a.valid || a.field == nil || !sameExpression(a.field, columns[j]) {
				return "", fmt.Errorf("tabula: invalid value or mismatched insertion target")
			}
			value := "DEFAULT"
			if _, def := a.part.(defaultAssignment); def {
				if n.target.rel.scope == tabula.ByScopeColumn() && a.field.name == n.target.rel.scopeColumn {
					return "", fmt.Errorf("tabula: scope insertion requires an explicit value, not DEFAULT")
				}
			} else {
				if err := checkRowExpr(a.part, func(p expressionPart) error {
					traits, _ := expressionStructure(p)
					if _, field := p.(*fieldRef); field || traits.aggregate {
						return fmt.Errorf("tabula: VALUES cannot read the target row; use a typed subquery")
					}
					return nil
				}); err != nil {
					return "", err
				}
				if err := checkRowExpr(a.part, nil); err != nil {
					return "", err
				}
				var err error
				value, err = a.part.render(c)
				if err != nil {
					return "", err
				}
			}
			parts = append(parts, value)
		}
		rows[i] = "(" + strings.Join(parts, ", ") + ")"
	}
	return "VALUES " + strings.Join(rows, ", "), nil
}

func (n writeDeclaration) renderInsertSelect(ctx *statementContext, columns []*fieldRef, scoped bool) (string, error) {
	child := *ctx
	child.output, child.indexes, child.position = nil, nil, statementDerived
	block := *ctx.block
	block.physical, block.results = make(map[*occurrence]bool), make(map[*queryOccurrence]bool)
	child.block = &block
	result, err := n.selection.renderStatement(&child)
	if err != nil {
		return "", err
	}
	if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectWrite != 0 || len(result.fields) != len(columns) {
		return "", fmt.Errorf("tabula: INSERT SELECT requires a read with the target arity")
	}
	ctx.compiler.queryShapes = append(ctx.compiler.queryShapes, result.shape)
	for i, field := range result.fields {
		target := columns[i]
		if !sameQueryType(target.kind, field.value.kind) ||
			field.value.nullable && !target.nullable {
			return "", fmt.Errorf("tabula: INSERT SELECT output %d has incompatible type or nullability", i+1)
		}
	}
	if !scoped {
		return result.sql, nil
	}
	parts := []string{n.target.scopeType.Cast("$1")}
	for _, field := range result.fields {
		parts = append(parts, `"@insert".`+typedQuote(field.name))
	}
	return "SELECT " + strings.Join(parts, ", ") + " FROM (" + result.sql + `) AS "@insert"`, nil
}

// --- ON CONFLICT & Partial Index Predicate Rendering ---

func (n writeDeclaration) renderConflict(c *typedCompiler, meta *tabula.StatementShape) (string, error) {
	a := n.conflict
	if a.mode == "" {
		if a.target.declared || len(a.where) != 0 {
			return "", fmt.Errorf("tabula: ON CONFLICT requires DoNothing or DoUpdate")
		}
		return "", nil
	}
	if len(a.where) != 0 && a.mode != "UPDATE" {
		return "", fmt.Errorf("tabula: UpdateWhere requires DoUpdate")
	}
	target, requirement, err := n.conflictTarget(c)
	if err != nil {
		return "", err
	}
	meta.Conflicts = append(meta.Conflicts, requirement)
	text := " ON CONFLICT" + target + " DO " + a.mode
	if a.mode == "NOTHING" {
		return text, nil
	}
	if !a.target.declared {
		return "", fmt.Errorf("tabula: DoUpdate requires a target")
	}
	if err := n.target.rel.checkCommand("UPDATE"); err != nil {
		return "", err
	}
	prior := c.conflictTarget
	c.conflictTarget = n.target.rel
	defer func() { c.conflictTarget = prior }()
	set, err := n.renderAssignments(c, a.set, meta)
	if err != nil {
		return "", err
	}
	terms, err := n.mutationWhere(c, a.where)
	if err != nil {
		return "", err
	}
	meta.Access = append(meta.Access, tabula.ShapeAccess{Relation: n.target.rel.table.SQL(), Command: "UPDATE"})
	return text + " SET " + set + whereSQL(terms), nil
}

func (n writeDeclaration) conflictTarget(c *typedCompiler) (string, tabula.ConflictRequirement, error) {
	t := n.conflict.target
	req := tabula.ConflictRequirement{Relation: n.target.rel.table.SQL(), DoUpdate: n.conflict.mode == "UPDATE"}
	if !t.declared {
		return "", req, nil
	}
	if t.constraint != "" {
		if !typedIdent(t.constraint) || len(t.columns) != 0 || t.predicateSet {
			return "", req, fmt.Errorf("tabula: invalid named conflict constraint")
		}
		req.Constraint = t.constraint
		return " ON CONSTRAINT " + typedQuote(t.constraint), req, nil
	}
	if len(t.columns) == 0 {
		return "", req, fmt.Errorf("tabula: conflict inference requires target columns")
	}
	if t.predicateSet && t.predicate.part == nil {
		return "", req, fmt.Errorf("tabula: undeclared index predicate")
	}
	var columns []string
	for _, col := range t.columns {
		f := col.ref
		if f == nil || f.source != n.target.rel || slices.Contains(req.Columns, f.name) {
			return "", req, fmt.Errorf("tabula: conflict inference requires distinct target columns")
		}
		if err := c.read(f); err != nil {
			return "", req, err
		}
		req.Columns = append(req.Columns, f.name)
		columns = append(columns, typedQuote(f.name))
	}
	text := " (" + strings.Join(columns, ", ") + ")"
	if t.predicateSet {
		predicate, err := renderIndexPredicate(c, n.target.rel, t.predicate)
		if err != nil {
			return "", req, err
		}
		text += " WHERE " + predicate
	}
	return text, req, nil
}

// renderIndexPredicate validates and renders a partial-index inference
// predicate. Only non-secret target columns, Lit constants, native comparisons,
// IS NULL/IS NOT NULL/IS TRUE/IS FALSE, AND, OR and NOT are admitted.
func renderIndexPredicate(c *typedCompiler, target *occurrence, pred Pred) (string, error) {
	if err := checkRowBool(pred); err != nil {
		return "", fmt.Errorf("tabula: undeclared index predicate")
	}
	switch n := pred.part.(type) {
	case conjunction:
		return renderIndexBoolList(c, target, n, " AND ")
	case rowOr:
		return renderIndexBoolList(c, target, n, " OR ")
	case rowNot:
		inner, err := renderIndexPredicate(c, target, n.term)
		if err != nil {
			return "", err
		}
		return "(NOT " + inner + ")", nil
	case rowNull:
		f, ok := n.value.(*fieldRef)
		if !ok || f == nil || f.source != target || f.secret {
			return "", fmt.Errorf("tabula: index predicate requires a non-secret column of the insertion target")
		}
		if err := c.read(f); err != nil {
			return "", err
		}
		op := " IS NULL)"
		if n.not {
			op = " IS NOT NULL)"
		}
		return "(" + typedQuote(f.name) + op, nil
	case rowBoolTest:
		f, ok := n.value.(*fieldRef)
		if !ok || f == nil || f.source != target || f.secret {
			return "", fmt.Errorf("tabula: index predicate requires a non-secret column of the insertion target")
		}
		if !nativeType(f.kind, "bool") {
			return "", fmt.Errorf("tabula: index boolean test requires pg_catalog.bool")
		}
		if err := c.read(f); err != nil {
			return "", err
		}
		return "(" + typedQuote(f.name) + " " + n.op + ")", nil
	case comparison:
		opWord := compareOpWord(n.op)
		if !n.matchingType || opWord == "" {
			return "", fmt.Errorf("tabula: index predicate requires a native comparison of matching types")
		}
		f, okField := n.left.(*fieldRef)
		lit, okLit := n.right.(schemaLiteral)
		if !okField || !okLit {
			return "", fmt.Errorf("tabula: index predicate comparison requires a target column and a Lit schema constant")
		}
		if lit.err != nil {
			return "", lit.err
		}
		if f == nil || f.source != target || f.secret {
			return "", fmt.Errorf("tabula: index predicate requires a non-secret column of the insertion target")
		}
		if err := c.read(f); err != nil {
			return "", err
		}
		if fn := scalarOperatorFunction(n.op, f.kind, f.kind); fn != "" {
			c.requireNative(fn)
		} else if err := requireReadComparison(c, f.kind, opWord); err != nil {
			return "", err
		}
		return "(" + typedQuote(f.name) + " OPERATOR(pg_catalog." + n.op + ") " + lit.literal + ")", nil
	default:
		return "", fmt.Errorf("tabula: index predicate accepts only non-secret target columns, Lit constants and boolean combinators")
	}
}

func renderIndexBoolList(c *typedCompiler, target *occurrence, terms []Pred, sep string) (string, error) {
	parts := make([]string, len(terms))
	for i, term := range terms {
		var err error
		parts[i], err = renderIndexPredicate(c, target, term)
		if err != nil {
			return "", err
		}
	}
	return "(" + strings.Join(parts, sep) + ")", nil
}

// --- UPDATE / DELETE Rendering & Write Match Proofs ---

func (n writeDeclaration) renderMutation(ctx *statementContext, meta *tabula.StatementShape) (string, error) {
	if len(n.where) == 0 && !n.all {
		return "", fmt.Errorf("tabula: a mutation requires a fixed predicate or explicit AllRows")
	}
	c := ctx.compiler
	var sources, matchTerms []string
	for _, match := range n.matches {
		text, _, keys, err := renderQuerySource(ctx, match.source, false)
		if err != nil {
			return "", err
		}
		sources = append(sources, text)
		if err := checkRowExpr(match.on.part, nil); err != nil {
			return "", err
		}
		on, err := renderRowPredicate(c, match.on)
		if err != nil {
			return "", err
		}
		matchTerms = append(matchTerms, on)
		if _, result := match.source.(QuerySource); !result {
			src, err := match.source.readSource()
			if err != nil {
				return "", err
			}
			terms, err := src.where(c, nil)
			if err != nil {
				return "", err
			}
			matchTerms = append(matchTerms, terms...)
		}
		if n.command == "UPDATE" || n.returnsMatchValues() {
			if err := proveWriteMatch(match, keys, meta); err != nil {
				return "", err
			}
		}
	}
	query := "DELETE FROM " + n.targetSQL(c)
	if n.command == "UPDATE" {
		set, err := n.renderAssignments(c, n.set, meta)
		if err != nil {
			return "", err
		}
		query = "UPDATE " + n.targetSQL(c) + " SET " + set
	} else {
		meta.Privileges = append(meta.Privileges, tabula.DefinedPrivilege{Table: n.target.rel.table.SQL(), Privilege: "DELETE"})
	}
	if len(sources) != 0 {
		clause := " FROM "
		if n.command == "DELETE" {
			clause = " USING "
		}
		query += clause + strings.Join(sources, ", ")
	}
	terms, err := n.mutationWhere(c, n.where)
	if err != nil {
		return "", err
	}
	return query + whereSQL(append(terms, matchTerms...)), nil
}

func (n writeDeclaration) renderAssignments(c *typedCompiler, assignments []RowAssignment, meta *tabula.StatementShape) (string, error) {
	if len(assignments) == 0 {
		return "", fmt.Errorf("tabula: UPDATE requires assignments")
	}
	var targets, parts, defaults []string
	for _, a := range assignments {
		f := a.field
		if !a.valid || f == nil || f.source != n.target.rel || n.target.protected[f.name] ||
			!n.target.rel.canUpdate(f.name) || slices.Contains(targets, f.name) {
			return "", fmt.Errorf("%w: invalid, protected or duplicate assignment", tabula.ErrOperationDenied)
		}
		if err := n.recordTarget(c, f); err != nil {
			return "", err
		}
		value := "DEFAULT"
		if _, def := a.part.(defaultAssignment); def {
			defaults = append(defaults, f.name)
		} else {
			if err := checkRowExpr(a.part, nil); err != nil {
				return "", err
			}
			var err error
			value, err = a.part.render(c)
			if err != nil {
				return "", err
			}
		}
		targets = append(targets, f.name)
		parts = append(parts, typedQuote(f.name)+" = "+value)
	}
	if n.version.field != nil {
		field, err := n.version.field.render(c)
		if err != nil {
			return "", err
		}
		targets = append(targets, n.target.version)
		c.requireNative(scalarOperatorFunction("+", n.version.field.kind, typeID(Int4())))
		parts = append(parts, typedQuote(n.target.version)+" = "+field+" OPERATOR(pg_catalog.+) 1")
	}
	slices.Sort(targets)
	meta.Privileges = append(meta.Privileges, tabula.DefinedPrivilege{Table: n.target.rel.table.SQL(), Privilege: "UPDATE", Columns: targets})
	if len(defaults) != 0 {
		meta.Defaults = append(meta.Defaults, tabula.DefaultRequirement{Relation: n.target.rel.table.SQL(), Columns: defaults})
	}
	return strings.Join(parts, ", "), nil
}

func (n writeDeclaration) mutationWhere(c *typedCompiler, predicates []Pred) ([]string, error) {
	terms, err := n.target.where(c, predicates)
	if err != nil {
		return nil, err
	}
	if n.version.field != nil {
		field, err := n.version.field.render(c)
		if err != nil {
			return nil, err
		}
		input, err := n.version.input.render(c)
		if err != nil {
			return nil, err
		}
		if err := requireReadComparison(c, n.version.field.kind, "eq"); err != nil {
			return nil, err
		}
		terms = append(terms, "("+field+" OPERATOR(pg_catalog.=) "+input+")")
	}
	return terms, nil
}

func (n writeDeclaration) returnsMatchValues() bool {
	for _, projection := range n.returning {
		if !writeTargetValue(projection.part, n.target.rel) {
			return true
		}
	}
	return false
}

func writeTargetValue(part expressionPart, target *occurrence) bool {
	switch value := part.(type) {
	case *fieldRef:
		return value != nil && value.source == target
	case queryResultRef, queryExpression:
		return false
	}
	traits, ok := expressionStructure(part)
	if !ok {
		return false
	}
	for _, child := range traits.children {
		if !writeTargetValue(child, target) {
			return false
		}
	}
	return true
}

func proveWriteMatch(match writeMatch, keys []queryResultKey, meta *tabula.StatementShape) error {
	pairs := writeEqualities(match.on.part)
	if result, ok := match.source.(QuerySource); ok {
		covered := make(map[*queryFieldIdentity]bool)
		for _, pair := range pairs {
			for _, side := range [][2]expressionPart{pair, {pair[1], pair[0]}} {
				ref, ok := side[0].(queryResultRef)
				if ok && ref.source == result.occurrence && independentMatchValue(side[1], nil, result.occurrence) {
					field, declared := ref.field()
					if declared && readComparable(field.value.kind) {
						covered[ref.id] = true
					}
				}
			}
		}
		for _, key := range keys {
			if !slices.ContainsFunc(key.fields, func(id *queryFieldIdentity) bool { return !covered[id] }) {
				meta.Keys = appendKeyRequirements(meta.Keys, key.keys...)
				meta.Comparisons = appendComparisonRequirements(meta.Comparisons, key.comparisons...)
				return nil
			}
		}
		return fmt.Errorf("tabula: value-bearing write source needs equality covering a proven result key; use a grouped or distinct Derived source")
	}
	src, err := match.source.readSource()
	if err != nil {
		return err
	}
	var columns []string
	for _, pair := range pairs {
		for _, side := range [][2]expressionPart{pair, {pair[1], pair[0]}} {
			field, ok := side[0].(*fieldRef)
			if ok && field != nil && field.source == src.rel && !field.nullable && readComparable(field.kind) &&
				independentMatchValue(side[1], src.rel, nil) && !slices.Contains(columns, field.name) {
				columns = append(columns, field.name)
				meta.Comparisons = appendComparisonRequirements(meta.Comparisons,
					tabula.ComparisonRequirement{Relation: src.rel.table.SQL(), Column: field.name})
			}
		}
	}
	if len(columns) == 0 {
		return fmt.Errorf("tabula: value-bearing write source needs equality covering an immediate non-null unique key")
	}
	meta.UniqueMatches = append(meta.UniqueMatches, tabula.UniqueMatchRequirement{Relation: src.rel.table.SQL(), Columns: columns})
	return nil
}

func independentMatchValue(part expressionPart, physical *occurrence, result *queryOccurrence) bool {
	switch n := part.(type) {
	case *typedInput:
		return n != nil
	case *fieldRef:
		return n != nil && n.source != physical
	case queryResultRef:
		return n.source != result && repeatableExpression(n)
	default:
		return false
	}
}

func writeEqualities(part expressionPart) [][2]expressionPart {
	switch n := part.(type) {
	case comparison:
		if n.op == "=" && n.matchingType {
			return [][2]expressionPart{{n.left, n.right}}
		}
	case conjunction:
		var pairs [][2]expressionPart
		for _, predicate := range n {
			pairs = append(pairs, writeEqualities(predicate.part)...)
		}
		return pairs
	}
	return nil
}

// Only expressions and real read sources contribute SELECT, never an overwritten
// target or an effect-only common table from the shared physical source walk.
func writeReadRequirements(c *typedCompiler, meta tabula.StatementShape) tabula.StatementShape {
	for _, table := range slices.SortedFunc(maps.Keys(c.selectCols), func(a, b physicalName) int {
		return strings.Compare(a.SQL(), b.SQL())
	}) {
		columns := slices.Sorted(maps.Keys(c.selectCols[table]))
		if len(columns) == 0 && !c.queryReads[table] {
			continue
		}
		meta.Access = append(meta.Access, tabula.ShapeAccess{Relation: table.SQL(), Command: "SELECT"})
		meta.Effects |= tabula.EffectRead
		if len(columns) == 0 {
			meta.AnyColumnSelect = append(meta.AnyColumnSelect, table.SQL())
		} else {
			meta.Privileges = append(meta.Privileges, tabula.DefinedPrivilege{Table: table.SQL(), Privilege: "SELECT", Columns: columns})
		}
	}
	return meta
}

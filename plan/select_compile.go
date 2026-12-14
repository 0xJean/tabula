package plan

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/0xJean/tabula"
)

type WriteStatement interface{ writeNode() statementNode }

type ResultStatement interface{ resultNode() statementNode }

type statementNode interface {
	statementSources() ([]rowSource, error)
	renderStatement(*statementContext) (statementResult, error)
}

type statementContext struct {
	compiler   *typedCompiler
	block      *queryBlock
	position   statementPosition
	output     *outputLayout
	indexes    []int
	extraLimit func(*typedCompiler) (string, error)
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

type queryFieldIdentity struct{ _ byte }

type queryResultField struct {
	id        *queryFieldIdentity
	name      string
	value     scalarOperand
	secret    bool
	origins   []physicalColumn
	lineage   tabula.ResultLineage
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
	r.shape = r.shape.Clone()
	r.effects = r.effects.Clone()
	return r
}

type queryOccurrence struct {
	alias  string
	node   statementNode
	fields []queryResultField
}

type queryBlock struct {
	parent          *queryBlock
	issuer          *statementIssuer
	physical        map[*occurrence]bool
	results         map[*queryOccurrence]bool
	aliases         map[string]bool
	physicalAliases map[*occurrence]string
	resultAliases   map[*queryOccurrence]string
	resultFields    map[*queryOccurrence][]queryResultField
	resultKeys      map[*queryOccurrence][]queryResultKey
	outerPhysical   map[*occurrence]bool
	outerResults    map[*queryOccurrence]bool
	common          map[*commonTableNode]statementResult
	recursive       *commonTableNode
	selfUses        int
}

func newQueryBlock(parent *queryBlock, issuer *statementIssuer) (*queryBlock, error) {
	if issuer == nil || parent != nil && parent.issuer != issuer {
		return nil, fmt.Errorf("tabula: query block requires one registry")
	}
	return &queryBlock{
		parent: parent, issuer: issuer, physical: make(map[*occurrence]bool),
		results: make(map[*queryOccurrence]bool), aliases: make(map[string]bool),
		physicalAliases: make(map[*occurrence]string), resultAliases: make(map[*queryOccurrence]string),
		resultFields: make(map[*queryOccurrence][]queryResultField), resultKeys: make(map[*queryOccurrence][]queryResultKey),
		outerPhysical: make(map[*occurrence]bool), outerResults: make(map[*queryOccurrence]bool),
		common: make(map[*commonTableNode]statementResult),
	}, nil
}

func (b *queryBlock) addPhysical(src *occurrence) error {
	if b == nil || src == nil || src.issuer != b.issuer || src.entry == nil {
		return fmt.Errorf("tabula: query refers to an undeclared or foreign physical occurrence")
	}
	if err := b.addAlias(src.alias); err != nil {
		return err
	}
	b.physical[src] = true
	return nil
}

func (b *queryBlock) addResult(src *queryOccurrence) error {
	if b == nil || src == nil || isNilBound(src.node) || len(src.fields) == 0 {
		return fmt.Errorf("tabula: query refers to an undeclared result occurrence")
	}
	names := make(map[string]bool)
	identities := make(map[*queryFieldIdentity]bool)
	for _, field := range src.fields {
		if field.id == nil || !typedIdent(field.name) || field.value.kind.GoType == nil || names[field.name] || identities[field.id] {
			return fmt.Errorf("tabula: invalid or duplicate exported result field %q", field.name)
		}
		names[field.name], identities[field.id] = true, true
	}
	if err := b.addAlias(src.alias); err != nil {
		return err
	}
	b.results[src] = true
	return nil
}

func (b *queryBlock) addAlias(alias string) error {
	if !typedIdent(alias) || b.aliases[alias] {
		return fmt.Errorf("tabula: invalid or duplicate query alias %q", alias)
	}
	b.aliases[alias] = true
	return nil
}

func (b *queryBlock) ancestor(depth int) (*queryBlock, error) {
	if depth < 0 {
		return nil, fmt.Errorf("tabula: invalid outer query depth")
	}
	for range depth {
		if b == nil {
			break
		}
		b = b.parent
	}
	if b == nil {
		return nil, fmt.Errorf("tabula: outer reference escapes its query")
	}
	return b, nil
}

func (b *queryBlock) resolvePhysical(src *occurrence, depth int) error {
	outer, err := b.ancestor(depth)
	if err != nil {
		return err
	}
	if src == nil || !outer.physical[src] {
		return fmt.Errorf("tabula: physical occurrence is not visible at query depth %d", depth)
	}
	return nil
}

func (b *queryBlock) resolveResult(src *queryOccurrence, field *queryFieldIdentity, depth int) (queryResultField, error) {
	outer, err := b.ancestor(depth)
	if err != nil {
		return queryResultField{}, err
	}
	if src == nil || field == nil || !outer.results[src] {
		return queryResultField{}, fmt.Errorf("tabula: result occurrence is not visible at query depth %d", depth)
	}
	fields := src.fields
	if compiled, ok := outer.resultFields[src]; ok {
		fields = compiled
	}
	for _, found := range fields {
		if found.id == field {
			return cloneQueryFields([]queryResultField{found})[0], nil
		}
	}
	return queryResultField{}, fmt.Errorf("tabula: exported field does not belong to the result occurrence")
}

type readListPlan struct {
	page   rowPagePlan
	data   map[string]rowDataForm
	forms  []string
	single singleRead
	exact  bool
	exists bool
}

func fixedReadChoices(path []shapeAlternative) bool {
	if len(path) == 0 || path[len(path)-1].choice != "form" || strings.HasPrefix(path[len(path)-1].value, "list.") {
		return true
	}
	for _, choice := range path {
		if strings.HasPrefix(choice.choice, "filter.") && choice.value == "on" {
			return false
		}
	}
	return true
}

func compileReadPlan[T, S any](owner *descriptor[T, S], indexes []int, name string, q ReadSelect, observe []tabula.StatementOption) (*ReadPlan[T, S], error) {
	if owner == nil {
		return nil, fmt.Errorf("tabula: DefineRead requires a registered output")
	}
	sources, err := q.statementSources()
	if err != nil {
		return nil, err
	}
	if q.list != nil {
		for _, opt := range q.list.Optional {
			optSrcs, err := queryExpressionSources(opt.When.part)
			if err != nil {
				return nil, err
			}
			sources = uniqueQuerySources(append(sources, optSrcs...))
		}
		for _, ord := range q.list.Orders {
			for _, term := range ord.Terms {
				if term.expr.part != nil {
					ordSrcs, err := queryExpressionSources(term.expr.part)
					if err != nil {
						return nil, err
					}
					sources = uniqueQuerySources(append(sources, ordSrcs...))
				}
			}
		}
	}
	single, err := newSingleRead(q.forms, len(q.order) > 0, !q.hasRowLocks())
	if err != nil {
		return nil, err
	}
	forms := []string{"data"}
	if single.take != nil {
		forms = append(forms, single.form())
	}
	list, err := compileReadList(q)
	if err != nil {
		return nil, err
	}
	spec := RowFilter{AllowUnscoped: q.unscoped, Observe: observe}
	var reachable func([]shapeAlternative) bool
	if list != nil {
		spec.Optional, spec.Budget = q.list.Optional, q.list.Budget
		forms = append(forms, list.forms...)
		reachable = fixedReadChoices
	}
	family, err := compileSourceFamily(owner, name, sources, spec, forms, reachable,
		func(c *typedCompiler, form string, predicates []Pred) (string, tabula.StatementShape, error) {
			root, err := newQueryBlock(nil, owner.Issuer)
			if err != nil {
				return "", tabula.StatementShape{}, err
			}
			ctx := &statementContext{compiler: c, block: root, position: statementRoot, output: ownerOutputLayout(owner), indexes: indexes}
			if strings.HasPrefix(form, "list.") {
				return list.renderQuery(ctx, q.Where(predicates...), form)
			}
			if form != "data" && q.set == nil && q.limit == nil && len(q.tables) == 0 {
				ctx.extraLimit = func(c *typedCompiler) (string, error) {
					return renderSingleLimit(c, single.take)
				}
			}
			result, err := q.renderStatement(ctx)
			if err != nil {
				return "", tabula.StatementShape{}, err
			}
			if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectWrite != 0 {
				return "", tabula.StatementShape{}, fmt.Errorf("tabula: DefineRead cannot register write effects")
			}
			if form != "data" && ctx.extraLimit == nil {
				if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectRowLock != 0 {
					return "", tabula.StatementShape{}, fmt.Errorf("tabula: wrapped single-row read cannot carry row locks")
				}
				limit, e := renderSingleLimit(c, single.take)
				if e != nil {
					return "", tabula.StatementShape{}, e
				}
				result.sql = "SELECT * FROM (" + result.sql + ") AS \"result\"" + limit
			}
			return result.sql, result.shape, nil
		})
	if err != nil {
		return nil, err
	}
	for _, shape := range family.shapes {
		if shape.shape.Effects&tabula.EffectRowLock != 0 {
			single.unbounded = false
			if list != nil {
				list.single.unbounded = false
			}
		}
	}
	return &ReadPlan[T, S]{owner: owner, indexes: slices.Clone(indexes), family: family, single: single, list: list}, nil
}

func compileReadList(q ReadSelect) (*readListPlan, error) {
	if q.list == nil {
		return nil, nil
	}
	if q.listRepeated {
		return nil, fmt.Errorf("tabula: WithList may be declared only once")
	}
	spec := q.list
	if spec.ExactCount && q.hasRowLocks() {
		return nil, fmt.Errorf("tabula: exact counts require an unlocked read")
	}
	if spec.WithExists && (q.hasRowLocks() || len(q.group) > 0 || readHasAggregate(q)) {
		return nil, fmt.Errorf("tabula: WithExists requires an unlocked, non-aggregate read")
	}
	listSingle, err := newSingleRead(spec.Forms, len(spec.Orders) > 0, !q.hasRowLocks() && spec.Pages.includesUnpaged())
	if err != nil {
		return nil, err
	}
	p := &readListPlan{
		exact: spec.ExactCount, exists: spec.WithExists, single: listSingle,
		page: rowPagePlan{pages: spec.Pages, orders: make(map[string]*rowOrdering)},
	}
	outer := q.queryOuterPhysical()
	for _, order := range spec.Orders {
		if !rowLabel(order.Name) || len(order.Terms) == 0 || p.page.orders[order.Name] != nil {
			return nil, fmt.Errorf("tabula: invalid or duplicate list order %q", order.Name)
		}
		o := &rowOrdering{name: order.Name, terms: slices.Clone(order.Terms)}
		for i, term := range o.terms {
			value := term.orderValue()
			if len(q.group) == 0 && !readHasAggregate(q) && hasAggregate(value.part) {
				return nil, fmt.Errorf("tabula: list order cannot introduce aggregation")
			}
			if value.part == nil || !groupOrderComparable(value) || (spec.Pages.Keyset && !readComparable(value.kind)) {
				return nil, fmt.Errorf("tabula: order %q requires a supported comparable expression", order.Name)
			}
			for _, prior := range o.terms[:i] {
				if sameExpression(value.part, prior.orderValue().part) {
					return nil, fmt.Errorf("tabula: duplicate term in order %q", order.Name)
				}
			}
		}
		if spec.Pages.Keyset || len(q.distinctOn) != 0 {
			if err := prepareOrderCursor(o, q.project, outer); err != nil {
				return nil, err
			}
		}
		p.page.orders[order.Name] = o
	}
	data, err := p.page.forms(listSingle)
	if err != nil {
		return nil, err
	}
	p.data = make(map[string]rowDataForm, len(data))
	for _, name := range slices.Sorted(maps.Keys(data)) {
		p.data["list."+name] = data[name]
		p.forms = append(p.forms, "list."+name)
	}
	if p.exact {
		if err := queryCountStability(q, make(map[*commonTableNode]bool)); err != nil {
			return nil, err
		}
		p.forms = append(p.forms, "list.count")
	}
	if p.exists {
		p.forms = append(p.forms, "list.exists")
	}
	return p, nil
}

func (q ReadSelect) isSimpleBlock() bool {
	return q.set == nil && len(q.tables) == 0 && q.limit == nil && len(q.group) == 0 &&
		!readHasAggregate(q) && !q.distinct && len(q.distinctOn) == 0 && !q.hasWindows()
}

func (p *readListPlan) renderQuery(ctx *statementContext, q ReadSelect, form string) (string, tabula.StatementShape, error) {
	c := ctx.compiler
	unordered := q
	unordered.order = nil
	orderAggregates := len(q.group) == 0 && readHasAggregate(q) && !readHasAggregate(unordered)

	prepareSummary := func(q *ReadSelect) func() {
		q.lock, q.locks = RowLock{}, nil
		if q.set == nil && q.limit == nil && len(q.distinctOn) > 0 && (len(q.group) > 0 || !readHasAggregate(*q)) {
			keys := q.distinctOn
			q.distinct, q.distinctOn, q.order = true, nil, nil
			q.project = make([]Projection, len(keys))
			for i, value := range keys {
				name := fmt.Sprintf("value_%d", i+1)
				q.project[i] = Projection{
					id:    new(queryFieldIdentity),
					index: i,
					field: tabula.ShapeField{Name: name, Type: value.kind.Qualified(), Nullable: value.nullable},
					part:  value.part, compatible: true, kind: value.kind,
				}
			}
			origOut, origIdx := ctx.output, ctx.indexes
			ctx.output, ctx.indexes = nil, nil
			return func() { ctx.output, ctx.indexes = origOut, origIdx }
		}
		if len(q.distinctOn) == 0 && !orderAggregates && q.limit == nil {
			q.order = nil
		}
		return func() {}
	}

	if form == "list.count" {
		if err := queryCountStability(q, make(map[*commonTableNode]bool)); err != nil {
			return "", tabula.StatementShape{}, err
		}
		c.requireNative("pg_catalog.count()")
		if q.set == nil && len(q.tables) == 0 && q.limit == nil && !q.distinct && len(q.distinctOn) == 0 && len(q.having) == 0 && !q.hasRowLocks() {
			return q.renderSimpleCount(ctx)
		}
		restore := prepareSummary(&q)
		defer restore()
		result, err := q.renderStatement(ctx)
		if err != nil {
			return "", tabula.StatementShape{}, err
		}
		if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectWrite != 0 {
			return "", tabula.StatementShape{}, fmt.Errorf("tabula: a read list cannot execute write effects")
		}
		if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectRowLock != 0 {
			return "", tabula.StatementShape{}, fmt.Errorf("tabula: exact counts require an unlocked read")
		}
		result.shape.Result = []tabula.ShapeField{{Name: "count", Type: typeID(Int8()).Qualified()}}
		result.shape.ResultLineage = nil
		return `SELECT pg_catalog.count(*) AS "count" FROM (` + result.sql + `) AS "counted"`, result.shape, nil
	}
	if form == "list.exists" {
		if q.isSimpleBlock() && !q.hasRowLocks() {
			return q.renderSimpleExists(ctx)
		}
		restore := prepareSummary(&q)
		defer restore()
		result, err := q.renderStatement(ctx)
		if err != nil {
			return "", tabula.StatementShape{}, err
		}
		if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectWrite != 0 {
			return "", tabula.StatementShape{}, fmt.Errorf("tabula: a read list cannot execute write effects")
		}
		if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectRowLock != 0 {
			return "", tabula.StatementShape{}, fmt.Errorf("tabula: WithExists requires an unlocked read")
		}
		result.shape.Result = []tabula.ShapeField{{Name: "exists", Type: typeID(Bool()).Qualified()}}
		result.shape.ResultLineage = nil
		return `SELECT EXISTS (` + result.sql + `) AS "exists"`, result.shape, nil
	}

	data := p.data[form]
	grouped := len(q.group) > 0 || readHasAggregate(q)
	wrapped := q.set != nil || q.limit != nil ||
		len(q.distinctOn) > 0 && data.order != nil ||
		data.page == AfterPage && (grouped || q.distinct || q.hasWindows()) ||
		orderAggregates && data.order != nil

	if !wrapped {
		if data.order != nil {
			q.order = data.order.terms
		}
		if data.page == AfterPage {
			q = q.Where(Pred{part: readSeek{data.order, nil}, kind: Bool()})
		}
		ctx.extraLimit = func(c *typedCompiler) (string, error) {
			return p.page.pageSQL(c, data)
		}
		result, err := q.renderStatement(ctx)
		if err != nil {
			return "", tabula.StatementShape{}, err
		}
		if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectWrite != 0 {
			return "", tabula.StatementShape{}, fmt.Errorf("tabula: a read list cannot execute write effects")
		}
		updateOrderNullability(data.order, result.fields)
		if data.page == FirstPage || data.page == AfterPage {
			proof, err := queryFinalResultProof(result, data.order.terms)
			if err != nil {
				return "", tabula.StatementShape{}, err
			}
			result.shape.Keys = appendKeyRequirements(result.shape.Keys, proof.keys...)
			result.shape.Comparisons = appendComparisonRequirements(result.shape.Comparisons, proof.comparisons...)
		}
		return result.sql, result.shape, nil
	}

	if len(q.distinctOn) == 0 && !orderAggregates && q.limit == nil {
		q.order = nil
	}
	result, err := q.renderStatement(ctx)
	if err != nil {
		return "", tabula.StatementShape{}, err
	}
	if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectWrite != 0 {
		return "", tabula.StatementShape{}, fmt.Errorf("tabula: a read list cannot execute write effects")
	}
	if tabula.ShapeEffects(result.effects.Bits)&tabula.EffectRowLock != 0 {
		return "", tabula.StatementShape{}, fmt.Errorf("tabula: wrapped list results cannot carry row locks")
	}
	names := make([]string, len(result.fields))
	for i, f := range result.fields {
		names[i] = `"result".` + typedQuote(f.name)
	}
	query := "SELECT " + strings.Join(names, ", ") + " FROM (" + result.sql + `) AS "result"`
	updateOrderNullability(data.order, result.fields)
	if data.page == FirstPage || data.page == AfterPage {
		proof, err := queryFinalResultProof(result, data.order.terms)
		if err != nil {
			return "", tabula.StatementShape{}, err
		}
		result.shape.Keys = appendKeyRequirements(result.shape.Keys, proof.keys...)
		result.shape.Comparisons = appendComparisonRequirements(result.shape.Comparisons, proof.comparisons...)
	}
	if data.page == AfterPage {
		after, err := (readSeek{data.order, q.project}).render(c)
		if err != nil {
			return "", tabula.StatementShape{}, err
		}
		query += " WHERE " + after
	}
	if data.order != nil {
		order, err := projectedOrder(data.order, q.project)
		if err != nil {
			return "", tabula.StatementShape{}, err
		}
		query += order
	}
	page, err := p.page.pageSQL(c, data)
	return query + page, result.shape, err
}

func updateOrderNullability(order *rowOrdering, fields []queryResultField) {
	if order == nil {
		return
	}
	for i, term := range order.terms {
		for _, f := range fields {
			if sameExpression(term.orderValue().part, f.value.part) && len(order.nullable) > i {
				order.nullable[i] = order.nullable[i] || f.value.nullable
			}
		}
	}
}

func (q ReadSelect) renderSimpleCount(ctx *statementContext) (string, tabula.StatementShape, error) {
	c := ctx.compiler
	block, err := newQueryBlock(nil, ctx.block.issuer)
	if err != nil {
		return "", tabula.StatementShape{}, err
	}
	prev := c.block
	c.block = block
	defer func() { c.block = prev }()
	local := *ctx
	local.block = block
	from, where, err := q.queryFrom(&local)
	if err != nil {
		return "", tabula.StatementShape{}, err
	}
	groups, aggregate, err := q.checkGrouping(c)
	if err != nil {
		return "", tabula.StatementShape{}, err
	}
	var tail string
	if from != "" {
		tail += " FROM " + from
	}
	tail += whereSQL(where)
	if len(groups) > 0 {
		parts := make([]string, len(groups))
		for i, g := range groups {
			parts[i], err = g.part.render(c)
			if err != nil {
				return "", tabula.StatementShape{}, err
			}
		}
		tail += " GROUP BY " + strings.Join(parts, ", ")
	}
	sql := `SELECT pg_catalog.count(*) AS "count"` + tail
	if aggregate || len(groups) > 0 {
		sql = `SELECT pg_catalog.count(*) AS "count" FROM (SELECT pg_catalog.count(*)` + tail + `) AS "groups"`
	}
	meta, err := c.readRequirements()
	if err != nil {
		return "", tabula.StatementShape{}, err
	}
	meta = mergeQueryShapeRange(c, meta, 0)
	if meta.Effects&tabula.EffectRowLock != 0 {
		return "", tabula.StatementShape{}, fmt.Errorf("tabula: exact counts require an unlocked read")
	}
	meta.Result = []tabula.ShapeField{{Name: "count", Type: typeID(Int8()).Qualified()}}
	meta.RelationFreeSummary = tail == ""
	return sql, meta, nil
}

func (q ReadSelect) renderSimpleExists(ctx *statementContext) (string, tabula.StatementShape, error) {
	c := ctx.compiler
	block, err := newQueryBlock(nil, ctx.block.issuer)
	if err != nil {
		return "", tabula.StatementShape{}, err
	}
	prev := c.block
	c.block = block
	defer func() { c.block = prev }()
	local := *ctx
	local.block = block
	from, where, err := q.queryFrom(&local)
	if err != nil {
		return "", tabula.StatementShape{}, err
	}
	inner := "SELECT 1"
	if from != "" {
		inner += " FROM " + from
	}
	inner += whereSQL(where)
	meta, err := c.readRequirements()
	if err != nil {
		return "", tabula.StatementShape{}, err
	}
	meta = mergeQueryShapeRange(c, meta, 0)
	if meta.Effects&tabula.EffectRowLock != 0 {
		return "", tabula.StatementShape{}, fmt.Errorf("tabula: WithExists requires an unlocked read")
	}
	meta.Result = []tabula.ShapeField{{Name: "exists", Type: typeID(Bool()).Qualified()}}
	meta.RelationFreeSummary = from == "" && len(where) == 0
	return `SELECT EXISTS (` + inner + `) AS "exists"`, meta, nil
}

func (q ReadSelect) resultNode() statementNode { return q }

func (q ReadSelect) renderStatement(ctx *statementContext) (statementResult, error) {
	if ctx == nil || ctx.compiler == nil || ctx.block == nil {
		return statementResult{}, fmt.Errorf("tabula: query needs a statement context")
	}
	if ctx.position != statementRoot && (q.forms.Exact || q.forms.First != FirstDisabled || q.list != nil || q.unscoped) {
		return statementResult{}, fmt.Errorf("tabula: nested queries cannot contain executable families")
	}
	parent := ctx.block
	if ctx.position == statementRoot {
		parent = nil
	}
	block, err := newQueryBlock(parent, ctx.block.issuer)
	if err != nil {
		return statementResult{}, err
	}
	if ctx.position == statementRecursiveStep {
		block.recursive = ctx.block.recursive
	}
	c := ctx.compiler
	metadataStart := len(c.queryShapes)
	previous := c.block
	c.block = block
	defer func() { c.block = previous }()
	local := *ctx
	local.block = block
	prefix, effects, err := renderCommonTables(&local, q.tables)
	if err != nil {
		return statementResult{}, err
	}
	var result statementResult
	if q.set != nil {
		result, err = q.renderSet(&local)
	} else {
		result, err = q.renderQueryBlock(&local)
	}
	if err != nil {
		return statementResult{}, err
	}
	if block.recursive != nil && block.selfUses != 1 {
		return statementResult{}, fmt.Errorf("tabula: recursive step requires exactly one direct self reference")
	}
	result.effects, err = combineStatementEffects(result.effects, effects)
	if err != nil {
		return statementResult{}, err
	}
	result.sql = prefix + result.sql
	localMeta := result.shape
	result.shape, err = c.readRequirements()
	if err != nil {
		return statementResult{}, err
	}
	result.shape.AnyColumnUpdate = append(result.shape.AnyColumnUpdate, localMeta.AnyColumnUpdate...)
	result.shape.Keys = appendKeyRequirements(result.shape.Keys, localMeta.Keys...)
	result.shape.Comparisons = appendComparisonRequirements(result.shape.Comparisons, localMeta.Comparisons...)
	result.shape = mergeQueryShapeRange(c, result.shape, metadataStart)
	result.shape.Effects |= tabula.ShapeEffects(result.effects.Bits)
	result.effects.Bits = uint8(result.shape.Effects)
	result.shape.Result = queryShapeFields(result.fields)
	result.shape.ResultLineage = queryResultLineage(result.fields)
	return result.frozen(), nil
}

func (q ReadSelect) checkGrouping(c *typedCompiler) ([]scalarOperand, bool, error) {
	groups := make([]scalarOperand, len(q.group))
	for i, group := range q.group {
		if isNilBound(group) {
			return nil, false, fmt.Errorf("tabula: GROUP BY requires a declared expression")
		}
		groups[i] = group.groupOperand()
	}
	if err := checkGroupKeys(groups, c.sources); err != nil {
		return nil, false, err
	}
	aggregate, err := groupingExpressions(q.project, q.having, q.order, groups)
	return groups, aggregate, err
}

func (q ReadSelect) renderQueryBlock(ctx *statementContext) (statementResult, error) {
	c := ctx.compiler
	from, where, err := q.queryFrom(ctx)
	if err != nil {
		return statementResult{}, err
	}
	groups, aggregate, err := q.checkGrouping(c)
	if err != nil {
		return statementResult{}, err
	}
	if ctx.position == statementRecursiveStep && (aggregate || q.hasWindows() || q.distinct || len(q.distinctOn) > 0 || q.hasRowLocks()) {
		return statementResult{}, fmt.Errorf("tabula: recursive step forbids grouping, aggregates, distinct and row locks")
	}
	if err = q.checkDistinct(groups, aggregate, queryLocalSources(q)); err != nil {
		return statementResult{}, err
	}
	for _, part := range q.queryExpressions() {
		if err = checkQueryAggregateOwnership(part); err != nil {
			return statementResult{}, err
		}
		if err = checkQueryAggregateNulls(part, c.block); err != nil {
			return statementResult{}, err
		}
	}
	if err := q.checkRowLocks(c, aggregate, c.block.outerPhysical); err != nil {
		return statementResult{}, err
	}
	prefix, err := q.distinctSQL(c)
	if err != nil {
		return statementResult{}, err
	}
	selects, fields, err := c.projectQueryFields(ctx.output, q.project, ctx.indexes)
	if err != nil {
		return statementResult{}, err
	}
	sql := "SELECT " + prefix + strings.Join(selects, ", ")
	if from != "" {
		sql += " FROM " + from
	}
	sql += whereSQL(where)
	if len(groups) > 0 {
		parts := make([]string, len(groups))
		for i, g := range groups {
			parts[i], err = g.part.render(c)
			if err != nil {
				return statementResult{}, err
			}
		}
		sql += " GROUP BY " + strings.Join(parts, ", ")
	}
	if len(q.having) > 0 {
		parts := make([]string, len(q.having))
		for i, p := range q.having {
			parts[i], err = renderRowPredicate(c, p)
			if err != nil {
				return statementResult{}, err
			}
		}
		sql += " HAVING " + strings.Join(parts, " AND ")
	}
	window, err := q.windowClause(c)
	if err != nil {
		return statementResult{}, err
	}
	sql += window
	if len(q.order) > 0 {
		order, e := (&rowOrdering{terms: q.order}).orderSQL(c)
		if e != nil {
			return statementResult{}, e
		}
		sql += order
	}
	limit, err := q.limit.render(c)
	if err != nil {
		return statementResult{}, err
	}
	sql += limit
	if ctx.extraLimit != nil {
		extra, err := ctx.extraLimit(c)
		if err != nil {
			return statementResult{}, err
		}
		sql += extra
	}
	meta := tabula.StatementShape{Effects: tabula.EffectRead}
	lock, err := q.rowLockClauses(c, &meta)
	if err != nil {
		return statementResult{}, err
	}
	sql += lock
	queryProveFields(c, q, fields)
	keys := queryProjectionKeys(c, q, fields)
	if len(q.distinctOn) > 0 {
		proof, err := queryWinnerRequirements(c, q)
		if err != nil {
			return statementResult{}, err
		}
		meta.Keys, meta.Comparisons = proof.keys, proof.comparisons
		for i := range keys {
			keys[i].keys = appendKeyRequirements(keys[i].keys, proof.keys...)
			keys[i].comparisons = appendComparisonRequirements(keys[i].comparisons, proof.comparisons...)
		}
		for i := range fields {
			fields[i].proof = fields[i].proof.combine(proof)
		}
	}
	return statementResult{sql: sql, fields: fields, keys: keys, shape: meta, effects: statementEffects{Bits: uint8(meta.Effects)}}, nil
}

func renderQuerySource(ctx *statementContext, source ReadSource, lateral bool) (string, []queryResultField, []queryResultKey, error) {
	c, b := ctx.compiler, ctx.block
	if isNilBound(source) {
		return "", nil, nil, fmt.Errorf("tabula: undeclared query source")
	}
	if result, ok := source.(QuerySource); ok {
		occurrence := result.occurrence
		if occurrence == nil || isNilBound(occurrence.node) {
			return "", nil, nil, fmt.Errorf("tabula: undeclared result source")
		}
		parent := b
		if !lateral {
			var err error
			parent, err = queryBarrier(b)
			if err != nil {
				return "", nil, nil, err
			}
		}
		if _, unnest := occurrence.node.(unnestQuery); unnest {
			var err error
			parent, err = newQueryBlock(parent, parent.issuer)
			if err != nil {
				return "", nil, nil, err
			}
		}
		child := &statementContext{compiler: c, block: parent, position: statementDerived}
		old := c.block
		c.block = parent
		rendered, err := occurrence.node.renderStatement(child)
		c.block = old
		if err != nil {
			return "", nil, nil, err
		}
		if tabula.ShapeEffects(rendered.effects.Bits)&tabula.EffectWrite != 0 {
			if _, common := occurrence.node.(commonTableReference); !common {
				return "", nil, nil, fmt.Errorf("tabula: derived queries cannot contain write effects")
			}
		}
		if _, common := occurrence.node.(commonTableReference); !common {
			c.queryShapes = append(c.queryShapes, rendered.shape)
		}
		if err = b.addResult(occurrence); err != nil {
			return "", nil, nil, err
		}
		b.resultFields[occurrence] = cloneQueryFields(rendered.fields)
		b.resultKeys[occurrence] = cloneQueryKeys(rendered.keys)
		alias := c.queryAlias()
		b.resultAliases[occurrence] = alias
		sql := rendered.sql
		switch node := occurrence.node.(type) {
		case commonTableReference:
			if node.self && b.recursive != node.common {
				return "", nil, nil, fmt.Errorf("tabula: recursive self reference escaped its step")
			}
			if node.common.seed != nil {
				if b.recursive == node.common {
					b.selfUses++
				} else if queryRecursiveActive(b, node.common) {
					return "", nil, nil, fmt.Errorf("tabula: recursive self reference is not a direct step source")
				}
			}
		case unnestQuery:
			var names []string
			var ordinal string
			for i, f := range rendered.fields {
				if node.columns[i].ordinal {
					ordinal = typedQuote(f.name)
				} else {
					names = append(names, typedQuote(f.name))
				}
			}
			if ordinal != "" {
				names = append(names, ordinal)
			}
			return sql + " AS " + typedQuote(alias) + "(" + strings.Join(names, ", ") + ")", rendered.fields, rendered.keys, nil
		default:
			sql = "(" + sql + ")"
		}
		return sql + " AS " + typedQuote(alias), rendered.fields, rendered.keys, nil
	}
	src, err := source.readSource()
	if err != nil {
		return "", nil, nil, err
	}
	if err = b.addPhysical(src.rel); err != nil {
		return "", nil, nil, err
	}
	alias := c.queryAlias()
	b.physicalAliases[src.rel] = alias
	c.usedSources[src.rel] = true
	if c.queryReads != nil {
		c.queryReads[src.rel.table] = true
	}
	return src.rel.table.SQL() + " AS " + typedQuote(alias), nil, nil, nil
}

func queryRecursiveActive(b *queryBlock, n *commonTableNode) bool {
	for ; b != nil; b = b.parent {
		if b.recursive == n {
			return true
		}
	}
	return false
}

func (q ReadSelect) queryFrom(ctx *statementContext) (string, []string, error) {
	var from string
	var where []string
	c := ctx.compiler
	if q.from != nil {
		var err error
		from, _, _, err = renderQuerySource(ctx, q.from, false)
		if err != nil {
			return "", nil, err
		}
		terms, e := querySourcePredicates(c, q.from)
		if e != nil {
			return "", nil, e
		}
		where = append(where, terms...)
	} else if len(q.joins) > 0 {
		return "", nil, fmt.Errorf("tabula: JOIN requires an initial source")
	}
	for _, join := range q.joins {
		right, _, _, err := renderQuerySource(ctx, join.source, strings.HasSuffix(join.kind, " LATERAL"))
		if err != nil {
			return "", nil, err
		}
		from += " " + join.kind + " " + right
		terms, err := querySourcePredicates(c, join.source)
		if err != nil {
			return "", nil, err
		}
		if strings.HasPrefix(join.kind, "CROSS JOIN") {
			where = append(where, terms...)
		} else {
			if err = checkRowExpr(join.on.part, nil); err != nil {
				return "", nil, err
			}
			on, err := renderRowPredicate(c, join.on)
			if err != nil {
				return "", nil, err
			}
			from += " ON " + strings.Join(append([]string{on}, terms...), " AND ")
		}
		if strings.HasPrefix(join.kind, "LEFT JOIN") {
			if result, ok := join.source.(QuerySource); ok && result.occurrence != nil {
				if ref, ok := result.occurrence.node.(commonTableReference); ok && ref.common == ctx.block.recursive {
					return "", nil, fmt.Errorf("tabula: recursive self cannot be on a nullable join side")
				}
				ctx.block.outerResults[result.occurrence] = true
			} else {
				src, _ := join.source.readSource()
				ctx.block.outerPhysical[src.rel] = true
			}
		}
	}
	for _, p := range q.where {
		if err := checkRowExpr(p.part, nil); err != nil {
			return "", nil, err
		}
		term, err := renderRowPredicate(c, p)
		if err != nil {
			return "", nil, err
		}
		where = append(where, term)
	}
	return from, where, nil
}

func querySourcePredicates(c *typedCompiler, source ReadSource) ([]string, error) {
	if _, result := source.(QuerySource); result {
		return nil, nil
	}
	src, err := source.readSource()
	if err != nil {
		return nil, err
	}
	return src.where(c, nil)
}

func queryLocalSources(q ReadSelect) []rowSource {
	var out []rowSource
	for _, source := range append([]ReadSource{q.from}, queryJoinSources(q.joins)...) {
		if source == nil {
			continue
		}
		if _, result := source.(QuerySource); result {
			continue
		}
		if src, err := source.readSource(); err == nil {
			out = append(out, src)
		}
	}
	return out
}

func queryJoinSources(joins []readJoin) []ReadSource {
	out := make([]ReadSource, len(joins))
	for i, j := range joins {
		out[i] = j.source
	}
	return out
}

func (c *typedCompiler) projectQueryFields(owner *outputLayout, projections []Projection, indexes []int) ([]string, []queryResultField, error) {
	if len(projections) == 0 {
		return nil, nil, fmt.Errorf("tabula: query requires an explicit projection")
	}
	if owner != nil {
		width := len(owner.secrets)
		if indexes != nil {
			width = len(indexes)
		}
		if width != len(projections) {
			return nil, nil, fmt.Errorf("tabula: expected %d projected outputs", width)
		}
	}
	selects := make([]string, len(projections))
	fields := (ReadSelect{project: projections}).queryDeclaredFields()
	names := make(map[string]bool)
	ids := make(map[*queryFieldIdentity]bool)
	for i, p := range projections {
		if !p.compatible || p.part == nil || !typedIdent(p.field.Name) || !queryResultType(p.kind) || names[p.field.Name] || p.id != nil && ids[p.id] {
			return nil, nil, fmt.Errorf("tabula: invalid or duplicate query projection %q", p.field.Name)
		}
		names[p.field.Name] = true
		ids[p.id] = true
		if owner != nil {
			index := i
			if indexes != nil {
				index = indexes[i]
			}
			if index < 0 || index >= len(owner.secrets) || p.target != owner.entry || p.index != index {
				return nil, nil, fmt.Errorf("tabula: incompatible projection for output %q", p.field.Name)
			}
			c.hasSecret = c.hasSecret || owner.secrets[index]
		} else if p.id == nil {
			return nil, nil, fmt.Errorf("tabula: intermediate output requires an exported identity")
		}
		nullable := queryNullable(p.part, p.field.Nullable, c.block)
		if owner != nil && nullable && !owner.nullables[p.index] {
			return nil, nil, fmt.Errorf("tabula: query requires nullable output %q", p.field.Name)
		}
		if err := checkQueryAggregateNulls(p.part, c.block); err != nil {
			return nil, nil, err
		}
		text, err := p.part.render(c)
		if err != nil {
			return nil, nil, err
		}
		selects[i] = text + " AS " + typedQuote(p.field.Name)
		fields[i].value.nullable = nullable
		origins, secret, stability := queryResolvedProvenance(c, p.part)
		fields[i].origins = origins
		fields[i].secret = fields[i].secret || secret
		fields[i].stability = stability
		fields[i].lineage = queryProjectionLineage(c, p.part)
		if ref, ok := p.part.(queryResultRef); ok {
			field, err := c.block.resolveResult(ref.source, ref.id, 0)
			if err != nil {
				return nil, nil, err
			}
			fields[i].stored = field.stored
		}
		c.hasSecret = c.hasSecret || fields[i].secret
	}
	return selects, fields, nil
}

func (q ReadSelect) queryDeclaredFields() []queryResultField {
	if q.set != nil {
		fields := q.set.arms[0].queryDeclaredFields()
		for _, arm := range q.set.arms[1:] {
			other := arm.queryDeclaredFields()
			for i := range fields {
				if i < len(other) {
					fields[i].value.nullable = fields[i].value.nullable || other[i].value.nullable
					fields[i].stored = fields[i].stored && other[i].stored
					fields[i].stability = max(fields[i].stability, other[i].stability)
				}
			}
		}
		return fields
	}
	fields := make([]queryResultField, len(q.project))
	outer := q.queryOuterPhysical()
	for i, p := range q.project {
		fields[i] = queryResultField{
			id: p.id, name: p.field.Name,
			value:     scalarOperand{p.part, p.kind, p.field.Nullable || nullExtended(p.part, outer)},
			stability: queryStability(p.part), secret: p.secret,
		}
		fields[i].origins, fields[i].secret = queryOrigins(p.part, fields[i].secret)
		if ref, ok := p.part.(queryResultRef); ok {
			if source, found := ref.field(); found {
				fields[i].stored = source.stored
			}
		}
		fields[i].value.nullable = fields[i].value.nullable || q.queryResultNull(p.part)
	}
	return fields
}

func (q ReadSelect) queryExpressions() []expressionPart {
	var parts []expressionPart
	for _, p := range q.project {
		parts = append(parts, p.part)
	}
	for _, p := range q.where {
		parts = append(parts, p.part)
	}
	for _, p := range q.having {
		parts = append(parts, p.part)
	}
	for _, j := range q.joins {
		if j.on.part != nil {
			parts = append(parts, j.on.part)
		}
	}
	for _, g := range q.group {
		if !isNilBound(g) {
			parts = append(parts, g.groupOperand().part)
		}
	}
	for _, o := range q.order {
		parts = append(parts, o.orderValue().part)
	}
	for _, d := range q.distinctOn {
		parts = append(parts, d.part)
	}
	return parts
}

func (q ReadSelect) statementSources() ([]rowSource, error) {
	sources, err := commonTableSources(q.tables)
	if err != nil {
		return nil, err
	}
	if q.set != nil {
		for _, arm := range q.set.arms {
			rows, e := arm.statementSources()
			if e != nil {
				return nil, e
			}
			sources = append(sources, rows...)
		}
	}
	if q.from != nil {
		rows, e := querySourceLeaves(q.from)
		if e != nil {
			return nil, e
		}
		sources = append(sources, rows...)
	}
	for _, j := range q.joins {
		rows, e := querySourceLeaves(j.source)
		if e != nil {
			return nil, e
		}
		sources = append(sources, rows...)
	}
	rows, err := queryExpressionSources(q.queryExpressions()...)
	return uniqueQuerySources(append(sources, rows...)), err
}

func querySourceLeaves(source ReadSource) ([]rowSource, error) {
	if isNilBound(source) {
		return nil, fmt.Errorf("tabula: missing query source")
	}
	if q, ok := source.(QuerySource); ok {
		if q.occurrence == nil || isNilBound(q.occurrence.node) {
			return nil, fmt.Errorf("tabula: undeclared query source")
		}
		return q.occurrence.node.statementSources()
	}
	row, err := source.readSource()
	return []rowSource{row}, err
}

func queryExpressionSources(parts ...expressionPart) ([]rowSource, error) {
	var result []rowSource
	for _, p := range parts {
		if p == nil {
			continue
		}
		if q, ok := p.(queryExpression); ok {
			rows, err := q.query.statementSources()
			if err != nil {
				return nil, err
			}
			result = append(result, rows...)
		}
		traits, _ := expressionStructure(p)
		rows, err := queryExpressionSources(traits.children...)
		if err != nil {
			return nil, err
		}
		result = append(result, rows...)
	}
	return uniqueQuerySources(result), nil
}

func uniqueQuerySources(sources []rowSource) []rowSource {
	seen := make(map[*occurrence]bool)
	result := make([]rowSource, 0, len(sources))
	for _, src := range sources {
		if !seen[src.rel] {
			seen[src.rel] = true
			result = append(result, src)
		}
	}
	return result
}

func queryShapeFields(fields []queryResultField) []tabula.ShapeField {
	result := make([]tabula.ShapeField, len(fields))
	for i, f := range fields {
		result[i] = tabula.ShapeField{Name: f.name, Type: f.value.kind.Qualified(), Nullable: f.value.nullable}
	}
	return result
}

func queryResultLineage(fields []queryResultField) []tabula.ResultLineage {
	result := make([]tabula.ResultLineage, len(fields))
	for i, field := range fields {
		result[i] = field.lineage
	}
	return result
}

func queryProjectionLineage(c *typedCompiler, part expressionPart) tabula.ResultLineage {
	switch node := part.(type) {
	case *fieldRef:
		if node != nil && node.source != nil {
			return tabula.ResultLineage{Relation: node.source.table.SQL(), Column: node.name}
		}
	case queryResultRef:
		if field, err := c.block.resolveResult(node.source, node.id, 0); err == nil && field.lineage.CastType == "" {
			return field.lineage
		}
	case scalarNode:
		if node.syntax == scalarCast {
			return tabula.ResultLineage{CastType: node.result.Qualified()}
		}
	case queryOuter:
		if c.block != nil && c.block.parent != nil {
			outer := *c
			outer.block = c.block.parent
			return queryProjectionLineage(&outer, node.value.part)
		}
	}
	return tabula.ResultLineage{}
}

func queryStability(part expressionPart) expressionStability {
	result := expressionImmutable
	if walkExpr(part, func(_ expressionPart, t expressionTraits) error {
		result = max(result, t.stability)
		return nil
	}) != nil {
		return expressionVolatile
	}
	return result
}

func queryOrigins(part expressionPart, secret bool) ([]physicalColumn, bool) {
	var fields []physicalColumn
	_ = walkExpr(part, func(p expressionPart, _ expressionTraits) error {
		switch n := p.(type) {
		case *fieldRef:
			if n != nil && n.source != nil {
				fields = append(fields, physicalColumn{Table: n.source.table, Name: n.name})
				secret = secret || n.secret
			}
		case *typedInput:
			secret = secret || (n != nil && n.secret)
		case queryResultRef:
			if f, ok := n.field(); ok {
				fields = append(fields, f.origins...)
				secret = secret || f.secret
			}
		}
		return nil
	})
	return fields, secret
}

func queryResolvedOrigins(c *typedCompiler, part expressionPart) []physicalColumn {
	origins, _, _ := queryResolvedProvenance(c, part)
	return origins
}

func queryResolvedProvenance(c *typedCompiler, part expressionPart) ([]physicalColumn, bool, expressionStability) {
	var origins []physicalColumn
	secret := false
	switch n := part.(type) {
	case queryResultRef:
		if field, err := c.block.resolveResult(n.source, n.id, 0); err == nil {
			return slices.Clone(field.origins), field.secret, field.stability
		}
		return nil, false, expressionVolatile
	case queryOuter:
		if c.block == nil || c.block.parent == nil {
			return nil, false, expressionVolatile
		}
		outer := *c
		outer.block = c.block.parent
		return queryResolvedProvenance(&outer, n.value.part)
	case *fieldRef:
		if n != nil && n.source != nil {
			origins = []physicalColumn{{Table: n.source.table, Name: n.name}}
			secret = n.secret
		}
	case *typedInput:
		secret = n != nil && n.secret
	}
	traits, ok := expressionStructure(part)
	if !ok {
		return origins, secret, expressionVolatile
	}
	stability := traits.stability
	for _, child := range traits.children {
		fields, childSecret, childStability := queryResolvedProvenance(c, child)
		origins = append(origins, fields...)
		secret = secret || childSecret
		stability = max(stability, childStability)
	}
	return origins, secret, stability
}

func queryNullable(part expressionPart, base bool, b *queryBlock) bool {
	if b == nil {
		return base
	}
	switch n := part.(type) {
	case queryResultRef:
		f, err := b.resolveResult(n.source, n.id, 0)
		return err != nil || f.value.nullable || b.outerResults[n.source]
	case queryOuter:
		return queryNullable(n.value.part, n.value.nullable, b.parent)
	case windowExpression:
		return queryWindowNullable(n, b)
	case scalarNode:
		n.args = slices.Clone(n.args)
		for i, a := range n.args {
			n.args[i].nullable = queryNullable(a.part, a.nullable, b)
		}
		return n.nullableAfterJoin(b.outerPhysical)
	case queryExpression:
		return n.mode != "exists" && n.mode != "array"
	case rowNull, rowBoolTest:
		return false
	case comparison:
		if n.op == "IS DISTINCT FROM" || n.op == "IS NOT DISTINCT FROM" {
			return false
		}
	case aggregateCall:
		return base
	}
	if base || nullExtended(part, b.outerPhysical) {
		return true
	}
	traits, _ := expressionStructure(part)
	for _, child := range traits.children {
		if queryNullable(child, false, b) {
			return true
		}
	}
	return false
}

func (q ReadSelect) queryOuterPhysical() map[*occurrence]bool {
	outer := make(map[*occurrence]bool)
	for _, j := range q.joins {
		if strings.HasPrefix(j.kind, "LEFT JOIN") {
			if _, ok := j.source.(QuerySource); !ok && !isNilBound(j.source) {
				if src, err := j.source.readSource(); err == nil {
					outer[src.rel] = true
				}
			}
		}
	}
	return outer
}

func (q ReadSelect) queryResultNull(part expressionPart) bool {
	b := &queryBlock{outerPhysical: q.queryOuterPhysical(), outerResults: make(map[*queryOccurrence]bool), results: make(map[*queryOccurrence]bool)}
	for _, src := range append([]ReadSource{q.from}, queryJoinSources(q.joins)...) {
		if r, ok := src.(QuerySource); ok {
			b.results[r.occurrence] = true
		}
	}
	for _, j := range q.joins {
		if strings.HasPrefix(j.kind, "LEFT JOIN") {
			if r, ok := j.source.(QuerySource); ok {
				b.outerResults[r.occurrence] = true
			}
		}
	}
	return queryNullable(part, false, b)
}

func checkQueryAggregateOwnership(part expressionPart) error {
	return walkExpr(part, func(_ expressionPart, traits expressionTraits) error {
		if !traits.aggregate {
			return nil
		}
		outer, local := false, false
		var inspect func(expressionPart)
		inspect = func(p expressionPart) {
			switch p.(type) {
			case queryOuter:
				outer = true
				return
			case *fieldRef, queryResultRef:
				local = true
				return
			}
			if t, ok := expressionStructure(p); ok {
				for _, ch := range t.children {
					inspect(ch)
				}
			}
		}
		for _, child := range traits.children {
			inspect(child)
		}
		if outer && !local {
			return fmt.Errorf("tabula: aggregate over outer-only fields must be exported by its owning query")
		}
		return nil
	})
}

func checkQueryAggregateNulls(part expressionPart, block *queryBlock) error {
	return walkExpr(part, func(p expressionPart, _ expressionTraits) error {
		switch n := p.(type) {
		case windowExpression:
			if call, ok := n.function.(aggregateCall); ok {
				call.args = slices.Clone(call.args)
				for i, arg := range call.args {
					call.args[i].nullable = queryNullable(arg.part, arg.nullable, block)
				}
				n.function = call
			}
			return n.validate(block.outerPhysical)
		case aggregateCall:
			n.args = slices.Clone(n.args)
			for i, arg := range n.args {
				n.args[i].nullable = queryNullable(arg.part, arg.nullable, block)
			}
			return n.validate(block.outerPhysical)
		}
		return nil
	})
}

func mergeQueryShapes(c *typedCompiler, meta tabula.StatementShape) tabula.StatementShape {
	return mergeQueryShapeRange(c, meta, 0)
}

func mergeQueryShapeRange(c *typedCompiler, meta tabula.StatementShape, start int) tabula.StatementShape {
	meta = meta.Clone()
	for _, child := range c.queryShapes[start:] {
		child = child.Clone()
		meta.Effects |= child.Effects
		meta.Access = appendQueryMetadata(meta.Access, child.Access)
		meta.Privileges = appendQueryMetadata(meta.Privileges, child.Privileges)
		meta.AnyColumnSelect = appendQueryMetadata(meta.AnyColumnSelect, child.AnyColumnSelect)
		meta.AnyColumnUpdate = appendQueryMetadata(meta.AnyColumnUpdate, child.AnyColumnUpdate)
		meta.SchemaUsage = appendQueryMetadata(meta.SchemaUsage, child.SchemaUsage)
		meta.ForceRLS = appendQueryMetadata(meta.ForceRLS, child.ForceRLS)
		meta.Routines = appendQueryMetadata(meta.Routines, child.Routines)
		meta.UniqueMatches = appendQueryMetadata(meta.UniqueMatches, child.UniqueMatches)
		meta.Defaults = appendQueryMetadata(meta.Defaults, child.Defaults)
		meta.Conflicts = appendQueryMetadata(meta.Conflicts, child.Conflicts)
		meta.ReturningRelations = appendQueryMetadata(meta.ReturningRelations, child.ReturningRelations)
		meta.Keys = appendKeyRequirements(meta.Keys, child.Keys...)
		meta.Comparisons = appendComparisonRequirements(meta.Comparisons, child.Comparisons...)
	}
	return meta
}

func appendQueryMetadata[T any](dst, src []T) []T {
	for _, value := range src {
		if !slices.ContainsFunc(dst, func(old T) bool { return reflect.DeepEqual(old, value) }) {
			dst = append(dst, value)
		}
	}
	return dst
}

func queryResultType(kind catalogType) bool {
	if kind.GoType == nil || kind.Schema == "pg_catalog" && kind.Name == "record" {
		return false
	}
	return kind.Element == nil || kind.Element.Element == nil && queryResultType(*kind.Element)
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
			if !resultComparable(projection.kind) {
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

func projectedName(part expressionPart, projection []Projection) (string, error) {
	for _, p := range projection {
		if sameExpression(part, p.part) {
			return `"result".` + typedQuote(p.field.Name), nil
		}
	}
	return "", fmt.Errorf("tabula: result order must use a projected expression")
}

func projectedOrder(o *rowOrdering, projection []Projection) (string, error) {
	terms := make([]string, len(o.terms))
	for i, term := range o.terms {
		name, err := projectedName(term.orderValue().part, projection)
		if err != nil {
			return "", err
		}
		terms[i] = name + orderDirection(term)
	}
	return " ORDER BY " + strings.Join(terms, ", "), nil
}

type readSeek struct {
	order      *rowOrdering
	projection []Projection
}

func (s readSeek) expressionTraits() expressionTraits {
	parts := make([]expressionPart, 0, len(s.order.terms)*2)
	for i, term := range s.order.terms {
		parts = append(parts, term.orderValue().part, s.order.cursors[i])
	}
	return expressionTraits{identity: "read-seek", children: parts}
}
func (readSeek) nullableAfterJoin(map[*occurrence]bool) bool { return false }

func (s readSeek) render(c *typedCompiler) (string, error) {
	var disjunction, prefix []string
	for i, term := range s.order.terms {
		var value string
		var err error
		if s.projection != nil {
			value, err = projectedName(term.orderValue().part, s.projection)
		} else {
			value, err = term.orderValue().part.render(c)
		}
		if err != nil {
			return "", err
		}
		slot, err := s.order.cursors[i].render(c)
		if err != nil {
			return "", err
		}
		operation, op := "gt", " OPERATOR(pg_catalog.>) "
		if term.desc {
			operation, op = "lt", " OPERATOR(pg_catalog.<) "
		}
		if err := requireReadComparison(c, term.orderValue().kind, operation); err != nil {
			return "", err
		}
		nulls := "(" + slot + " IS NOT NULL AND " + value + " IS NULL)"
		if term.nullsFirst() {
			nulls = "(" + slot + " IS NULL AND " + value + " IS NOT NULL)"
		}
		greater := "(" + value + op + slot + " OR " + nulls + ")"
		terms := append(slices.Clone(prefix), greater)
		disjunction = append(disjunction, "("+strings.Join(terms, " AND ")+")")
		if i < len(s.order.terms)-1 {
			if err := requireReadComparison(c, term.orderValue().kind, "eq"); err != nil {
				return "", err
			}
			prefix = append(prefix, "("+value+" OPERATOR(pg_catalog.=) "+slot+" OR ("+value+" IS NULL AND "+slot+" IS NULL))")
		}
	}
	return "(" + strings.Join(disjunction, " OR ") + ")", nil
}

func readHasAggregate(q ReadSelect) bool {
	if len(q.having) > 0 {
		return true
	}
	for _, p := range q.project {
		if hasAggregate(p.part) {
			return true
		}
	}
	for _, term := range q.order {
		if hasAggregate(term.orderValue().part) {
			return true
		}
	}
	return false
}

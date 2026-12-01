package plan

import (
	"fmt"
	"slices"

	"github.com/0xJean/tabula"
)

// queryValueProof describes a reproducible value, not a unique row. It is
// computed in the producing block. Missing proof fails closed at the consumer.
// exact distinguishes one representation from an equality-class representative.
type queryValueProof struct {
	valid, exact bool
	reason       string
	keys         []tabula.KeyRequirement
	comparisons  []tabula.ComparisonRequirement
}

func (p queryValueProof) frozen() queryValueProof {
	p.keys = appendKeyRequirements(nil, p.keys...)
	p.comparisons = slices.Clone(p.comparisons)
	return p
}

func (p queryValueProof) combine(other queryValueProof) queryValueProof {
	p.valid = p.valid && other.valid
	p.exact = p.exact && other.exact
	if p.reason == "" && !other.valid {
		p.reason = other.reason
	}
	p.keys = appendKeyRequirements(p.keys, other.keys...)
	p.comparisons = appendComparisonRequirements(p.comparisons, other.comparisons...)
	return p
}

func readComparable(t catalogType) bool { return resultComparable(t) }

func queryProjectionKeys(c *typedCompiler, q ReadSelect, fields []queryResultField) []queryResultKey {
	var key queryResultKey
	var values []expressionPart
	switch {
	case q.distinct:
		for _, field := range fields {
			values = append(values, field.value.part)
		}
	case len(q.group) > 0:
		for _, g := range q.group {
			values = append(values, g.groupOperand().part)
		}
	case len(q.distinctOn) > 0:
		for _, v := range q.distinctOn {
			values = append(values, v.part)
		}
	default:
		if readHasAggregate(q) {
			return nil
		}
		for _, source := range append([]ReadSource{q.from}, queryJoinSources(q.joins)...) {
			if source == nil {
				continue
			}
			if result, ok := source.(QuerySource); ok {
				var selected *queryResultKey
				for _, candidate := range c.block.resultKeys[result.occurrence] {
					if len(candidate.fields) == 0 {
						continue
					}
					covered := true
					for _, id := range candidate.fields {
						covered = covered && queryProjectedIdentity(fields, queryResultRef{result.occurrence, id}) != nil
					}
					if covered {
						selected = &candidate
						break
					}
				}
				if selected == nil {
					return nil
				}
				for _, id := range selected.fields {
					values = append(values, queryResultRef{result.occurrence, id})
				}
				key.keys = appendKeyRequirements(key.keys, selected.keys...)
				key.comparisons = appendComparisonRequirements(key.comparisons, selected.comparisons...)
				continue
			}
			src, err := source.readSource()
			if err != nil || len(src.keys) == 0 {
				return nil
			}
			for _, name := range src.keys {
				var found expressionPart
				for _, field := range fields {
					if f, ok := field.value.part.(*fieldRef); ok && f.source == src.rel && f.name == name {
						found = f
						break
					}
				}
				if found == nil {
					return nil
				}
				values = append(values, found)
			}
			key.keys = appendKeyRequirements(key.keys, tabula.KeyRequirement{Relation: src.rel.table.SQL(), Columns: src.keys})
		}
	}
	for _, value := range values {
		id := queryProjectedIdentity(fields, value)
		if id == nil {
			return nil
		}
		key.fields = append(key.fields, id)
		key.comparisons = appendComparisonRequirements(key.comparisons, queryValueComparisons(c, value)...)
	}
	if len(key.fields) == 0 {
		return nil
	}
	return []queryResultKey{key}
}

func queryValueComparisons(c *typedCompiler, part expressionPart) []tabula.ComparisonRequirement {
	if ref, ok := part.(queryResultRef); ok {
		field, err := c.block.resolveResult(ref.source, ref.id, 0)
		if err == nil {
			return appendComparisonRequirements(queryFieldComparisons(field), field.proof.comparisons...)
		}
	}
	comparisons := queryFieldComparisons(queryResultField{origins: queryResolvedOrigins(c, part)})
	traits, _ := expressionStructure(part)
	for _, child := range traits.children {
		comparisons = appendComparisonRequirements(comparisons, queryValueComparisons(c, child)...)
	}
	return comparisons
}

func queryProjectedIdentity(fields []queryResultField, value expressionPart) *queryFieldIdentity {
	for _, field := range fields {
		if sameExpression(value, field.value.part) && field.id != nil && resultComparable(field.value.kind) {
			return field.id
		}
	}
	return nil
}

func queryProveFields(c *typedCompiler, q ReadSelect, fields []queryResultField) {
	groups := make([]scalarOperand, 0, len(q.group))
	for _, g := range q.group {
		groups = append(groups, g.groupOperand())
	}
	for i := range fields {
		f := &fields[i]
		f.proof = proveQueryValue(c, q, f.value.part)
		f.proof.valid = f.proof.valid && f.stability == expressionImmutable && resultComparable(f.value.kind)
		if len(groups) > 0 {
			if f.proof.valid && !stableGroupValue(f.value.part, groups, false) {
				f.proof.valid = false
				f.proof.reason = "tabula: expression depends on the representation of equal GROUP BY values"
			}
			if slices.ContainsFunc(groups, func(g scalarOperand) bool { return sameExpression(g.part, f.value.part) }) {
				f.proof.exact = f.proof.exact && readOrderDeterminesValue(f.value.kind)
			}
		}
		if q.distinct {
			f.proof.exact = f.proof.exact && readOrderDeterminesValue(f.value.kind)
		}
	}
	if q.limit != nil {
		proof := queryLimitValueProof(c, q, fields)
		for i := range fields {
			fields[i].proof = fields[i].proof.combine(proof)
		}
	}
}

func proveQueryValue(c *typedCompiler, q ReadSelect, part expressionPart) queryValueProof {
	t, ok := expressionStructure(part)
	proof := queryValueProof{valid: ok && t.stability == expressionImmutable, exact: true}
	if !proof.valid {
		return proof
	}
	switch n := part.(type) {
	case queryResultRef:
		f, err := c.block.resolveResult(n.source, n.id, 0)
		if err != nil || f.stability != expressionImmutable {
			return queryValueProof{}
		}
		return f.proof.frozen()
	case queryOuter, queryExpression:
		return queryValueProof{} // no traversal proof from an outer/subquery declaration alone
	case *fieldRef:
		proof.valid = readComparable(n.kind)
		proof.comparisons = []tabula.ComparisonRequirement{{Relation: n.source.table.SQL(), Column: n.name}}
		return proof
	case aggregateCall:
		if repeatableReadAggregate(n) != nil {
			return queryValueProof{}
		}
	case windowExpression:
		proof = proof.combine(queryWindowValueProof(c, q, n))
	}
	needExact := true
	switch n := part.(type) {
	case rowNull, rowBoolTest, membership, rowNot, rowOr, conjunction, windowExpression:
		needExact = false
	case comparison:
		needExact = n.op == "LIKE" || n.op == "ILIKE"
	}
	for _, child := range t.children {
		next := proveQueryValue(c, q, child)
		if needExact && !next.exact {
			next.valid = false
		}
		proof = proof.combine(next)
	}
	// Compound expressions can combine implicit collations. Keep this premise
	// separate from the deterministic-collation requirement on each origin.
	proof.comparisons = appendComparisonRequirements(proof.comparisons, queryValueComparisons(c, part)...)
	return proof
}

func queryWindowValueProof(c *typedCompiler, q ReadSelect, n windowExpression) queryValueProof {
	proof := queryValueProof{valid: true, exact: true}
	if queryCountStability(q, make(map[*commonTableNode]bool)) != nil {
		return queryValueProof{}
	}
	if a, ok := n.function.(aggregateCall); ok {
		a.order = n.spec.Order
		if repeatableReadAggregate(a) != nil {
			return queryValueProof{}
		}
	}
	if len(q.group) == 0 && readHasAggregate(q) {
		return proof // the input to this window contains at most one aggregate row
	}
	var fields []queryResultField
	for _, arg := range scalarArgs(n.spec.Partition...) {
		fields = append(fields, queryResultField{id: new(queryFieldIdentity), value: arg})
	}
	for _, term := range n.spec.Order {
		fields = append(fields, queryResultField{id: new(queryFieldIdentity), value: term.orderValue()})
	}
	base := q
	base.project, base.order, base.distinctOn, base.distinct = nil, nil, nil, false
	keys := queryProjectionKeys(c, base, fields)
	if len(keys) == 0 {
		return queryValueProof{}
	}
	proof.keys, proof.comparisons = keys[0].keys, keys[0].comparisons
	return proof
}

// Array expansion preserves an immutable input's values and representations.
// This is deliberately not a uniqueness proof: duplicates and NULL padding
// remain possible, and ordinality never supplies a persistent result key.
func queryUnnestValueProof(c *typedCompiler, value scalarOperand) queryValueProof {
	proof := proveQueryValue(c, ReadSelect{}, value.part)
	proof.valid = proof.valid && proof.exact
	return proof
}

// A bounded subset can change between executions without a total result
// order, even when every row has a key. Keep uniqueness separate from the
// repeatability of the selected subset.
func queryLimitValueProof(c *typedCompiler, q ReadSelect, fields []queryResultField) queryValueProof {
	proof := queryValueProof{valid: true, exact: true}
	if q.limit == nil || q.from == nil && len(q.joins) == 0 || len(q.group) == 0 && readHasAggregate(q) {
		return proof
	}
	q.limit = nil
	ordered := cloneQueryFields(fields)
	for _, term := range q.order {
		value := term.orderValue()
		if queryProjectedIdentity(ordered, value.part) == nil {
			ordered = append(ordered, queryResultField{id: new(queryFieldIdentity), value: value, stability: queryStability(value.part)})
		}
	}
	queryProveFields(c, q, ordered)
	result := statementResult{fields: ordered, keys: queryProjectionKeys(c, q, ordered)}
	proof, err := queryFinalResultProof(result, q.order)
	if err != nil {
		return queryValueProof{}
	}
	// Choosing a row does not turn its value into an equality representative.
	proof.exact = true
	return proof
}

func queryWinnerRequirements(c *typedCompiler, q ReadSelect) (queryValueProof, error) {
	base := q
	base.distinct, base.distinctOn = false, nil
	fields := make([]queryResultField, len(q.order))
	for i, term := range q.order {
		value := term.orderValue()
		fields[i] = queryResultField{id: new(queryFieldIdentity), value: value, stability: queryStability(value.part)}
	}
	queryProveFields(c, base, fields)
	if len(q.group) == 0 && readHasAggregate(q) {
		proof := queryValueProof{valid: true, exact: true}
		for _, f := range fields {
			proof = proof.combine(f.proof)
		}
		if !proof.valid {
			return queryValueProof{}, fmt.Errorf("tabula: DISTINCT ON winner requires proved repeatable values")
		}
		return proof, nil
	}
	result := statementResult{fields: fields, keys: queryProjectionKeys(c, base, fields)}
	proof, err := queryFinalResultProof(result, q.order)
	if err != nil {
		return queryValueProof{}, fmt.Errorf("tabula: DISTINCT ON winner: %w", err)
	}
	return proof, nil
}

func queryFinalResultProof(result statementResult, order []RowTerm) (queryValueProof, error) {
	proof := queryValueProof{valid: true, exact: true}
	var ordered []*queryFieldIdentity
	for _, term := range order {
		id := queryProjectedIdentity(result.fields, term.orderValue().part)
		if id == nil {
			return queryValueProof{}, fmt.Errorf("tabula: result order must use a projected expression")
		}
		ordered = append(ordered, id)
		for _, field := range result.fields {
			if field.id == id {
				if !field.proof.valid || field.stability != expressionImmutable {
					if field.proof.reason != "" {
						return queryValueProof{}, fmt.Errorf("%s", field.proof.reason)
					}
					return queryValueProof{}, fmt.Errorf("tabula: result cursor requires a proved repeatable value and representation")
				}
				proof = proof.combine(field.proof)
			}
		}
	}
	for _, key := range result.keys {
		if len(key.fields) != 0 && !slices.ContainsFunc(key.fields, func(id *queryFieldIdentity) bool { return !slices.Contains(ordered, id) }) {
			proof.keys = appendKeyRequirements(proof.keys, key.keys...)
			proof.comparisons = appendComparisonRequirements(proof.comparisons, key.comparisons...)
			return proof, nil
		}
	}
	return queryValueProof{}, fmt.Errorf("tabula: keyset order requires a proved complete result key")
}

func querySetResultKeys(operation string, arms []statementResult, fields []queryResultField) []queryResultKey {
	if len(arms) == 0 {
		return nil
	}
	for i := range fields {
		p := arms[0].fields[i].proof.frozen()
		for _, arm := range arms[1:] {
			p = p.combine(arm.fields[i].proof)
		}
		if operation != "UNION ALL" {
			p.exact = p.exact && readOrderDeterminesValue(fields[i].value.kind)
		}
		p.comparisons = appendComparisonRequirements(p.comparisons, queryFieldComparisons(fields[i])...)
		fields[i].proof = p
	}
	if !stringsHasAllSuffix(operation) {
		key := queryResultKey{}
		for _, field := range fields {
			if field.id == nil || !resultComparable(field.value.kind) {
				return nil
			}
			key.fields = append(key.fields, field.id)
			key.comparisons = appendComparisonRequirements(key.comparisons, queryFieldComparisons(field)...)
		}
		return []queryResultKey{key}
	}
	if operation != "UNION ALL" {
		// INTERSECT ALL and EXCEPT ALL cannot increase first-arm multiplicity.
		return cloneQueryKeys(arms[0].keys)
	}
	var discriminator []int
	for i := range fields {
		allFixed := true
		for _, arm := range arms {
			_, known := queryConstantClass(arm.fields[i].value.part)
			allFixed = allFixed && known
		}
		if allFixed {
			discriminator = append(discriminator, i)
		}
	}
	if len(discriminator) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	for _, arm := range arms {
		token := ""
		for _, i := range discriminator {
			value, _ := queryConstantClass(arm.fields[i].value.part)
			token += value + "/"
		}
		if seen[token] {
			return nil
		}
		seen[token] = true
	}
	key := queryResultKey{}
	for _, i := range discriminator {
		key.fields = append(key.fields, fields[i].id)
	}
	for _, arm := range arms {
		if len(arm.keys) == 0 || len(arm.keys[0].fields) == 0 {
			return nil
		}
		premise := arm.keys[0]
		for _, id := range premise.fields {
			index := slices.IndexFunc(arm.fields, func(f queryResultField) bool { return f.id == id })
			if index < 0 || fields[index].id == nil {
				return nil
			}
			if !slices.Contains(key.fields, fields[index].id) {
				key.fields = append(key.fields, fields[index].id)
			}
		}
		key.keys = appendKeyRequirements(key.keys, premise.keys...)
		key.comparisons = appendComparisonRequirements(key.comparisons, premise.comparisons...)
	}
	return []queryResultKey{key}
}

func stringsHasAllSuffix(op string) bool {
	return len(op) >= 4 && op[len(op)-4:] == " ALL"
}

// Discriminators must be closed declaration-time SQL facts, never current
// Binding values. NULL and boolean constants formed with IS NULL/NOT suffice
// for arbitrary finite tuples without adding a public literal escape.
func queryConstantClass(part expressionPart) (string, bool) {
	switch n := part.(type) {
	case scalarNode:
		if n.syntax == scalarNull {
			return "null", true
		}
	case rowNull:
		value, ok := queryConstantClass(n.value)
		if ok {
			isNull := value == "null"
			if n.not {
				isNull = !isNull
			}
			if isNull {
				return "true", true
			}
			return "false", true
		}
	case rowBoolTest:
		value, ok := queryConstantClass(n.value)
		if ok {
			if (n.op == "IS TRUE" && value == "true") || (n.op == "IS FALSE" && value == "false") {
				return "true", true
			}
			return "false", true
		}
	case rowNot:
		value, ok := queryConstantClass(n.term.part)
		if ok {
			switch value {
			case "true":
				return "false", true
			case "false":
				return "true", true
			case "null":
				return "null", true
			}
		}
	}
	return "", false
}

func queryFieldComparisons(f queryResultField) []tabula.ComparisonRequirement {
	var comparisons []tabula.ComparisonRequirement
	for i, origin := range f.origins {
		comparisons = appendComparisonRequirements(comparisons, tabula.ComparisonRequirement{Relation: origin.Table.SQL(), Column: origin.Name})
		for _, peer := range f.origins[i+1:] {
			if peer != origin {
				comparisons = appendComparisonRequirements(comparisons, tabula.ComparisonRequirement{
					Relation: origin.Table.SQL(), Column: origin.Name,
					WithRelation: peer.Table.SQL(), WithColumn: peer.Name,
				})
			}
		}
	}
	return comparisons
}

func (q ReadSelect) countExpressions() []expressionPart {
	var parts []expressionPart
	for _, p := range q.where {
		parts = append(parts, p.part)
	}
	for _, p := range q.having {
		parts = append(parts, p.part)
	}
	if q.list != nil {
		for _, p := range q.list.Optional {
			parts = append(parts, p.When.part)
		}
	}
	for _, join := range q.joins {
		if join.on.part != nil {
			parts = append(parts, join.on.part)
		}
	}
	for _, g := range q.group {
		if !isNilBound(g) {
			parts = append(parts, g.groupOperand().part)
		}
	}
	if q.distinct {
		for _, p := range q.project {
			parts = append(parts, p.part)
		}
	}
	for _, v := range q.distinctOn {
		parts = append(parts, v.part)
	}
	return parts
}

func queryCountStability(q ReadSelect, seen map[*commonTableNode]bool) error {
	for _, part := range q.countExpressions() {
		if err := queryCountValue(part, seen); err != nil {
			return err
		}
	}
	if q.set != nil {
		for _, arm := range q.set.arms {
			if q.set.operation != "UNION ALL" {
				for _, field := range arm.queryDeclaredFields() {
					if err := queryCountValue(field.value.part, seen); err != nil {
						return err
					}
				}
			}
			if err := queryCountStability(arm, seen); err != nil {
				return err
			}
		}
	}
	for _, source := range append([]ReadSource{q.from}, queryJoinSources(q.joins)...) {
		if result, ok := source.(QuerySource); ok && result.occurrence != nil {
			switch nested := result.occurrence.node.(type) {
			case ReadSelect:
				if err := queryCountStability(nested, seen); err != nil {
					return err
				}
			case unnestQuery:
				for _, column := range nested.columns {
					if column != nil && !column.ordinal {
						if err := queryCountValue(column.array.part, seen); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	for _, table := range q.tables {
		if table.node == nil || seen[table.node] {
			continue
		}
		seen[table.node] = true
		if nested, ok := table.node.query.(ReadSelect); ok {
			if err := queryCountStability(nested, seen); err != nil {
				return err
			}
		}
		if table.node.step != nil {
			if err := queryCountStability(*table.node.step, seen); err != nil {
				return err
			}
			for _, field := range table.node.step.queryDeclaredFields() {
				if err := queryCountValue(field.value.part, seen); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func queryCountValue(part expressionPart, seen map[*commonTableNode]bool) error {
	if expressionHasVolatile(part) {
		return fmt.Errorf("tabula: exact count cardinality cannot depend on a volatile expression")
	}
	switch n := part.(type) {
	case queryExpression:
		if err := queryCountStability(n.query, seen); err != nil {
			return err
		}
		if n.mode != "exists" {
			for _, field := range n.query.queryDeclaredFields() {
				if err := queryCountValue(field.value.part, seen); err != nil {
					return err
				}
			}
		}
	case queryResultRef:
		if field, ok := n.field(); ok && field.value.part != nil {
			return queryCountValue(field.value.part, seen)
		}
		if n.source != nil {
			if source, ok := n.source.node.(unnestQuery); ok {
				for _, column := range source.columns {
					if column != nil && !column.ordinal {
						if err := queryCountValue(column.array.part, seen); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	traits, _ := expressionStructure(part)
	for _, child := range traits.children {
		if err := queryCountValue(child, seen); err != nil {
			return err
		}
	}
	return nil
}

// Explicit aggregate ordering must determine each emitted value. Equal sort
// keys with different values can otherwise change an array or string boundary.
func repeatableReadAggregate(a aggregateCall) error {
	switch a.fn {
	case "array_agg", "string_agg":
		for _, arg := range a.args {
			if _, constant := arg.part.(*typedInput); !constant && !readOrderDeterminesValue(arg.kind) {
				return fmt.Errorf("tabula: cursor aggregate cannot determine an equal input's representative")
			}
			if !slices.ContainsFunc(a.order, func(term RowTerm) bool { return sameExpression(term.orderValue().part, arg.part) }) {
				if _, ok := arg.part.(*typedInput); !ok {
					return fmt.Errorf("tabula: cursor aggregate order must determine every input value")
				}
			}
		}
	case "min", "max":
		for _, arg := range a.args {
			if _, constant := arg.part.(*typedInput); !constant && !readOrderDeterminesValue(arg.kind) {
				return fmt.Errorf("tabula: cursor aggregate cannot determine an equal input's representative")
			}
		}
	case "sum", "avg":
		for _, arg := range a.args {
			if arg.kind.Name == "float4" || arg.kind.Name == "float8" {
				return fmt.Errorf("tabula: floating aggregate cannot prove a repeatable cursor order")
			}
		}
	}
	return nil
}

// Native equality can identify different observable representations: numeric
// scales, floating signed zero, interval units and padded character values.
// An outer expression can distinguish whichever MIN/MAX or ARRAY_AGG picked.
func readOrderDeterminesValue(kind catalogType) bool {
	if kind.Element != nil {
		return readOrderDeterminesValue(*kind.Element)
	}
	if !readComparable(kind) {
		return false
	}
	switch kind.Name {
	case "numeric", "float4", "float8", "interval", "bpchar", "jsonb", "citext", "timetz":
		return false
	}
	return true
}

// Cursor operators have a closed pg_catalog identity. Record the function
// called by each explicit operator; ORDER BY's index support routines do not
// imply caller EXECUTE grants.
func requireReadComparison(c *typedCompiler, kind catalogType, operation string) error {
	if !readComparable(kind) {
		return fmt.Errorf("tabula: unsupported cursor comparison type")
	}
	name, arg := kind.Name, kind.Qualified()
	if kind.Element != nil {
		name, arg = "array", "pg_catalog.anyarray"
	}
	switch name {
	case "varchar":
		name, arg = "text", "pg_catalog.text"
	case "cidr":
		name, arg = "network", "pg_catalog.inet"
	case "inet":
		name = "network"
	}
	suffix := "_" + operation
	switch name {
	case "bool", "int2", "int4", "int8", "oid", "float4", "float8", "bpchar", "bytea":
		suffix = operation
	}
	if name == "text" && (operation == "eq" || operation == "ne") {
		suffix = operation
	}
	c.requireNative("pg_catalog." + name + suffix + "(" + arg + "," + arg + ")")
	return nil
}

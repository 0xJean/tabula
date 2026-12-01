package plan

import (
	"fmt"
	"slices"
	"strings"

	"github.com/0xJean/tabula"
)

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
		// Set nodes have no ORDER BY of their own. Use an ordered Derived
		// query before bounding a subset that must support traversal.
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
	if !strings.HasSuffix(operation, " ALL") {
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
		var token strings.Builder
		for _, i := range discriminator {
			value, _ := queryConstantClass(arm.fields[i].value.part)
			token.WriteString(value + "/")
		}
		if seen[token.String()] {
			return nil
		}
		seen[token.String()] = true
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
			if value == "null" {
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
				comparisons = appendComparisonRequirements(comparisons, tabula.ComparisonRequirement{Relation: origin.Table.SQL(), Column: origin.Name, WithRelation: peer.Table.SQL(), WithColumn: peer.Name})
			}
		}
	}
	return comparisons
}

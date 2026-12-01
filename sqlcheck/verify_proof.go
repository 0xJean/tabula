package sqlcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/internal/pgstmt"
)

// Recognize only a complete, outer CAST target expression. A cast buried in
// CASE, arithmetic, a subquery, a string or a CTE is not lineage evidence.
func explicitResultCast(query string, index int) (string, bool) {
	spans, err := pgstmt.ScanFragment(query)
	if err != nil || index < 0 {
		return "", false
	}
	var tokens []pgstmt.Span
	for _, s := range spans {
		if s.Kind != pgstmt.Comment {
			tokens = append(tokens, s)
		}
	}
	depth, head, start := 0, "", -1
	for i, t := range tokens {
		if t.Kind == pgstmt.Symbol {
			if t.Text == "(" {
				depth++
			}
			if t.Text == ")" {
				depth--
			}
			continue
		}
		if depth != 0 || t.Kind != pgstmt.Word {
			continue
		}
		if head == "select" && (t.Text == "union" || t.Text == "intersect" || t.Text == "except") {
			// Set resolution may coerce a domain cast in one arm to its base.
			return "", false
		}
		if head == "" {
			switch t.Text {
			case "select", "insert", "update", "delete":
				head = t.Text
				if head == "select" {
					start = i + 1
				}
			}
		} else if head != "select" && t.Text == "returning" {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return "", false
	}
	if wordSpan(tokens, start, "distinct") {
		start++
		if wordSpan(tokens, start, "on") {
			start++
			if start >= len(tokens) || tokens[start].Text != "(" {
				return "", false
			}
			start = spanGroupEnd(tokens, start) + 1
		}
	}
	if start < 0 || start >= len(tokens) {
		return "", false
	}
	depth = 0
	current := 0
	end := len(tokens)
	for i := start; i < len(tokens); i++ {
		t := tokens[i]
		if depth == 0 {
			if t.Kind == pgstmt.Symbol && t.Text == "*" {
				// An expanded projection has no fixed syntax-to-result index.
				return "", false
			}
			if t.Kind == pgstmt.Symbol && t.Text == "," {
				if current == index {
					end = i
					break
				}
				current++
				start = i + 1
				continue
			}
			if t.Kind == pgstmt.Word {
				switch t.Text {
				case "from", "where", "group", "having", "window", "order", "limit", "offset", "fetch", "for", "union", "intersect", "except":
					end = i
					i = len(tokens)
					continue
				}
			}
		}
		if t.Kind == pgstmt.Symbol {
			if t.Text == "(" {
				depth++
			}
			if t.Text == ")" {
				depth--
			}
		}
	}
	if current != index || end <= start {
		return "", false
	}
	value := tokens[start:end]
	if !wordSpan(value, 0, "cast") || len(value) < 7 || value[1].Text != "(" {
		return "", false
	}
	endCast := spanGroupEnd(value, 1)
	if endCast < 0 {
		return "", false
	}
	if endCast != len(value)-1 {
		if endCast != len(value)-3 || !wordSpan(value, endCast+1, "as") ||
			value[endCast+2].Kind != pgstmt.Word && value[endCast+2].Kind != pgstmt.Quoted {
			return "", false
		}
	}
	depth = 0
	target := -1
	for i := 2; i < endCast; i++ {
		t := value[i]
		if t.Kind == pgstmt.Symbol {
			if t.Text == "(" {
				depth++
			}
			if t.Text == ")" {
				depth--
			}
		}
		if depth == 0 && wordSpan(value, i, "as") {
			target = i + 1
		}
	}
	if target < 0 || endCast-target != 3 {
		return "", false
	}
	for _, i := range []int{target, target + 2} {
		if value[i].Kind != pgstmt.Word && value[i].Kind != pgstmt.Quoted {
			return "", false
		}
	}
	if value[target+1].Text != "." {
		return "", false
	}
	return query[value[target].Start:value[target+2].End], true
}

func wordSpan(tokens []pgstmt.Span, i int, word string) bool {
	return i >= 0 && i < len(tokens) && tokens[i].Kind == pgstmt.Word && tokens[i].Text == word
}

func spanGroupEnd(tokens []pgstmt.Span, start int) int {
	depth := 0
	for i := start; i < len(tokens); i++ {
		if tokens[i].Kind != pgstmt.Symbol {
			continue
		}
		switch tokens[i].Text {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

type conflictPlan struct {
	Schema     string   `json:"Schema"`
	Relation   string   `json:"Relation Name"`
	Resolution string   `json:"Conflict Resolution"`
	Arbiters   []string `json:"Conflict Arbiter Indexes"`
}

// Check the actual generic plan's arbiters, not an index that only resembles
// the declaration. EXPLAIN without ANALYZE does not execute a modifying CTE.
func checkWritePlan(ctx context.Context, tx VerificationTx, shape *tabula.StatementShape, data json.RawMessage) error {
	if len(shape.Conflicts) == 0 {
		return nil
	}
	plans, err := conflictPlans(data)
	if err != nil {
		return err
	}
	for _, need := range shape.Conflicts {
		target, err := resolveReadinessItem(MissingRequirement{Kind: "TABLE", Object: need.Relation})
		if err != nil {
			return err
		}
		resolution := "NOTHING"
		if need.DoUpdate {
			resolution = "UPDATE"
		}
		found := false
		for _, plan := range plans {
			if plan.Schema != target.Schema || plan.Relation != target.Name {
				continue
			}
			if found || plan.Resolution != resolution {
				return fmt.Errorf("conflict plan for %s does not match its declaration", need.Relation)
			}
			found = true
			if (need.Constraint != "" || len(need.Columns) > 0) && len(plan.Arbiters) == 0 {
				return fmt.Errorf("conflict plan for %s has no inferred arbiter", need.Relation)
			}
			columns, err := json.Marshal(need.Columns)
			if err != nil {
				return err
			}
			for _, arbiter := range plan.Arbiters {
				var matches bool
				err := tx.Scan(ctx, conflictArbiterSQL, []any{need.Relation, arbiter, need.Constraint, need.DoUpdate, string(columns)}, &matches)
				if err != nil {
					return err
				}
				if !matches {
					return fmt.Errorf("conflict arbiter %s for %s is not an eligible immediate index", arbiter, need.Relation)
				}
			}
		}
		if !found {
			return fmt.Errorf("conflict plan for %s is missing", need.Relation)
		}
	}
	return nil
}

func conflictPlans(data json.RawMessage) ([]conflictPlan, error) {
	var root any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("invalid EXPLAIN JSON: %w", err)
	}
	var out []conflictPlan
	var visit func(any) error
	visit = func(value any) error {
		switch value := value.(type) {
		case map[string]any:
			if _, ok := value["Conflict Resolution"]; ok {
				encoded, err := json.Marshal(value)
				if err != nil {
					return err
				}
				var plan conflictPlan
				if err := json.Unmarshal(encoded, &plan); err != nil {
					return err
				}
				if plan.Schema == "" || plan.Relation == "" || !strings.EqualFold(plan.Resolution, "nothing") && !strings.EqualFold(plan.Resolution, "update") {
					return fmt.Errorf("incomplete conflict plan description")
				}
				plan.Resolution = strings.ToUpper(plan.Resolution)
				out = append(out, plan)
			}
			for _, child := range value {
				if err := visit(child); err != nil {
					return err
				}
			}
		case []any:
			for _, child := range value {
				if err := visit(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	err := visit(root)
	return out, err
}

const conflictArbiterSQL = `SELECT EXISTS (
 SELECT FROM pg_catalog.pg_index ix
 JOIN pg_catalog.pg_class target ON target.oid = ix.indrelid
 JOIN pg_catalog.pg_class idx ON idx.oid = ix.indexrelid AND idx.relnamespace = target.relnamespace
 LEFT JOIN pg_catalog.pg_constraint k ON k.conindid = ix.indexrelid AND k.conrelid = target.oid AND k.contype IN ('p','u','x')
 WHERE target.oid = pg_catalog.to_regclass($1) AND idx.relname::text = $2
   AND ix.indisvalid AND ix.indisready AND ix.indislive AND ix.indimmediate
   AND NOT coalesce(k.condeferrable,false) AND (ix.indisunique OR NOT $4::boolean AND ix.indisexclusion)
   AND ($3::text = '' OR k.conname::text = $3)
   AND ($3::text <> '' OR $5::jsonb = 'null'::jsonb OR pg_catalog.jsonb_array_length($5::jsonb) = 0 OR
     ix.indexprs IS NULL AND ARRAY(
       SELECT att.attname::text FROM pg_catalog.unnest(ix.indkey::smallint[]) WITH ORDINALITY key(attnum,pos)
       JOIN pg_catalog.pg_attribute att ON att.attrelid = target.oid AND att.attnum = key.attnum
       WHERE key.pos <= ix.indnkeyatts ORDER BY att.attname::text COLLATE "C"
     ) = ARRAY(SELECT col FROM pg_catalog.jsonb_array_elements_text($5::jsonb) cols(col) ORDER BY col COLLATE "C"))
)`

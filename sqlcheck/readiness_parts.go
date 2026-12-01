package sqlcheck

import (
	"fmt"
	"slices"
	"strings"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/internal/pgstmt"
)

func proofReadinessItems(keys []tabula.KeyRequirement, comparisons []tabula.ComparisonRequirement) ([]readinessItem, error) {
	var items []readinessItem
	for _, key := range keys {
		columns := slices.Clone(key.Columns)
		slices.Sort(columns)
		if len(columns) == 0 || len(slices.Compact(slices.Clone(columns))) != len(columns) {
			return nil, fmt.Errorf("sqlcheck: key requires distinct columns")
		}
		for _, name := range columns {
			if !catalogName(name) {
				return nil, fmt.Errorf("sqlcheck: invalid key column %q", name)
			}
		}
		item, err := resolveReadinessItem(MissingRequirement{Kind: "KEY", Object: key.Relation, Privilege: "IMMEDIATE PRIMARY KEY (" + strings.Join(columns, ", ") + ")"})
		if err != nil {
			return nil, err
		}
		item.KeyColumns = columns
		items = append(items, item)
	}
	for _, comparison := range comparisons {
		if !catalogName(comparison.Column) {
			return nil, fmt.Errorf("sqlcheck: invalid comparison column")
		}
		item, err := resolveReadinessItem(MissingRequirement{Kind: "COMPARISON", Object: comparison.Relation, Column: comparison.Column, Privilege: "NATIVE DETERMINISTIC ORDER"})
		if err != nil {
			return nil, err
		}
		if comparison.WithRelation != "" || comparison.WithColumn != "" {
			if !catalogName(comparison.WithColumn) {
				return nil, fmt.Errorf("sqlcheck: invalid comparison peer column")
			}
			peer, err := resolveReadinessItem(MissingRequirement{Kind: "COMPARISON", Object: comparison.WithRelation})
			if err != nil {
				return nil, err
			}
			item.WithSchema, item.WithName, item.WithColumn = peer.Schema, peer.Name, comparison.WithColumn
			item.Privilege += " WITH " + comparison.WithRelation + "." + quoteIdent(comparison.WithColumn)
		}
		items = append(items, item)
	}
	return items, nil
}

// Qualified type names are resolved by catalog identity, independent of the
// checking connection's USAGE on the routine or argument type's schema.
// PostgreSQL handles unqualified SQL type spellings such as "double precision".
type readinessType struct {
	Spelling, Schema, Name string
	Array                  bool
}

func resolveReadinessItem(m MissingRequirement) (readinessItem, error) {
	item := readinessItem{MissingRequirement: m}
	if !catalogName(m.Object) {
		return item, fmt.Errorf("sqlcheck: invalid %s name %q", m.Kind, m.Object)
	}
	if m.Kind == "SCHEMA" {
		item.Schema = m.Object
		return item, nil
	}
	tokens, err := pgstmt.ScanFragment(m.Object)
	if err != nil {
		return item, fmt.Errorf("sqlcheck: invalid %s %q: %w", m.Kind, m.Object, err)
	}
	schema, name, ok := readinessQualifiedName(tokens)
	if !ok {
		return item, fmt.Errorf("sqlcheck: expected schema-qualified %s name, got %q", m.Kind, m.Object)
	}
	item.Schema, item.Name = schema, name
	if m.Kind == "FUNCTION" {
		item.Args, err = readinessArgs(m.Object, tokens[3:])
		return item, err
	}
	if len(tokens) != 3 {
		return item, fmt.Errorf("sqlcheck: invalid relation name %q", m.Object)
	}
	return item, nil
}

func readinessQualifiedName(tokens []pgstmt.Span) (schema, name string, ok bool) {
	if len(tokens) < 3 || tokens[1].Text != "." {
		return "", "", false
	}
	ident := func(token pgstmt.Span) string {
		switch token.Kind {
		case pgstmt.Word:
			return token.Text
		case pgstmt.Quoted:
			return strings.ReplaceAll(token.Text[1:len(token.Text)-1], `""`, `"`)
		default:
			return ""
		}
	}
	schema, name = ident(tokens[0]), ident(tokens[2])
	return schema, name, catalogName(schema) && catalogName(name)
}

func readinessArgs(signature string, tokens []pgstmt.Span) ([]readinessType, error) {
	bad := fmt.Errorf("sqlcheck: invalid function signature %q", signature)
	if len(tokens) < 2 || tokens[0].Text != "(" || tokens[len(tokens)-1].Text != ")" {
		return nil, bad
	}
	tokens = tokens[1 : len(tokens)-1]
	args := []readinessType{}
	for len(tokens) > 0 {
		end, depth := 0, 0
		for end < len(tokens) {
			t := tokens[end]
			if t.Text == "," && depth == 0 {
				break
			}
			switch t.Text {
			case "(":
				depth++
			case ")":
				depth--
			}
			if depth < 0 || t.Kind == pgstmt.Comment || t.Kind == pgstmt.Literal || t.Kind == pgstmt.Param {
				return nil, bad
			}
			end++
		}
		if end == 0 || depth != 0 || end == len(tokens)-1 {
			return nil, bad
		}
		arg := tokens[:end]
		typ := readinessType{Spelling: signature[arg[0].Start:arg[len(arg)-1].End]}
		if schema, name, ok := readinessQualifiedName(arg); ok {
			typ.Schema, typ.Name = schema, name
			// A schema-qualified catalog type name optionally takes array suffixes.
			// Dimensions do not change a PostgreSQL array type's identity.
			for rest := arg[3:]; len(rest) > 0; rest = rest[2:] {
				if len(rest) < 2 || rest[0].Text != "[" || rest[1].Text != "]" {
					return nil, bad
				}
				typ.Array = true
			}
		}
		args = append(args, typ)
		if end == len(tokens) {
			break
		}
		tokens = tokens[end+1:]
	}
	return args, nil
}

func writeReadinessItems(n ReadinessNeeds) ([]readinessItem, error) {
	var out []readinessItem
	for _, need := range n.UniqueMatches {
		columns, err := writeRequirementColumns(need.Columns)
		if err != nil {
			return nil, err
		}
		if len(columns) == 0 {
			return nil, fmt.Errorf("sqlcheck: unique match requires distinct columns")
		}
		item, err := resolveReadinessItem(MissingRequirement{Kind: "UNIQUE", Object: need.Relation, Privilege: "IMMEDIATE UNIQUE MATCH (" + strings.Join(columns, ", ") + ")"})
		if err != nil {
			return nil, err
		}
		item.KeyColumns = columns
		out = append(out, item)
	}
	for _, need := range n.Defaults {
		columns, err := writeRequirementColumns(need.Columns)
		if err != nil {
			return nil, err
		}
		if len(columns) == 0 && !need.IncludesOmitted {
			return nil, fmt.Errorf("sqlcheck: defaults require distinct columns")
		}
		if need.IncludesOmitted {
			supplied, err := writeRequirementColumns(need.InsertColumns)
			if err != nil {
				return nil, err
			}
			item, err := resolveReadinessItem(MissingRequirement{Kind: "INSERT_DEFAULTS", Object: need.Relation})
			if err != nil {
				return nil, err
			}
			item.KeyColumns = supplied
			out = append(out, item)
			exists := item
			exists.Kind, exists.Privilege = "TABLE", "EXISTS"
			out = append(out, exists)
			for _, column := range supplied {
				exists.Kind, exists.Column = "COLUMN", column
				out = append(out, exists)
			}
		} else if len(need.InsertColumns) > 0 {
			return nil, fmt.Errorf("sqlcheck: insert columns require omitted-default discovery")
		}
		for _, column := range columns {
			item, err := resolveReadinessItem(MissingRequirement{Kind: "DEFAULT", Object: need.Relation, Column: column, Privilege: "DEFAULT VALUE"})
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
	}
	for _, need := range n.Conflicts {
		columns, err := writeRequirementColumns(need.Columns)
		if err != nil {
			return nil, err
		}
		if need.Constraint != "" && (!catalogName(need.Constraint) || len(columns) > 0) {
			return nil, fmt.Errorf("sqlcheck: conflict requires one constraint or inference columns")
		}
		if need.DoUpdate && need.Constraint == "" && len(columns) == 0 {
			return nil, fmt.Errorf("sqlcheck: conflict update requires a target")
		}
		item, err := resolveReadinessItem(MissingRequirement{Kind: "CONFLICT", Object: need.Relation, Privilege: "IMMEDIATE CONFLICT ARBITER"})
		if err != nil {
			return nil, err
		}
		item.KeyColumns, item.Constraint, item.ConflictUpdate = columns, need.Constraint, need.DoUpdate
		out = append(out, item)
	}
	return out, nil
}

func writeRequirementColumns(names []string) ([]string, error) {
	out := append([]string{}, names...)
	slices.Sort(out)
	for i, name := range out {
		if !catalogName(name) || i > 0 && out[i-1] == name {
			return nil, fmt.Errorf("sqlcheck: invalid or duplicate requirement column")
		}
	}
	return out, nil
}

func cloneUniqueMatches(in []tabula.UniqueMatchRequirement) []tabula.UniqueMatchRequirement {
	out := slices.Clone(in)
	for i := range out {
		out[i].Columns = slices.Clone(out[i].Columns)
	}
	return out
}
func cloneDefaults(in []tabula.DefaultRequirement) []tabula.DefaultRequirement {
	out := slices.Clone(in)
	for i := range out {
		out[i].Columns = slices.Clone(out[i].Columns)
		out[i].InsertColumns = slices.Clone(out[i].InsertColumns)
	}
	return out
}
func cloneConflicts(in []tabula.ConflictRequirement) []tabula.ConflictRequirement {
	out := slices.Clone(in)
	for i := range out {
		out[i].Columns = slices.Clone(out[i].Columns)
	}
	return out
}

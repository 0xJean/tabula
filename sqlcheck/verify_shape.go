package sqlcheck

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/0xJean/tabula"
)

const allowedTypeOIDSQL = `WITH RECURSIVE actual_chain AS (
 SELECT oid, typbasetype, typelem FROM pg_catalog.pg_type WHERE oid = $1::oid
 UNION ALL
 SELECT t.oid, t.typbasetype, t.typelem FROM pg_catalog.pg_type t JOIN actual_chain p ON t.oid = p.typbasetype
), actual_base AS (
 SELECT oid, typelem FROM actual_chain WHERE typbasetype = 0
), actual_elem_chain AS (
 SELECT t.oid, t.typbasetype, t.typarray FROM pg_catalog.pg_type t JOIN actual_base b ON b.typelem <> 0 AND t.oid = b.typelem AND t.typarray = b.oid
 UNION ALL
 SELECT t.oid, t.typbasetype, t.typarray FROM pg_catalog.pg_type t JOIN actual_elem_chain p ON t.oid = p.typbasetype
), actual_oids AS (
 SELECT oid FROM actual_chain
 UNION
 SELECT typarray FROM actual_elem_chain WHERE typbasetype = 0 AND typarray <> 0
)
SELECT EXISTS (
 SELECT FROM pg_catalog.jsonb_array_elements_text($2::jsonb) AS allowed(name)
 WHERE pg_catalog.to_regtype(allowed.name)::oid IN (SELECT oid FROM actual_oids)
), pg_catalog.format_type($1::oid, NULL)`

func checkAllowedTypeOID(ctx context.Context, tx VerificationTx, actualOID uint32, allowed []string) (bool, string, error) {
	if actualOID == 0 {
		return false, "unknown", nil
	}
	raw, err := json.Marshal(allowed)
	if err != nil {
		return false, "", err
	}
	var matches bool
	var actualName string
	if err := tx.Scan(ctx, allowedTypeOIDSQL, []any{actualOID, string(raw)}, &matches, &actualName); err != nil {
		return false, "", err
	}
	return matches, actualName, nil
}

// checkTypeOID verifies actualOID against allowed (when non-empty) or exactType.
func checkTypeOID(ctx context.Context, tx VerificationTx, label string, actualOID uint32, exactType string, allowed []string) error {
	if len(allowed) > 0 {
		matches, actualName, err := checkAllowedTypeOID(ctx, tx, actualOID, allowed)
		if err != nil {
			return err
		}
		if !matches {
			return fmt.Errorf("%s has PostgreSQL type %s, not compatible with %v", label, actualName, allowed)
		}
		return nil
	}
	var matches bool
	if err := tx.Scan(ctx, `SELECT pg_catalog.to_regtype($1)::oid = $2::oid`, []any{exactType, actualOID}, &matches); err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("%s differs from %s", label, exactType)
	}
	return nil
}

func checkVerificationShape(ctx context.Context, tx VerificationTx, name, query string, params int, s *tabula.StatementShape) error {
	if len(s.Inputs) != params {
		return fmt.Errorf("prepared statement has %d inputs, expected %d", params, len(s.Inputs))
	}
	for i, in := range s.Inputs {
		if len(in.AllowedTypes) > 0 {
			var paramOID uint32
			if err := tx.Scan(ctx, `SELECT coalesce(parameter_types[$2]::oid, 0) FROM pg_catalog.pg_prepared_statements WHERE name = $1`, []any{name, i + 1}, &paramOID); err != nil {
				return err
			}
			if err := checkTypeOID(ctx, tx, fmt.Sprintf("prepared input %q at $%d", in.Name, i+1), paramOID, in.Type, in.AllowedTypes); err != nil {
				return err
			}
			continue
		}
		var matches bool
		err := tx.Scan(ctx, `SELECT parameter_types[$2] IS NOT DISTINCT FROM pg_catalog.to_regtype($3)
FROM pg_catalog.pg_prepared_statements WHERE name = $1`, []any{name, i + 1, in.Type}, &matches)
		if err != nil {
			return err
		}
		if !matches {
			return fmt.Errorf("prepared input %q at $%d differs from %s", in.Name, i+1, in.Type)
		}
	}
	for _, col := range s.PhysicalColumns {
		var matches bool
		err := tx.Scan(ctx, `SELECT EXISTS (SELECT FROM pg_catalog.pg_attribute AS a
WHERE attrelid = pg_catalog.to_regclass($1) AND attname = $2 AND attnum > 0 AND NOT attisdropped
 AND a.atttypid = pg_catalog.to_regtype($3) AND ($4::integer IS NULL OR a.atttypmod = $4))`, []any{col.Relation, col.Name, col.Type, col.TypeMod}, &matches)
		if err != nil {
			return err
		}
		if !matches {
			if col.TypeMod != nil {
				return fmt.Errorf("physical column %s.%s differs from %s with type modifier %d", col.Relation, col.Name, col.Type, *col.TypeMod)
			}
			return fmt.Errorf("physical column %s.%s differs from %s", col.Relation, col.Name, col.Type)
		}
	}
	if err := checkVerificationProof(ctx, tx, s); err != nil {
		return err
	}
	if len(s.Result) == 0 {
		return nil
	}
	description, err := tx.Describe(ctx, name+"_d", query)
	if errors.Is(err, ErrDescribeRequired) && !descriptionNeedsProtocol(query, s) {
		if old, ok := tx.(sqlVerificationTx); ok {
			if s.Effects&tabula.EffectRowLock != 0 {
				if s.StructSQL {
					query, err = stripSQLRowLock(query)
				} else {
					query, err = lockProjectionQuery(query)
				}
				if err != nil {
					return err
				}
			}
			return checkReadResult(ctx, old.tx, query, params, s.Result)
		}
	}
	if err != nil {
		return err
	}
	return checkDescription(ctx, tx, query, params, s, description)
}

func checkVerificationProof(ctx context.Context, tx VerificationTx, s *tabula.StatementShape) error {
	if len(s.Keys)+len(s.Comparisons)+len(s.UniqueMatches)+len(s.Defaults)+len(s.Conflicts) == 0 {
		return nil
	}
	var role string
	if err := tx.Scan(ctx, "SELECT CURRENT_USER", nil, &role); err != nil {
		return err
	}
	input, err := marshalReadinessItems([]ReadinessNeeds{{
		Keys: s.Keys, Comparisons: s.Comparisons, UniqueMatches: s.UniqueMatches, Defaults: s.Defaults, Conflicts: s.Conflicts,
	}})
	if err != nil {
		return err
	}
	var missing []MissingRequirement
	err = tx.Each(ctx, readinessSQL, []any{role, input}, func(scan func(...any) error) error {
		var need MissingRequirement
		if err := scan(&need.Kind, &need.Object, &need.Column, &need.Privilege); err != nil {
			return err
		}
		missing = append(missing, need)
		return nil
	})
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("sqlcheck: shape requirements: %v", missing)
	}
	return nil
}

func checkDescription(ctx context.Context, tx VerificationTx, query string, params int, s *tabula.StatementShape, d Description) error {
	if len(d.Parameters) != params {
		return fmt.Errorf("protocol parameter count differs from prepared statement")
	}
	for i, oid := range d.Parameters {
		label := fmt.Sprintf("protocol input %q", s.Inputs[i].Name)
		if len(s.Inputs[i].AllowedTypes) > 0 {
			label = fmt.Sprintf("protocol input %q at $%d", s.Inputs[i].Name, i+1)
		}
		if err := checkTypeOID(ctx, tx, label, oid, s.Inputs[i].Type, s.Inputs[i].AllowedTypes); err != nil {
			return err
		}
	}
	if len(d.Fields) != len(s.Result) {
		return fmt.Errorf("prepared result has %d fields, expected %d", len(d.Fields), len(s.Result))
	}
	if len(s.ResultLineage) != 0 && len(s.ResultLineage) != len(s.Result) {
		return fmt.Errorf("result lineage must follow the ordered result fields")
	}
	for _, lineage := range s.ResultLineage {
		if (lineage.Relation == "") != (lineage.Column == "") || lineage.CastType != "" && lineage.Relation != "" {
			return fmt.Errorf("result lineage requires either a complete physical origin or an outer cast")
		}
	}
	needsLogicalProbe := false
	for i, want := range s.Result {
		got := d.Fields[i]
		if got.Name != want.Name {
			return fmt.Errorf("prepared result field %d is %q, expected %q", i+1, got.Name, want.Name)
		}
		if len(want.AllowedTypes) > 0 {
			if err := checkTypeOID(ctx, tx, fmt.Sprintf("prepared result %q at position %d", want.Name, i+1), got.TypeOID, want.Type, want.AllowedTypes); err != nil {
				return err
			}
			continue
		}
		var expected, base uint32
		err := tx.Scan(ctx, `WITH RECURSIVE types AS (
 SELECT oid, typbasetype FROM pg_catalog.pg_type WHERE oid = pg_catalog.to_regtype($1)
 UNION ALL SELECT t.oid, t.typbasetype FROM pg_catalog.pg_type t JOIN types p ON t.oid = p.typbasetype
) SELECT pg_catalog.to_regtype($1)::oid, oid FROM types WHERE typbasetype = 0`, []any{want.Type}, &expected, &base)
		if err != nil {
			return fmt.Errorf("result %q type %s: %w", want.Name, want.Type, err)
		}
		if got.TypeOID == expected {
			continue
		}
		if expected == base || got.TypeOID != base {
			return fmt.Errorf("prepared result %q differs from %s", want.Name, want.Type)
		}
		var lineage tabula.ResultLineage
		if len(s.ResultLineage) > 0 {
			lineage = s.ResultLineage[i]
		}
		verified, err := verifyLogicalOrigin(ctx, tx, got, expected, lineage)
		if err != nil {
			return err
		}
		if !verified && lineage.CastType != "" {
			verified, err = verifyResultCast(ctx, tx, query, i, expected, lineage.CastType)
			if err != nil {
				return err
			}
		}
		if !verified {
			if descriptionNeedsProtocol(query, s) {
				return fmt.Errorf("result %q: logical domain %s cannot be established from its base wire type", want.Name, want.Type)
			}
			needsLogicalProbe = true
		}
	}
	if !needsLogicalProbe {
		return nil
	}
	var err error
	if s.Effects&tabula.EffectRowLock != 0 {
		query, err = lockProjectionQuery(query)
		if err != nil {
			return err
		}
	}
	return logicalReadProbe(ctx, tx, query, params, s.Result)
}

func verifyLogicalOrigin(ctx context.Context, tx VerificationTx, field DescribedField, expected uint32, lineage tabula.ResultLineage) (bool, error) {
	if lineage.CastType != "" && (lineage.Relation != "" || lineage.Column != "") {
		return false, fmt.Errorf("result lineage cannot combine physical origin and cast")
	}
	if field.TableOID == 0 || field.Attribute <= 0 {
		return false, nil
	}
	var matches bool
	err := tx.Scan(ctx, `SELECT EXISTS (SELECT FROM pg_catalog.pg_attribute a
WHERE a.attrelid = $1::oid AND a.attnum = $2 AND NOT a.attisdropped AND a.atttypid = $3::oid
 AND ($4::text = '' OR a.attrelid = pg_catalog.to_regclass($4)) AND ($5::text = '' OR a.attname::text = $5))`, []any{field.TableOID, field.Attribute, expected, lineage.Relation, lineage.Column}, &matches)
	return matches, err
}

func verifyResultCast(ctx context.Context, tx VerificationTx, query string, index int, expected uint32, declared string) (bool, error) {
	actual, ok := explicitResultCast(query, index)
	if !ok {
		return false, nil
	}
	var matches bool
	err := tx.Scan(ctx, `SELECT pg_catalog.to_regtype($1)::oid = $3::oid AND pg_catalog.to_regtype($2)::oid = $3::oid`, []any{actual, declared, expected}, &matches)
	return matches, err
}

// A LIMIT 0 source supplies the real PostgreSQL tuple descriptor without
// evaluating target rows or expressions. The outer join yields one NULL row
// whose field types we can inspect, including domains and extension types.
func checkReadResult(ctx context.Context, tx *sql.Tx, query string, params int, fields []tabula.ShapeField) error {
	for _, field := range fields {
		if len(field.AllowedTypes) > 0 {
			return checkReadResultAllowed(ctx, tx, query, params, fields)
		}
	}
	names := make([]string, len(fields))
	checks := make([]string, len(fields))
	args := make([]any, params, params+len(fields))
	for i, field := range fields {
		names[i] = field.Name
		args = append(args, field.Type)
		checks[i] = "(pg_catalog.pg_typeof(r." + quoteIdent(field.Name) + ") = pg_catalog.to_regtype($" + strconv.Itoa(len(args)) + "))"
	}
	probe := "SELECT r.*, COALESCE(" + strings.Join(checks, " AND ") +
		", false) FROM (VALUES (1)) AS seed LEFT JOIN (SELECT * FROM (" + query + "\n) AS result LIMIT 0) AS r ON true"
	rows, err := tx.QueryContext(ctx, probe, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	if len(cols) != len(fields)+1 || !slices.Equal(cols[:len(cols)-1], names) {
		return fmt.Errorf("prepared result fields differ from %v", names)
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return fmt.Errorf("missing result description")
	}
	var matches bool
	dest := make([]any, len(cols))
	for i := range fields {
		dest[i] = new(any)
	}
	dest[len(fields)] = &matches
	if err := rows.Scan(dest...); err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("prepared result types differ from declared types for %v", names)
	}
	return rows.Err()
}

func readResultColumnNames(ctx context.Context, tx *sql.Tx, query string, args []any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT * FROM ("+query+"\n) AS result LIMIT 0", args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cols, nil
}

func checkReadResultAllowed(ctx context.Context, tx *sql.Tx, query string, params int, fields []tabula.ShapeField) error {
	args := make([]any, params)
	cols, err := readResultColumnNames(ctx, tx, query, args)
	if err != nil {
		return err
	}
	if len(cols) != len(fields) {
		return fmt.Errorf("prepared result has %d fields, expected %d", len(cols), len(fields))
	}
	exprs := make([]string, len(fields))
	for i, want := range fields {
		if cols[i] != want.Name {
			return fmt.Errorf("prepared result field %d is %q, expected %q", i+1, cols[i], want.Name)
		}
		exprs[i] = "pg_catalog.pg_typeof(r." + quoteIdent(want.Name) + ")::oid"
	}
	probe := "SELECT " + strings.Join(exprs, ", ") +
		" FROM (VALUES (1)) AS seed LEFT JOIN (SELECT * FROM (" + query + "\n) AS result LIMIT 0) AS r ON true"
	oids := make([]uint32, len(fields))
	dest := make([]any, len(fields))
	for i := range oids {
		dest[i] = &oids[i]
	}
	if err := tx.QueryRowContext(ctx, probe, args...).Scan(dest...); err != nil {
		return err
	}
	vtx := sqlVerificationTx{tx}
	for i, want := range fields {
		label := fmt.Sprintf("prepared result %q", want.Name)
		if len(want.AllowedTypes) > 0 {
			label = fmt.Sprintf("prepared result %q at position %d", want.Name, i+1)
		}
		if err := checkTypeOID(ctx, vtx, label, oids[i], want.Type, want.AllowedTypes); err != nil {
			return err
		}
	}
	return nil
}

// Only a proven read reaches this legacy logical-type probe. Native names and
// base OIDs have already been checked by Describe on the unchanged statement.
func logicalReadProbe(ctx context.Context, tx VerificationTx, query string, params int, fields []tabula.ShapeField) error {
	args := make([]any, params, params+len(fields))
	checks := make([]string, len(fields))
	for i, field := range fields {
		args = append(args, field.Type)
		checks[i] = "pg_catalog.pg_typeof(r." + quoteIdent(field.Name) + ") = pg_catalog.to_regtype($" + strconv.Itoa(len(args)) + ")"
	}
	probe := "SELECT COALESCE(" + strings.Join(checks, " AND ") + ", false) FROM (VALUES (1)) AS seed LEFT JOIN (SELECT * FROM (" + query + ") AS result LIMIT 0) AS r ON true"
	var matches bool
	if err := tx.Scan(ctx, probe, args, &matches); err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("prepared result types differ from declared types")
	}
	return nil
}

package sqlcheck

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/internal/pgstmt"
)

func PrepareStatement(ctx context.Context, tx *sql.Tx, query, role string) error {
	return prepareShape(ctx, tx, query, role, nil)
}

func prepareShape(ctx context.Context, tx *sql.Tx, query, role string, shape *tabula.StatementShape) error {
	return prepareUsingShape(ctx, sqlVerificationTx{tx}, query, role, shape)
}

func VerifyStatements(ctx context.Context, db *sql.DB, defs []tabula.Definition, role string) ([]string, error) {
	return VerifyStatementsUsing(ctx, sqlVerifier{db}, defs, role)
}

func VerifyViewStatements(ctx context.Context, db *sql.DB, views []tabula.ViewDefinition, role string) ([]string, error) {
	return VerifyStatements(ctx, db, ViewsToDefinitions(views), role)
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

type Statement struct {
	Name     string
	SQL      string
	Access   []PolicyAccess         `json:",omitempty"`
	NoAccess bool                   `json:",omitempty"`
	Shape    *tabula.StatementShape `json:",omitempty"`
}

type RoleStatements map[string][]Statement

func (r RoleStatements) AddDefinitions(role string, defs ...tabula.Definition) {
	sorted := slices.Clone(defs)
	slices.SortFunc(sorted, func(a, b tabula.Definition) int { return strings.Compare(a.Name, b.Name) })
	for _, d := range sorted {
		for _, k := range slices.Sorted(maps.Keys(d.Statements)) {
			r[role] = append(r[role], definitionStatement(d, k, d.Name+"/"+k))
		}
	}
}

func (r RoleStatements) AddViews(role string, views ...tabula.ViewDefinition) {
	r.AddDefinitions(role, ViewsToDefinitions(views)...)
}

func auditRole(ctx context.Context, tx *sql.Tx, role string) error {
	return auditVerificationRole(ctx, sqlVerificationTx{tx}, role)
}

func (r RoleStatements) validate() error {
	if len(r) == 0 {
		return fmt.Errorf("empty role workload")
	}
	for _, role := range slices.Sorted(maps.Keys(r)) {
		if strings.TrimSpace(role) == "" || len(r[role]) == 0 {
			return fmt.Errorf("role %q requires a nonempty workload", role)
		}
		names := map[string]bool{}
		for _, s := range r[role] {
			if strings.TrimSpace(s.Name) == "" || names[s.Name] {
				return fmt.Errorf("%s: missing or duplicate statement name %q", role, s.Name)
			}
			if _, ok := pgstmt.DML(s.SQL); !ok {
				return fmt.Errorf("%s/%s: expected one data statement", role, s.Name)
			}
			if s.NoAccess && len(s.Access) > 0 {
				return fmt.Errorf("%s/%s: cannot combine NoAccess with Access", role, s.Name)
			}
			names[s.Name] = true
		}
	}
	return nil
}

func VerifyRoleStatements(ctx context.Context, db *sql.DB, work RoleStatements) ([]string, error) {
	return VerifyRoleStatementsUsing(ctx, sqlVerifier{db}, work)
}

type verificationTarget struct {
	label, role, sql string
	shape            *tabula.StatementShape
}

func verifyNamedStatements(ctx context.Context, verifier Verifier, targets []verificationTarget) ([]string, error) {
	return verifyUsing(ctx, verifier, func(tx VerificationTx) ([]string, error) {
		var findings []string
		for _, t := range targets {
			if err := prepareUsingShape(ctx, tx, t.sql, t.role, t.shape); err != nil {
				detail := fmt.Errorf("%s: %w", t.label, err)
				if verificationFatal(err) {
					return findings, detail
				}
				findings = append(findings, detail.Error())
			}
		}
		slices.Sort(findings)
		return findings, ctx.Err()
	})
}

func VerifyRoleStatementsUsing(ctx context.Context, verifier Verifier, work RoleStatements) ([]string, error) {
	if err := work.validate(); err != nil {
		return nil, err
	}
	var targets []verificationTarget
	for _, role := range slices.Sorted(maps.Keys(work)) {
		for _, s := range work[role] {
			targets = append(targets, verificationTarget{label: role + "/" + s.Name, role: role, sql: s.SQL, shape: s.Shape})
		}
	}
	return verifyNamedStatements(ctx, verifier, targets)
}

func VerifyStatementsUsing(ctx context.Context, verifier Verifier, defs []tabula.Definition, role string) ([]string, error) {
	var targets []verificationTarget
	for _, d := range defs {
		for _, key := range slices.Sorted(maps.Keys(d.Statements)) {
			var shape *tabula.StatementShape
			if s, ok := d.StatementShapes[key]; ok {
				shape = &s
			}
			targets = append(targets, verificationTarget{label: d.Name + " " + key, role: role, sql: d.Statements[key], shape: shape})
		}
	}
	return verifyNamedStatements(ctx, verifier, targets)
}

func verifyUsing(ctx context.Context, verifier Verifier, check func(VerificationTx) ([]string, error)) (findings []string, err error) {
	if verifier == nil {
		return nil, errors.New("sqlcheck: verifier is required")
	}
	tx, err := verifier.BeginVerification(ctx)
	if err != nil {
		return nil, err
	}
	if tx == nil {
		return nil, errors.New("sqlcheck: verifier returned no transaction")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err = errors.Join(err, tx.Rollback(cleanup))
	}()
	return check(tx)
}

type verificationCleanupError struct{ err error }

func (e *verificationCleanupError) Error() string {
	return "sqlcheck: verification cleanup: " + e.err.Error()
}
func (e *verificationCleanupError) Unwrap() error { return e.err }
func verificationFatal(err error) bool {
	_, cleanup := errors.AsType[*verificationCleanupError](err)
	return cleanup || errors.Is(err, ErrDescribeRequired)
}

func prepareUsingShape(ctx context.Context, tx VerificationTx, query, role string, shape *tabula.StatementShape) (err error) {
	if _, ok := pgstmt.DML(query); !ok {
		return errors.New("expected one preparable data statement")
	}
	name := "tabula_check_" + strings.ToLower(rand.Text())
	savepoint := name + "_sp"
	if err := tx.Exec(ctx, "SAVEPOINT "+savepoint); err != nil {
		return err
	}
	prepared := false
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		rollbackErr := tx.Exec(cleanup, "ROLLBACK TO SAVEPOINT "+savepoint)
		var deallocateErr error
		if prepared {
			deallocateErr = tx.Exec(cleanup, "DEALLOCATE "+name)
		}
		releaseErr := tx.Exec(cleanup, "RELEASE SAVEPOINT "+savepoint)
		if failure := errors.Join(rollbackErr, deallocateErr, releaseErr); failure != nil {
			err = errors.Join(err, &verificationCleanupError{failure})
		}
	}()
	if err := auditVerificationRole(ctx, tx, role); err != nil {
		return err
	}
	if err := tx.Exec(ctx, "SET LOCAL plan_cache_mode = force_generic_plan"); err != nil {
		return err
	}
	if err := tx.Exec(ctx, "PREPARE "+name+" AS "+query); err != nil {
		return err
	}
	prepared = true
	var params int
	if err := tx.Scan(ctx, `SELECT cardinality(parameter_types) FROM pg_catalog.pg_prepared_statements WHERE name = $1`, []any{name}, &params); err != nil {
		return err
	}
	if shape != nil {
		if err := checkVerificationShape(ctx, tx, name, query, params, shape); err != nil {
			return err
		}
	}
	explain := "EXPLAIN (VERBOSE, FORMAT JSON) EXECUTE " + name
	if params > 0 {
		explain += "(" + strings.TrimSuffix(strings.Repeat("NULL,", params), ",") + ")"
	}
	var plan string
	if err := tx.Scan(ctx, explain, nil, &plan); err != nil {
		return err
	}
	if shape != nil {
		return checkWritePlan(ctx, tx, shape, json.RawMessage(plan))
	}
	return nil
}

func auditVerificationRole(ctx context.Context, tx VerificationTx, role string) error {
	if role != "" {
		if err := tx.Exec(ctx, "SET LOCAL ROLE "+quoteIdent(role)); err != nil {
			return err
		}
	}
	var effective, setting string
	if err := tx.Scan(ctx, "SELECT current_user, pg_catalog.set_config('standard_conforming_strings','on',true)", nil, &effective, &setting); err != nil {
		return err
	}
	if role != "" && effective != role {
		return fmt.Errorf("requested role %q, PostgreSQL selected %q", role, effective)
	}
	return nil
}

func descriptionNeedsProtocol(query string, s *tabula.StatementShape) bool {
	if s.Effects&tabula.EffectWrite != 0 {
		return true
	}
	for _, routine := range s.Routines {
		if !routine.ReadOnly {
			return true
		}
	}
	guard, err := (tabula.StatementPolicy{Read: []string{"select", "table", "values", "with"}}).Compile(true)
	return err != nil || guard.Check("Scan", query) != nil
}

func lockProjectionQuery(query string) (string, error) {
	return stripTrailingRowLocks(query, true)
}

func stripSQLRowLock(query string) (string, error) {
	return stripTrailingRowLocks(query, false)
}

func stripTrailingRowLocks(query string, strict bool) (string, error) {
	spans, err := pgstmt.ScanFragment(query)
	if err != nil {
		return "", err
	}
	var tokens []pgstmt.Span
	for _, token := range spans {
		if token.Kind != pgstmt.Comment {
			tokens = append(tokens, token)
		}
	}
	invalid := errors.New("expected a registered trailing row-lock clause with a quoted target")
	depth, start, head := 0, -1, ""
	for i, token := range tokens {
		if token.Kind == pgstmt.Symbol {
			if token.Text == "(" {
				depth++
			}
			if token.Text == ")" {
				depth--
			}
			continue
		}
		if token.Kind != pgstmt.Word {
			continue
		}
		if strict && depth == 0 && head == "" {
			switch token.Text {
			case "select", "insert", "update", "delete":
				head = token.Text
			}
		}
		if token.Text != "for" {
			continue
		}
		if _, ok := lockStrengthEnd(tokens, i); !ok {
			continue
		}
		if depth != 0 {
			return "", fmt.Errorf("nested row locks: %w", ErrDescribeRequired)
		}
		start = i
		break
	}
	if strict {
		if start < 0 || head != "select" {
			return "", invalid
		}
	} else if start < 0 {
		return "", errors.New("expected a trailing row-lock clause")
	}
	for i := start; i < len(tokens); {
		end, ok := lockStrengthEnd(tokens, i)
		if !ok {
			if strict {
				return "", invalid
			}
			return "", fmt.Errorf("trailing tokens after row-lock clause: %w", ErrDescribeRequired)
		}
		i = end
		hasOF := wordSpan(tokens, i, "of")
		if strict && !hasOF {
			return "", invalid
		}
		if hasOF {
			i++
			for {
				validTarget := i < len(tokens) && (tokens[i].Kind == pgstmt.Quoted || (!strict && tokens[i].Kind == pgstmt.Word))
				if !validTarget {
					if strict {
						return "", invalid
					}
					return "", errors.New("invalid row-lock OF target")
				}
				i++
				if i >= len(tokens) || tokens[i].Text != "," {
					break
				}
				i++
			}
		}
		if wordSpan(tokens, i, "nowait") {
			i++
		} else if wordSpan(tokens, i, "skip") && wordSpan(tokens, i+1, "locked") {
			i += 2
		}
	}
	return strings.TrimSpace(query[:tokens[start].Start]), nil
}

func lockStrengthEnd(tokens []pgstmt.Span, i int) (int, bool) {
	if !wordSpan(tokens, i, "for") {
		return 0, false
	}
	switch {
	case wordSpan(tokens, i+1, "update"), wordSpan(tokens, i+1, "share"):
		return i + 2, true
	case wordSpan(tokens, i+1, "key") && wordSpan(tokens, i+2, "share"):
		return i + 3, true
	case wordSpan(tokens, i+1, "no") && wordSpan(tokens, i+2, "key") && wordSpan(tokens, i+3, "update"):
		return i + 4, true
	default:
		return 0, false
	}
}

package tabula

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/0xJean/tabula/internal/pgstmt"
	"github.com/0xJean/tabula/internal/planrt"
)

type PatchSpec struct {
	Set            []string
	Where          []string
	WhereParams    []ColumnParam
	IsNull         []string
	IsNotNull      []string
	IncludeDeleted bool
}

type PatchPlan[T, K, Args, S any] struct {
	t             *Table[T, K, S]
	key           string
	sql           string
	shape         *planrt.CompiledShape
	shapeMeta     StatementShape
	privileges    []DefinedPrivilege
	args          *compiledSQLArgs[Args]
	paramOrder    []sqlParamSlot
	paramSecret   []bool
	requiresScope bool
	meta          stmtMeta
}

type BoundPatch[T, K, Args, S any] struct {
	p       *PatchPlan[T, K, Args, S]
	binding sessionBinding[S]
}

func DefinePatch[T, K, Args, S any](t *Table[T, K, S], key string, spec PatchSpec, opts ...StatementOption) *PatchPlan[T, K, Args, S] {
	plan, err := TryDefinePatch[T, K, Args](t, key, spec, opts...)
	if err != nil {
		panic(err)
	}
	return plan
}

func TryDefinePatch[T, K, Args, S any](t *Table[T, K, S], key string, spec PatchSpec, opts ...StatementOption) (*PatchPlan[T, K, Args, S], error) {
	if t == nil || t.reg == nil {
		return nil, errors.New("tabula.DefinePatch: table is required")
	}
	if t.plansOnly {
		return nil, ErrOperationDenied
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf(t.prefix()+".DefinePatch "+t.name+": "+format, args...)
	}
	if t.entry == nil {
		return nil, fail("table is not registered")
	}
	if err := validatePlanKey(key); err != nil {
		return nil, fail("%s", err.Error())
	}
	if t.readOnly {
		return nil, fail("%w: cannot define patch on a ReadOnly table", ErrReadOnly)
	}
	if !t.mode.allows(updateOp) {
		return nil, fail("%w: patch requires update capability", ErrOperationDenied)
	}
	if len(spec.Set) == 0 {
		return nil, fail("Set requires at least one column")
	}
	if len(spec.Where)+len(spec.WhereParams)+len(spec.IsNull)+len(spec.IsNotNull) == 0 {
		return nil, fail("patch requires at least one Where, WhereParams, IsNull, or IsNotNull predicate")
	}

	argsDesc, err := compileSQLArgs[Args](t.reg, fail)
	if err != nil {
		return nil, err
	}
	meta := statementMeta(t.name+"."+key, opts)
	scoped := t.usesScopePredicate()

	usedArgs := make([]bool, len(argsDesc.fields))
	usedParams := make(map[string]bool)
	var paramOrder []sqlParamSlot
	var inputs []ShapeInput

	seenSet := make(map[string]bool, len(spec.Set))
	setCols := make([]string, 0, len(spec.Set))
	setClauses := make([]string, 0, len(spec.Set))
	for _, col := range spec.Set {
		idx, ok := t.byName[col]
		if !ok {
			return nil, fail("Set column %q is not declared", col)
		}
		if seenSet[col] {
			return nil, fail("Set column %q declared twice", col)
		}
		tCol := t.cols[idx]
		if !tCol.updatable() {
			return nil, fail("Set column %q is protected and cannot be updated", col)
		}
		if !t.allowsUpdateColumn(col) {
			return nil, fail("%w: Set column %q is not permitted by UpdateColumns", ErrOperationDenied, col)
		}
		argIdx, hasArg := argsDesc.byName[col]
		if !hasArg {
			return nil, fail("Args is missing field with db tag %q for Set column", col)
		}
		argField := argsDesc.fields[argIdx]
		if !tableArgTypeMatches(tCol, argField) {
			return nil, fail("Args field %s (%s) does not match Set column %q (%s)", argField.goFieldName, argField.goType, col, tCol.goType)
		}
		seenSet[col] = true
		usedArgs[argIdx] = true
		usedParams[col] = true
		sec := meta.secret || tCol.secret || argField.secret
		paramOrder = append(paramOrder, sqlParamSlot{name: col, fieldIdx: argIdx, secret: sec})
		inputs = append(inputs, ShapeInput{Name: col, Secret: sec, AllowedTypes: slices.Clone(argField.allowedTypes)})
		setCols = append(setCols, tCol.name)
		setClauses = append(setClauses, tCol.name+" = $"+strconv.Itoa(len(paramOrder)))
	}

	seenWhere := make(map[string]bool, len(spec.Where)+len(spec.WhereParams))
	selectSeen := make(map[string]bool)
	var selectCols []string
	var preds []string

	for _, col := range spec.Where {
		idx, ok := t.byName[col]
		if !ok {
			return nil, fail("Where column %q is not declared", col)
		}
		if seenWhere[col] {
			return nil, fail("Where column %q declared twice", col)
		}
		if seenSet[col] {
			return nil, fail("column %q appears in both Set and Where; use WhereParams for compare-and-swap predicates", col)
		}
		if scoped && idx == t.scope {
			return nil, fail("Where cannot reference scope column %q (scope is bound from session)", col)
		}
		argIdx, hasArg := argsDesc.byName[col]
		if !hasArg {
			return nil, fail("Args is missing field with db tag %q for Where column", col)
		}
		tCol := t.cols[idx]
		argField := argsDesc.fields[argIdx]
		if !tableArgTypeMatches(tCol, argField) {
			return nil, fail("Args field %s (%s) does not match Where column %q (%s)", argField.goFieldName, argField.goType, col, tCol.goType)
		}
		seenWhere[col] = true
		usedArgs[argIdx] = true
		usedParams[col] = true
		sec := meta.secret || tCol.secret || argField.secret
		paramOrder = append(paramOrder, sqlParamSlot{name: col, fieldIdx: argIdx, secret: sec})
		inputs = append(inputs, ShapeInput{Name: col, Secret: sec, AllowedTypes: slices.Clone(argField.allowedTypes)})
		preds = append(preds, tCol.name+" = $"+strconv.Itoa(len(paramOrder)))
		selectCols = appendUniqueCol(selectCols, selectSeen, tCol.name)
	}

	for _, wp := range spec.WhereParams {
		idx, ok := t.byName[wp.Column]
		if !ok {
			return nil, fail("WhereParams column %q is not declared", wp.Column)
		}
		if !pgstmt.ValidNamedParam(wp.Param) {
			return nil, fail("WhereParams param %q for column %q is invalid", wp.Param, wp.Column)
		}
		if seenWhere[wp.Column] {
			return nil, fail("Where predicate on column %q declared twice", wp.Column)
		}
		if scoped && idx == t.scope {
			return nil, fail("WhereParams cannot reference scope column %q (scope is bound from session)", wp.Column)
		}
		if usedParams[wp.Param] {
			return nil, fail("WhereParams param %q is already bound by another Set or Where clause", wp.Param)
		}
		argIdx, hasArg := argsDesc.byName[wp.Param]
		if !hasArg {
			return nil, fail("Args is missing field with db tag %q for WhereParams column %q", wp.Param, wp.Column)
		}
		tCol := t.cols[idx]
		argField := argsDesc.fields[argIdx]
		if !tableArgTypeMatches(tCol, argField) {
			return nil, fail("Args field %s (%s) does not match WhereParams column %q (%s)", argField.goFieldName, argField.goType, wp.Column, tCol.goType)
		}
		seenWhere[wp.Column] = true
		usedArgs[argIdx] = true
		usedParams[wp.Param] = true
		sec := meta.secret || tCol.secret || argField.secret
		paramOrder = append(paramOrder, sqlParamSlot{name: wp.Param, fieldIdx: argIdx, secret: sec})
		inputs = append(inputs, ShapeInput{Name: wp.Param, Secret: sec, AllowedTypes: slices.Clone(argField.allowedTypes)})
		preds = append(preds, tCol.name+" = $"+strconv.Itoa(len(paramOrder)))
		selectCols = appendUniqueCol(selectCols, selectSeen, tCol.name)
	}

	for i, f := range argsDesc.fields {
		if !usedArgs[i] {
			return nil, fail("Args field %s (db:%q) is not referenced in Set, Where, or WhereParams", f.goFieldName, f.name)
		}
	}

	if scoped {
		scopeTypes, err := t.reg.scopeAllowedTypes()
		if err != nil {
			return nil, fail("scope column %q: %w", t.cols[t.scope].name, err)
		}
		scopeCol := t.cols[t.scope]
		sec := meta.secret || scopeCol.secret
		paramOrder = append(paramOrder, sqlParamSlot{name: scopeCol.name, isScope: true, secret: sec})
		inputs = append(inputs, ShapeInput{Name: scopeCol.name, Scope: true, Secret: sec, AllowedTypes: scopeTypes})
		preds = append(preds, scopeCol.name+" = $"+strconv.Itoa(len(paramOrder)))
		selectCols = appendUniqueCol(selectCols, selectSeen, scopeCol.name)
	}

	nullCols, notNullCols, err := validateNullabilityPredicates(t, spec.IsNull, spec.IsNotNull, seenWhere, fail)
	if err != nil {
		return nil, err
	}
	for _, col := range nullCols {
		preds = append(preds, col+" IS NULL")
		selectCols = appendUniqueCol(selectCols, selectSeen, col)
	}
	for _, col := range notNullCols {
		preds = append(preds, col+" IS NOT NULL")
		selectCols = appendUniqueCol(selectCols, selectSeen, col)
	}
	if t.deleted >= 0 && !spec.IncludeDeleted {
		preds = append(preds, t.del.aliveSQL)
		selectCols = appendUniqueCol(selectCols, selectSeen, t.cols[t.deleted].name)
	}

	updateSQL := "UPDATE " + t.name + " SET " + strings.Join(setClauses, ", ") + " WHERE " + strings.Join(preds, " AND ")

	privileges := []DefinedPrivilege{
		{Table: t.name, Privilege: "UPDATE", Columns: setCols},
		{Table: t.name, Privilege: "SELECT", Columns: selectCols},
	}
	access := []ShapeAccess{
		{Relation: t.name, Command: "UPDATE"},
		{Relation: t.name, Command: "SELECT"},
	}
	schemaUsage, forceRLS := t.shapeMetadata()
	stmtShape := StatementShape{
		Inputs:      inputs,
		Effects:     EffectWrite,
		Privileges:  clonePrivileges(privileges),
		Access:      access,
		ForceRLS:    forceRLS,
		SchemaUsage: schemaUsage,
		StructSQL:   true,
	}

	if err := t.registerTablePlanShape(key, updateSQL, stmtShape); err != nil {
		return nil, fail("%s", err.Error())
	}

	paramSecret := make([]bool, len(paramOrder))
	for i, slot := range paramOrder {
		paramSecret[i] = slot.secret
	}

	compiled := &planrt.CompiledShape{
		ObservationKey: t.name + "." + key,
		TableName:      t.name,
		Action:         key,
		FixedMethod:    uint8(CallExec),
		Authority:      t.reg.statementIssuer,
		Key:            key,
		SQL:            updateSQL,
		Effects:        uint8(EffectWrite),
		WriteEffects: planrt.StatementEffects{
			Bits:   uint8(EffectWrite),
			Writes: []planrt.WriteEffect{{Command: "UPDATE"}},
		},
	}

	return &PatchPlan[T, K, Args, S]{
		t:             t,
		key:           key,
		sql:           updateSQL,
		shape:         compiled,
		shapeMeta:     stmtShape,
		privileges:    privileges,
		args:          argsDesc,
		paramOrder:    paramOrder,
		paramSecret:   paramSecret,
		requiresScope: scoped,
		meta:          meta,
	}, nil
}

func (p *PatchPlan[T, K, Args, S]) Key() string { return p.key }

func (p *PatchPlan[T, K, Args, S]) SQL() string { return p.sql }

func (p *PatchPlan[T, K, Args, S]) Definition() Definition {
	return Definition{
		Name:             p.t.name,
		Columns:          p.t.definedColumns(),
		Statements:       map[string]string{p.key: p.sql},
		Privileges:       clonePrivileges(p.privileges),
		StatementQueries: map[string]string{p.key: p.key},
		StatementShapes:  map[string]StatementShape{p.key: p.shapeMeta.Clone()},
	}
}

func (p *PatchPlan[T, K, Args, S]) Bind(s Session[S]) *BoundPatch[T, K, Args, S] {
	if p == nil || p.t == nil || p.t.reg == nil {
		return &BoundPatch[T, K, Args, S]{binding: sessionBinding[S]{bindErr: ErrStatementAuthority}}
	}
	return &BoundPatch[T, K, Args, S]{p: p, binding: bindTablePlanSession(p.t.reg, s)}
}

func (b *BoundPatch[T, K, Args, S]) WithLogger(logger *slog.Logger) *BoundPatch[T, K, Args, S] {
	clone := *b
	clone.binding.logger = logger
	return &clone
}

func (b *BoundPatch[T, K, Args, S]) prepare(args *Args) (AuthorizedStatement, []any, []bool, error) {
	if b == nil || b.p == nil {
		return AuthorizedStatement{}, nil, nil, ErrStatementAuthority
	}
	if err := checkTablePlanAccess(&b.binding, EffectWrite, b.p.requiresScope); err != nil {
		return AuthorizedStatement{}, nil, nil, err
	}
	values, secret, err := bindTablePlanValues(b.p.t.reg, b.binding.s, b.p.args, b.p.paramOrder, b.p.paramSecret, args)
	if err != nil {
		return AuthorizedStatement{}, nil, nil, err
	}
	if b.binding.driver == nil {
		return AuthorizedStatement{}, values, secret, nil
	}
	call, err := b.binding.authorize(b.p.shape, CallExec, values, secret, b.p.meta, b.p.requiresScope)
	return call, values, secret, err
}

func (b *BoundPatch[T, K, Args, S]) Exec(ctx context.Context, args Args) (int64, error) {
	call, values, secret, err := b.prepare(&args)
	if err != nil {
		return 0, err
	}
	if b.binding.driver != nil {
		return b.binding.runAuth(ctx, b.p.t.name, "patch", b.p.meta, call, func(ctx context.Context) (int64, error) {
			return b.binding.driver.ExecAuthorized(ctx, call)
		})
	}
	return runTablePlanDirect(ctx, &b.binding, b.p.t.name, "patch", b.p.meta, b.p.sql, values, secret, func(ctx context.Context) (int64, error) {
		return b.binding.s.Exec(ctx, b.p.sql, values...)
	})
}

func (b *BoundPatch[T, K, Args, S]) ExecOne(ctx context.Context, args Args) error {
	call, values, secret, err := b.prepare(&args)
	if err != nil {
		return err
	}
	checkCount := func(n int64, raw error) (int64, error) {
		if raw != nil {
			return n, raw
		}
		if n == 0 {
			return 0, ErrNotFound
		}
		if n != 1 {
			return n, b.p.t.reg.rowCountErr()
		}
		return n, nil
	}
	if b.binding.driver != nil {
		_, err = b.binding.runAuth(ctx, b.p.t.name, "patch_one", b.p.meta, call, func(ctx context.Context) (int64, error) {
			return checkCount(b.binding.driver.ExecAuthorized(ctx, call))
		})
		return err
	}
	_, err = runTablePlanDirect(ctx, &b.binding, b.p.t.name, "patch_one", b.p.meta, b.p.sql, values, secret, func(ctx context.Context) (int64, error) {
		return checkCount(b.binding.s.Exec(ctx, b.p.sql, values...))
	})
	return err
}

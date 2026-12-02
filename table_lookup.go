package tabula

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/0xJean/tabula/internal/planrt"
)

type LookupSpec struct {
	Where          []string
	IsNull         []string
	IsNotNull      []string
	Order          string
	Limit          int
	ForUpdate      bool
	IncludeDeleted bool
}

type LookupPlan[T, K, Args, S any] struct {
	t             *Table[T, K, S]
	key           string
	sql           string
	existsSQL     string
	countSQL      string
	shape         *planrt.CompiledShape
	existsShape   *planrt.CompiledShape
	countShape    *planrt.CompiledShape
	shapeMeta     StatementShape
	privileges    []DefinedPrivilege
	args          *compiledSQLArgs[Args]
	paramOrder    []sqlParamSlot
	paramSecret   []bool
	requiresScope bool
	forUpdate     bool
	meta          stmtMeta
}

type BoundLookup[T, K, Args, S any] struct {
	p       *LookupPlan[T, K, Args, S]
	binding sessionBinding[S]
}

func DefineLookup[T, K, Args, S any](t *Table[T, K, S], key string, spec LookupSpec, opts ...StatementOption) *LookupPlan[T, K, Args, S] {
	plan, err := TryDefineLookup[T, K, Args](t, key, spec, opts...)
	if err != nil {
		panic(err)
	}
	return plan
}

func TryDefineLookup[T, K, Args, S any](t *Table[T, K, S], key string, spec LookupSpec, opts ...StatementOption) (*LookupPlan[T, K, Args, S], error) {
	if t == nil || t.reg == nil {
		return nil, errors.New("tabula.DefineLookup: table is required")
	}
	if t.plansOnly {
		return nil, ErrOperationDenied
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf(t.prefix()+".DefineLookup "+t.name+": "+format, args...)
	}
	if t.entry == nil {
		return nil, fail("table is not registered")
	}
	if err := validatePlanKey(key); err != nil {
		return nil, fail("%s", err.Error())
	}
	if !t.mode.allows(selectOp) {
		return nil, fail("%w: lookup requires select capability", ErrOperationDenied)
	}
	if spec.ForUpdate {
		if t.readOnly {
			return nil, fail("%w: ForUpdate cannot be defined on a ReadOnly table", ErrReadOnly)
		}
		if !t.mode.allows(updateOp) {
			return nil, fail("%w: ForUpdate requires update capability", ErrOperationDenied)
		}
	}
	if spec.Limit < 0 {
		return nil, fail("Limit must not be negative (got %d)", spec.Limit)
	}
	order := ""
	if spec.Order != "" {
		if err := validateOrderClause(spec.Order, t.declaredColumnSet()); err != nil {
			return nil, fail("Order %q: %s", spec.Order, err.Error())
		}
		order = " ORDER BY " + strings.TrimSpace(spec.Order)
	}

	argsDesc, err := compileSQLArgs[Args](t.reg, fail)
	if err != nil {
		return nil, err
	}
	meta := statementMeta(t.name+"."+key, opts)
	scoped := t.usesScopePredicate()

	seenWhere := make(map[string]bool, len(spec.Where))
	usedArgs := make([]bool, len(argsDesc.fields))
	var preds []string
	var paramOrder []sqlParamSlot
	var inputs []ShapeInput

	for _, col := range spec.Where {
		idx, ok := t.byName[col]
		if !ok {
			return nil, fail("Where column %q is not declared", col)
		}
		if seenWhere[col] {
			return nil, fail("Where column %q declared twice", col)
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
			return nil, fail("Args field %s (%s) does not match column %q (%s)", argField.goFieldName, argField.goType, col, tCol.goType)
		}
		seenWhere[col] = true
		usedArgs[argIdx] = true
		sec := meta.secret || tCol.secret || argField.secret
		paramOrder = append(paramOrder, sqlParamSlot{name: col, fieldIdx: argIdx, secret: sec})
		inputs = append(inputs, ShapeInput{Name: col, Secret: sec, AllowedTypes: slices.Clone(argField.allowedTypes)})
		preds = append(preds, tCol.name+" = $"+strconv.Itoa(len(paramOrder)))
	}

	for i, f := range argsDesc.fields {
		if !usedArgs[i] {
			return nil, fail("Args field %s (db:%q) is not referenced in Where", f.goFieldName, f.name)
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
	}

	nullCols, notNullCols, err := validateNullabilityPredicates(t, spec.IsNull, spec.IsNotNull, seenWhere, fail)
	if err != nil {
		return nil, err
	}
	for _, col := range nullCols {
		preds = append(preds, col+" IS NULL")
	}
	for _, col := range notNullCols {
		preds = append(preds, col+" IS NOT NULL")
	}
	if t.deleted >= 0 && !spec.IncludeDeleted {
		preds = append(preds, t.del.aliveSQL)
	}

	whereClause := ""
	if len(preds) > 0 {
		whereClause = " WHERE " + strings.Join(preds, " AND ")
	}
	limitClause := ""
	if spec.Limit > 0 {
		limitClause = " LIMIT " + strconv.Itoa(spec.Limit)
	}
	lockClause := ""
	if spec.ForUpdate {
		lockClause = " FOR UPDATE"
	}

	selectSQL := "SELECT " + t.stmt.columns + " FROM " + t.name + whereClause + order + limitClause + lockClause
	existsSQL := "SELECT EXISTS (SELECT 1 FROM " + t.name + whereClause + ")"
	countSQL := "SELECT count(*) FROM " + t.name + whereClause

	result := make([]ShapeField, len(t.cols))
	allColNames := make([]string, len(t.cols))
	for i, c := range t.cols {
		allowed, err := tableColumnResultAllowedTypes(t.reg, c)
		if err != nil {
			return nil, fail("column %q: %w", c.name, err)
		}
		allColNames[i] = c.name
		result[i] = ShapeField{Name: c.name, Nullable: c.nullable, AllowedTypes: allowed}
	}

	effects := EffectRead
	access := []ShapeAccess{{Relation: t.name, Command: "SELECT"}}
	var anyColUpdate []string
	if spec.ForUpdate {
		effects |= EffectRowLock
		access = append(access, ShapeAccess{Relation: t.name, Command: "UPDATE"})
		if t.isSchemaQualified() {
			anyColUpdate = []string{t.name}
		}
	}
	privileges := []DefinedPrivilege{{Table: t.name, Privilege: "SELECT", Columns: allColNames}}
	schemaUsage, forceRLS := t.shapeMetadata()
	stmtShape := StatementShape{
		Inputs:          inputs,
		Result:          result,
		Effects:         effects,
		Privileges:      clonePrivileges(privileges),
		Access:          access,
		ForceRLS:        forceRLS,
		SchemaUsage:     schemaUsage,
		AnyColumnUpdate: anyColUpdate,
		StructSQL:       true,
	}

	if err := t.registerTablePlanShape(key, selectSQL, stmtShape); err != nil {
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
		FixedMethod:    uint8(CallEach),
		Authority:      t.reg.statementIssuer,
		Key:            key,
		SQL:            selectSQL,
		Effects:        uint8(effects),
		HasResult:      true,
		WriteEffects:   planrt.StatementEffects{Bits: uint8(effects)},
	}
	existsCompiled := &planrt.CompiledShape{
		ObservationKey: t.name + "." + key + ".exists",
		TableName:      t.name,
		Action:         "exists",
		FixedMethod:    uint8(CallScan),
		Authority:      t.reg.statementIssuer,
		Key:            key + ".exists",
		SQL:            existsSQL,
		Effects:        uint8(EffectRead),
		HasResult:      true,
		WriteEffects:   planrt.StatementEffects{Bits: uint8(EffectRead)},
	}
	countCompiled := &planrt.CompiledShape{
		ObservationKey: t.name + "." + key + ".count",
		TableName:      t.name,
		Action:         "count",
		FixedMethod:    uint8(CallScan),
		Authority:      t.reg.statementIssuer,
		Key:            key + ".count",
		SQL:            countSQL,
		Effects:        uint8(EffectRead),
		HasResult:      true,
		WriteEffects:   planrt.StatementEffects{Bits: uint8(EffectRead)},
	}

	return &LookupPlan[T, K, Args, S]{
		t:             t,
		key:           key,
		sql:           selectSQL,
		existsSQL:     existsSQL,
		countSQL:      countSQL,
		shape:         compiled,
		existsShape:   existsCompiled,
		countShape:    countCompiled,
		shapeMeta:     stmtShape,
		privileges:    privileges,
		args:          argsDesc,
		paramOrder:    paramOrder,
		paramSecret:   paramSecret,
		requiresScope: scoped,
		forUpdate:     spec.ForUpdate,
		meta:          meta,
	}, nil
}

func (p *LookupPlan[T, K, Args, S]) Key() string { return p.key }

func (p *LookupPlan[T, K, Args, S]) SQL() string { return p.sql }

func (p *LookupPlan[T, K, Args, S]) Definition() Definition {
	return Definition{
		Name:             p.t.name,
		Columns:          p.t.definedColumns(),
		Statements:       map[string]string{p.key: p.sql},
		Privileges:       clonePrivileges(p.privileges),
		StatementQueries: map[string]string{p.key: p.key},
		StatementShapes:  map[string]StatementShape{p.key: p.shapeMeta.Clone()},
	}
}

func (p *LookupPlan[T, K, Args, S]) Bind(s Session[S]) *BoundLookup[T, K, Args, S] {
	if p == nil || p.t == nil || p.t.reg == nil {
		return &BoundLookup[T, K, Args, S]{binding: sessionBinding[S]{bindErr: ErrStatementAuthority}}
	}
	return &BoundLookup[T, K, Args, S]{p: p, binding: bindTablePlanSession(p.t.reg, s)}
}

func (b *BoundLookup[T, K, Args, S]) WithLogger(logger *slog.Logger) *BoundLookup[T, K, Args, S] {
	clone := *b
	clone.binding.logger = logger
	return &clone
}

func (b *BoundLookup[T, K, Args, S]) prepareSelect(args *Args) (AuthorizedStatement, []any, []bool, error) {
	if b == nil || b.p == nil {
		return AuthorizedStatement{}, nil, nil, ErrStatementAuthority
	}
	effects := EffectRead
	if b.p.forUpdate {
		effects |= EffectRowLock
	}
	if err := checkTablePlanAccess(&b.binding, effects, b.p.requiresScope); err != nil {
		return AuthorizedStatement{}, nil, nil, err
	}
	values, secret, err := bindTablePlanValues(b.p.t.reg, b.binding.s, b.p.args, b.p.paramOrder, b.p.paramSecret, args)
	if err != nil {
		return AuthorizedStatement{}, nil, nil, err
	}
	if b.binding.driver == nil {
		return AuthorizedStatement{}, values, secret, nil
	}
	call, err := b.binding.authorize(b.p.shape, CallEach, values, secret, b.p.meta, b.p.requiresScope)
	return call, values, secret, err
}

func (b *BoundLookup[T, K, Args, S]) prepareAggregate(shape *planrt.CompiledShape, args *Args) (AuthorizedStatement, []any, []bool, error) {
	if b == nil || b.p == nil {
		return AuthorizedStatement{}, nil, nil, ErrStatementAuthority
	}
	if err := checkTablePlanAccess(&b.binding, EffectRead, b.p.requiresScope); err != nil {
		return AuthorizedStatement{}, nil, nil, err
	}
	values, secret, err := bindTablePlanValues(b.p.t.reg, b.binding.s, b.p.args, b.p.paramOrder, b.p.paramSecret, args)
	if err != nil {
		return AuthorizedStatement{}, nil, nil, err
	}
	if b.binding.driver == nil {
		return AuthorizedStatement{}, values, secret, nil
	}
	call, err := b.binding.authorize(shape, CallScan, values, secret, b.p.meta, b.p.requiresScope)
	return call, values, secret, err
}

func (b *BoundLookup[T, K, Args, S]) One(ctx context.Context, args Args) (T, error) {
	call, values, secret, err := b.prepareSelect(&args)
	if err != nil {
		var zero T
		return zero, err
	}
	if b.binding.driver != nil {
		row, _, err := execSQLOne(ctx, &b.binding, &b.p.t.descriptor, b.p.t.name, b.p.meta, call, false)
		return row, err
	}
	row, _, err := b.execOneDirect(ctx, "one", values, secret, false)
	return row, err
}

func (b *BoundLookup[T, K, Args, S]) Get(ctx context.Context, args Args) (*T, error) {
	call, values, secret, err := b.prepareSelect(&args)
	if err != nil {
		return nil, err
	}
	if b.binding.driver != nil {
		row, ok, err := execSQLOne(ctx, &b.binding, &b.p.t.descriptor, b.p.t.name, b.p.meta, call, true)
		if err != nil || !ok {
			return nil, err
		}
		return &row, nil
	}
	row, ok, err := b.execOneDirect(ctx, "get", values, secret, true)
	if err != nil || !ok {
		return nil, err
	}
	return &row, nil
}

func (b *BoundLookup[T, K, Args, S]) execOneDirect(ctx context.Context, action string, values []any, secret []bool, allowEmpty bool) (T, bool, error) {
	var row T
	var found bool
	_, err := runTablePlanDirect(ctx, &b.binding, b.p.t.name, action, b.p.meta, b.p.sql, values, secret, func(ctx context.Context) (int64, error) {
		var seen int64
		dst := make([]any, len(b.p.t.cols))
		err := b.binding.s.Each(ctx, b.p.sql, values, func(scan func(...any) error) error {
			seen++
			if seen == 1 {
				return scanRow(&b.p.t.descriptor, scan, dst, &row)
			}
			return ErrMultipleRows
		})
		switch {
		case err != nil:
			return seen, err
		case seen > 1:
			return seen, ErrMultipleRows
		case seen == 0:
			if allowEmpty {
				return 0, nil
			}
			return 0, ErrNotFound
		default:
			found = true
			return 1, nil
		}
	})
	if err != nil || !found {
		var zero T
		return zero, false, err
	}
	return row, true, nil
}

func (b *BoundLookup[T, K, Args, S]) All(ctx context.Context, args Args) ([]T, error) {
	call, values, secret, err := b.prepareSelect(&args)
	if err != nil {
		return nil, err
	}
	if b.binding.driver != nil {
		return execSQLAll(ctx, &b.binding, &b.p.t.descriptor, b.p.t.name, "all", b.p.meta, call)
	}
	var rows []T
	var zero T
	_, err = runTablePlanDirect(ctx, &b.binding, b.p.t.name, "all", b.p.meta, b.p.sql, values, secret, func(ctx context.Context) (int64, error) {
		dst := make([]any, len(b.p.t.cols))
		err := b.binding.s.Each(ctx, b.p.sql, values, func(scan func(...any) error) error {
			rows = append(rows, zero)
			if err := scanRow(&b.p.t.descriptor, scan, dst, &rows[len(rows)-1]); err != nil {
				rows = rows[:len(rows)-1]
				return err
			}
			return nil
		})
		return int64(len(rows)), err
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (b *BoundLookup[T, K, Args, S]) Exists(ctx context.Context, args Args) (bool, error) {
	call, values, secret, err := b.prepareAggregate(b.p.existsShape, &args)
	if err != nil {
		return false, err
	}
	var found bool
	if b.binding.driver != nil {
		_, err = b.binding.runAuth(ctx, b.p.t.name, "exists", b.p.meta, call, func(ctx context.Context) (int64, error) {
			if err := b.binding.driver.ScanAuthorized(ctx, call, &found); err != nil {
				return 0, err
			}
			if found {
				return 1, nil
			}
			return 0, nil
		})
		return found, err
	}
	meta := b.p.meta
	meta.key = b.p.existsShape.ObservationKey
	_, err = runTablePlanDirect(ctx, &b.binding, b.p.t.name, "exists", meta, b.p.existsSQL, values, secret, func(ctx context.Context) (int64, error) {
		if err := b.binding.s.Scan(ctx, b.p.existsSQL, values, &found); err != nil {
			return 0, err
		}
		if found {
			return 1, nil
		}
		return 0, nil
	})
	return found, err
}

func (b *BoundLookup[T, K, Args, S]) Count(ctx context.Context, args Args) (int64, error) {
	call, values, secret, err := b.prepareAggregate(b.p.countShape, &args)
	if err != nil {
		return 0, err
	}
	var total int64
	if b.binding.driver != nil {
		_, err = b.binding.runAuth(ctx, b.p.t.name, "count", b.p.meta, call, func(ctx context.Context) (int64, error) {
			if err := b.binding.driver.ScanAuthorized(ctx, call, &total); err != nil {
				return -1, err
			}
			return -1, nil
		})
		return total, err
	}
	meta := b.p.meta
	meta.key = b.p.countShape.ObservationKey
	_, err = runTablePlanDirect(ctx, &b.binding, b.p.t.name, "count", meta, b.p.countSQL, values, secret, func(ctx context.Context) (int64, error) {
		if err := b.binding.s.Scan(ctx, b.p.countSQL, values, &total); err != nil {
			return -1, err
		}
		return -1, nil
	})
	return total, err
}

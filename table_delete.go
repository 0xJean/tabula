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

type DeleteSpec struct {
	Where     []string
	IsNull    []string
	IsNotNull []string
}

type DeletePlan[T, K, Args, S any] struct {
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

type BoundDelete[T, K, Args, S any] struct {
	p       *DeletePlan[T, K, Args, S]
	binding sessionBinding[S]
}

func DefineDeleteBy[T, K, Args, S any](t *Table[T, K, S], key string, spec DeleteSpec, opts ...StatementOption) *DeletePlan[T, K, Args, S] {
	plan, err := TryDefineDeleteBy[T, K, Args](t, key, spec, opts...)
	if err != nil {
		panic(err)
	}
	return plan
}

func TryDefineDeleteBy[T, K, Args, S any](t *Table[T, K, S], key string, spec DeleteSpec, opts ...StatementOption) (*DeletePlan[T, K, Args, S], error) {
	if t == nil || t.reg == nil {
		return nil, errors.New("tabula.DefineDeleteBy: table is required")
	}
	if t.plansOnly {
		return nil, ErrOperationDenied
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf(t.prefix()+".DefineDeleteBy "+t.name+": "+format, args...)
	}
	if t.entry == nil {
		return nil, fail("table is not registered")
	}
	if err := validatePlanKey(key); err != nil {
		return nil, fail("%s", err.Error())
	}
	if t.reg.deny&DenyDelete != 0 {
		return nil, fmt.Errorf("%w: %s.DefineDeleteBy %s: delete is denied by registry policy", ErrCapabilityDenied, t.prefix(), t.name)
	}
	if t.readOnly {
		return nil, fail("%w: cannot define delete on a ReadOnly table", ErrReadOnly)
	}
	if !t.mode.allows(deleteOp) {
		return nil, fail("%w: delete is denied by table write mode", ErrOperationDenied)
	}
	if !t.allowDelete {
		return nil, fail("%w: table does not enable AllowDelete", ErrOperationDenied)
	}
	if len(spec.Where)+len(spec.IsNull)+len(spec.IsNotNull) == 0 {
		return nil, fail("delete requires at least one Where, IsNull, or IsNotNull predicate")
	}

	argsDesc, err := compileSQLArgs[Args](t.reg, fail)
	if err != nil {
		return nil, err
	}
	meta := statementMeta(t.name+"."+key, opts)
	scoped := t.usesScopePredicate()

	usedArgs := make([]bool, len(argsDesc.fields))
	seenWhere := make(map[string]bool, len(spec.Where))
	selectSeen := make(map[string]bool)
	var selectCols []string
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
			return nil, fail("Args field %s (%s) does not match Where column %q (%s)", argField.goFieldName, argField.goType, col, tCol.goType)
		}
		seenWhere[col] = true
		usedArgs[argIdx] = true
		sec := meta.secret || tCol.secret || argField.secret
		paramOrder = append(paramOrder, sqlParamSlot{name: col, fieldIdx: argIdx, secret: sec})
		inputs = append(inputs, ShapeInput{Name: col, Secret: sec, AllowedTypes: slices.Clone(argField.allowedTypes)})
		preds = append(preds, tCol.name+" = $"+strconv.Itoa(len(paramOrder)))
		selectCols = appendUniqueCol(selectCols, selectSeen, tCol.name)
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

	deleteSQL := "DELETE FROM " + t.name + " WHERE " + strings.Join(preds, " AND ")

	privileges := []DefinedPrivilege{
		{Table: t.name, Privilege: "DELETE"},
		{Table: t.name, Privilege: "SELECT", Columns: selectCols},
	}
	access := []ShapeAccess{
		{Relation: t.name, Command: "DELETE"},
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

	if err := t.registerTablePlanShape(key, deleteSQL, stmtShape); err != nil {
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
		SQL:            deleteSQL,
		Effects:        uint8(EffectWrite),
		WriteEffects: planrt.StatementEffects{
			Bits:   uint8(EffectWrite),
			Writes: []planrt.WriteEffect{{Command: "DELETE"}},
		},
	}

	return &DeletePlan[T, K, Args, S]{
		t:             t,
		key:           key,
		sql:           deleteSQL,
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

func (p *DeletePlan[T, K, Args, S]) Key() string { return p.key }

func (p *DeletePlan[T, K, Args, S]) SQL() string { return p.sql }

func (p *DeletePlan[T, K, Args, S]) Definition() Definition {
	return Definition{
		Name:             p.t.name,
		Columns:          p.t.definedColumns(),
		Statements:       map[string]string{p.key: p.sql},
		Privileges:       clonePrivileges(p.privileges),
		StatementQueries: map[string]string{p.key: p.key},
		StatementShapes:  map[string]StatementShape{p.key: p.shapeMeta.Clone()},
	}
}

func (p *DeletePlan[T, K, Args, S]) Bind(s Session[S]) *BoundDelete[T, K, Args, S] {
	if p == nil || p.t == nil || p.t.reg == nil {
		return &BoundDelete[T, K, Args, S]{binding: sessionBinding[S]{bindErr: ErrStatementAuthority}}
	}
	return &BoundDelete[T, K, Args, S]{p: p, binding: bindTablePlanSession(p.t.reg, s)}
}

func (b *BoundDelete[T, K, Args, S]) WithLogger(logger *slog.Logger) *BoundDelete[T, K, Args, S] {
	clone := *b
	clone.binding.logger = logger
	return &clone
}

func (b *BoundDelete[T, K, Args, S]) Exec(ctx context.Context, args Args) (int64, error) {
	if b == nil || b.p == nil {
		return 0, ErrStatementAuthority
	}
	if err := checkTablePlanAccess(&b.binding, EffectWrite, b.p.requiresScope); err != nil {
		return 0, err
	}
	values, secret, err := bindTablePlanValues(b.p.t.reg, b.binding.s, b.p.args, b.p.paramOrder, b.p.paramSecret, &args)
	if err != nil {
		return 0, err
	}
	if b.binding.driver != nil {
		call, err := b.binding.authorize(b.p.shape, CallExec, values, secret, b.p.meta, b.p.requiresScope)
		if err != nil {
			return 0, err
		}
		return b.binding.runAuth(ctx, b.p.t.name, "delete_by", b.p.meta, call, func(ctx context.Context) (int64, error) {
			return b.binding.driver.ExecAuthorized(ctx, call)
		})
	}
	return runTablePlanDirect(ctx, &b.binding, b.p.t.name, "delete_by", b.p.meta, b.p.sql, values, secret, func(ctx context.Context) (int64, error) {
		return b.binding.s.Exec(ctx, b.p.sql, values...)
	})
}

package tabula

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"

	"github.com/0xJean/tabula/internal/planrt"
)

type InsertSpec struct {
	Returning []string
}

type InsertPlan[T, K, S any] struct {
	t          *Table[T, K, S]
	key        string
	sql        string
	retIdx     []int
	shape      *planrt.CompiledShape
	shapeMeta  StatementShape
	privileges []DefinedPrivilege
	meta       stmtMeta
}

type BoundInsert[T, K, S any] struct {
	p       *InsertPlan[T, K, S]
	binding sessionBinding[S]
}

func DefineInsert[T, K, S any](t *Table[T, K, S], key string, spec InsertSpec, opts ...StatementOption) *InsertPlan[T, K, S] {
	plan, err := TryDefineInsert(t, key, spec, opts...)
	if err != nil {
		panic(err)
	}
	return plan
}

func TryDefineInsert[T, K, S any](t *Table[T, K, S], key string, spec InsertSpec, opts ...StatementOption) (*InsertPlan[T, K, S], error) {
	if t == nil || t.reg == nil {
		return nil, errors.New("tabula.DefineInsert: table is required")
	}
	if t.plansOnly {
		return nil, ErrOperationDenied
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf(t.prefix()+".DefineInsert "+t.name+": "+format, args...)
	}
	if t.entry == nil {
		return nil, fail("table is not registered")
	}
	if err := validatePlanKey(key); err != nil {
		return nil, fail("%s", err.Error())
	}
	if t.readOnly {
		return nil, fail("%w: cannot define insert on a ReadOnly table", ErrReadOnly)
	}
	if !t.mode.allows(insertOp) {
		return nil, fail("%w: insert requires insert capability", ErrOperationDenied)
	}
	if len(spec.Returning) > 0 && !t.mode.allows(insertReturningOp) {
		return nil, fail("%w: Returning is not permitted by table write mode", ErrOperationDenied)
	}

	var retIdx []int
	if len(spec.Returning) > 0 {
		retIdx = make([]int, len(spec.Returning))
		seenRet := make(map[string]bool, len(spec.Returning))
		for i, col := range spec.Returning {
			idx, ok := t.byName[col]
			if !ok {
				return nil, fail("Returning column %q is not declared", col)
			}
			if seenRet[col] {
				return nil, fail("Returning column %q declared twice", col)
			}
			seenRet[col] = true
			retIdx[i] = idx
		}
	}

	insertSQL := t.stmt.values
	if len(retIdx) > 0 {
		insertSQL += " RETURNING " + t.columnList(retIdx)
	}

	meta := statementMeta(t.name+"."+key, opts)

	insertCols := t.InsertColumns()
	if t.mode == WriteInsertOnly && len(insertCols) == 0 {
		insertCols = []string{t.cols[t.keys[0]].name}
	}
	privileges := []DefinedPrivilege{{Table: t.name, Privilege: "INSERT", Columns: insertCols}}
	if t.serial && t.mode.allows(insertOp) {
		privileges = append(privileges, DefinedPrivilege{Table: t.name, Privilege: "USAGE", Sequence: t.cols[t.keys[0]].name})
	}
	if len(spec.Returning) > 0 {
		privileges = append(privileges, DefinedPrivilege{Table: t.name, Privilege: "SELECT", Columns: slices.Clone(spec.Returning)})
	}

	inputs := make([]ShapeInput, 0, len(t.stmt.insertColumns))
	for _, colIdx := range t.stmt.insertColumns {
		c := t.cols[colIdx]
		var allowed []string
		var err error
		if colIdx == t.scope {
			allowed, err = t.reg.scopeAllowedTypes()
		} else {
			allowed, err = t.reg.allowedTypes(c.goType, c.isJSON, c.isArray, sqlTypeInput)
		}
		if err != nil {
			return nil, fail("insert column %q: %w", c.name, err)
		}
		inputs = append(inputs, ShapeInput{
			Name:         c.name,
			Scope:        colIdx == t.scope,
			Secret:       meta.secret || c.secret,
			AllowedTypes: allowed,
		})
	}

	var result []ShapeField
	if len(retIdx) > 0 {
		result = make([]ShapeField, len(retIdx))
		for i, colIdx := range retIdx {
			c := t.cols[colIdx]
			allowed, err := tableColumnResultAllowedTypes(t.reg, c)
			if err != nil {
				return nil, fail("Returning column %q: %w", c.name, err)
			}
			result[i] = ShapeField{Name: c.name, Nullable: c.nullable, AllowedTypes: allowed}
		}
	}

	access := []ShapeAccess{{Relation: t.name, Command: "INSERT"}}
	if len(retIdx) > 0 {
		access = append(access, ShapeAccess{Relation: t.name, Command: "SELECT"})
	}
	schemaUsage, forceRLS := t.shapeMetadata()
	stmtShape := StatementShape{
		Inputs:      inputs,
		Result:      result,
		Effects:     EffectWrite,
		Privileges:  clonePrivileges(privileges),
		Access:      access,
		ForceRLS:    forceRLS,
		SchemaUsage: schemaUsage,
		StructSQL:   true,
	}

	if err := t.registerTablePlanShape(key, insertSQL, stmtShape); err != nil {
		return nil, fail("%s", err.Error())
	}

	method := CallExec
	if len(retIdx) > 0 {
		method = CallReturning
	}
	compiled := &planrt.CompiledShape{
		ObservationKey: t.name + "." + key,
		TableName:      t.name,
		Action:         key,
		FixedMethod:    uint8(method),
		Authority:      t.reg.statementIssuer,
		Key:            key,
		SQL:            insertSQL,
		Effects:        uint8(EffectWrite),
		WriteEffects: planrt.StatementEffects{
			Bits:   uint8(EffectWrite),
			Writes: []planrt.WriteEffect{{Command: "INSERT", Returning: len(retIdx) > 0}},
		},
	}

	return &InsertPlan[T, K, S]{
		t:          t,
		key:        key,
		sql:        insertSQL,
		retIdx:     retIdx,
		shape:      compiled,
		shapeMeta:  stmtShape,
		privileges: privileges,
		meta:       meta,
	}, nil
}

func (p *InsertPlan[T, K, S]) Key() string { return p.key }

func (p *InsertPlan[T, K, S]) SQL() string { return p.sql }

func (p *InsertPlan[T, K, S]) Definition() Definition {
	if p == nil || p.t == nil {
		return Definition{}
	}
	return Definition{
		Name:             p.t.name,
		Columns:          p.t.definedColumns(),
		Statements:       map[string]string{p.key: p.sql},
		Privileges:       clonePrivileges(p.privileges),
		StatementQueries: map[string]string{p.key: p.key},
		StatementShapes:  map[string]StatementShape{p.key: p.shapeMeta.Clone()},
	}
}

func (p *InsertPlan[T, K, S]) Bind(s Session[S]) *BoundInsert[T, K, S] {
	if p == nil || p.t == nil || p.t.reg == nil {
		return &BoundInsert[T, K, S]{binding: sessionBinding[S]{bindErr: ErrStatementAuthority}}
	}
	return &BoundInsert[T, K, S]{p: p, binding: bindTablePlanSession(p.t.reg, s)}
}

func (b *BoundInsert[T, K, S]) WithLogger(logger *slog.Logger) *BoundInsert[T, K, S] {
	clone := *b
	clone.binding.logger = logger
	return &clone
}

func (b *BoundInsert[T, K, S]) checkRowScope(row *T) error {
	if b.p.t.scope < 0 || b.binding.s.Unscoped() {
		return nil
	}
	want := b.p.t.reg.scopeValue(b.binding.s.Scope())
	got := b.p.t.reg.scopeValue(*b.p.t.cols[b.p.t.scope].field(row).(*S))
	if !reflect.DeepEqual(want, got) {
		return ErrScopeMismatch
	}
	return nil
}

func (b *BoundInsert[T, K, S]) rowArgs(row T) []any {
	out := make([]any, len(b.p.t.stmt.insertColumns))
	for i, colIdx := range b.p.t.stmt.insertColumns {
		out[i] = b.p.t.cols[colIdx].writeArg(&row)
	}
	return out
}

func (b *BoundInsert[T, K, S]) returningTargets(row *T) []any {
	out := make([]any, len(b.p.retIdx))
	for i, colIdx := range b.p.retIdx {
		out[i] = b.p.t.cols[colIdx].target(row)
	}
	return out
}

func (b *BoundInsert[T, K, S]) execRow(ctx context.Context, row *T) error {
	args := b.rowArgs(*row)
	secret := b.p.t.insertSecretMask()
	if len(b.p.retIdx) > 0 {
		dest := b.returningTargets(row)
		if b.binding.driver != nil {
			call, err := b.binding.authorize(b.p.shape, CallReturning, args, secret, b.p.meta, false)
			if err != nil {
				return err
			}
			_, err = b.binding.runAuth(ctx, b.p.t.name, "insert_plan", b.p.meta, call, func(ctx context.Context) (int64, error) {
				if err := b.binding.driver.ScanAuthorized(ctx, call, dest...); err != nil {
					return 0, err
				}
				return 1, nil
			})
			return err
		}
		_, err := runTablePlanDirect(ctx, &b.binding, b.p.t.name, "insert_plan", b.p.meta, b.p.sql, args, secret, func(ctx context.Context) (int64, error) {
			if err := b.binding.s.Returning(ctx, b.p.sql, args, dest...); err != nil {
				return 0, err
			}
			return 1, nil
		})
		return err
	}

	checkOne := func(n int64, raw error) (int64, error) {
		if raw != nil {
			return n, raw
		}
		if n != 1 {
			return n, b.p.t.reg.rowCountErr()
		}
		return n, nil
	}
	if b.binding.driver != nil {
		call, err := b.binding.authorize(b.p.shape, CallExec, args, secret, b.p.meta, false)
		if err != nil {
			return err
		}
		_, err = b.binding.runAuth(ctx, b.p.t.name, "insert_plan", b.p.meta, call, func(ctx context.Context) (int64, error) {
			return checkOne(b.binding.driver.ExecAuthorized(ctx, call))
		})
		return err
	}
	_, err := runTablePlanDirect(ctx, &b.binding, b.p.t.name, "insert_plan", b.p.meta, b.p.sql, args, secret, func(ctx context.Context) (int64, error) {
		return checkOne(b.binding.s.Exec(ctx, b.p.sql, args...))
	})
	return err
}

func (b *BoundInsert[T, K, S]) Exec(ctx context.Context, row *T) error {
	if b == nil || b.p == nil {
		return ErrStatementAuthority
	}
	if err := checkTablePlanAccess(&b.binding, EffectWrite, false); err != nil {
		return err
	}
	if row == nil {
		return errors.New(b.p.t.prefix() + ".Insert " + b.p.t.name + ": row is required")
	}
	if err := b.checkRowScope(row); err != nil {
		return err
	}
	return b.execRow(ctx, row)
}

func (b *BoundInsert[T, K, S]) ExecMany(ctx context.Context, rows []T) (int64, error) {
	if b == nil || b.p == nil {
		return 0, ErrStatementAuthority
	}
	if err := checkTablePlanAccess(&b.binding, EffectWrite, false); err != nil {
		return 0, err
	}
	for i := range rows {
		if err := b.checkRowScope(&rows[i]); err != nil {
			return 0, err
		}
	}
	var total int64
	for i := range rows {
		if err := b.execRow(ctx, &rows[i]); err != nil {
			return total, err
		}
		total++
	}
	return total, nil
}

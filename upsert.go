package tabula

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/0xJean/tabula/internal/planrt"
)

type UpsertSpec struct {
	Conflict          []string
	ConflictIsNull    []string
	ConflictIsNotNull []string
	Update            []string
	Where             string
	Returning         []string
}

type UpsertPlan[T, K, S any] struct {
	t          *Table[T, K, S]
	key        string
	sql        string
	conflict   string
	retIdx     []int
	meta       stmtMeta
	privileges []DefinedPrivilege
	shape      StatementShape
	hasShape   bool
}

func (u *UpsertPlan[T, K, S]) SQL() string { return u.sql }

func (u *UpsertPlan[T, K, S]) Key() string { return u.key }

func (u *UpsertPlan[T, K, S]) Definition() Definition {
	if u == nil || u.t == nil {
		return Definition{}
	}
	def := Definition{
		Name:       u.t.name,
		Columns:    u.t.definedColumns(),
		Statements: map[string]string{u.key: u.sql},
		Privileges: clonePrivileges(u.privileges),
	}
	if u.hasShape {
		def.StatementQueries = map[string]string{u.key: u.key}
		def.StatementShapes = map[string]StatementShape{u.key: u.shape.Clone()}
	}
	return def
}

func (t *Table[T, K, S]) DefineUpsert(key string, spec UpsertSpec, opts ...StatementOption) *UpsertPlan[T, K, S] {
	plan, err := t.TryDefineUpsert(key, spec, opts...)
	if err != nil {
		panic(err)
	}
	if plan.hasShape {
		if err := t.registerTablePlanShape(key, plan.sql, plan.shape); err != nil {
			panic(err)
		}
	} else {
		t.registerStatement(key, plan.sql, "")
	}
	if t.omitDefaultStatements {
		t.appendPrivileges(plan.privileges)
	}
	if t.reg.SQLAuthority().DeniesLegacySQL() {
		method := CallExec
		if len(plan.retIdx) > 0 {
			method = CallReturning
		}
		plan.meta.fixed = t.fixedShape(key, plan.sql, method, EffectWrite)
	}
	return plan
}

func (t *Table[T, K, S]) appendPrivileges(privs []DefinedPrivilege) {
	if len(privs) == 0 || t.entry == nil {
		return
	}
	t.reg.mu.Lock()
	defer t.reg.mu.Unlock()
	t.entry.def.Privileges = append(t.entry.def.Privileges, clonePrivileges(privs)...)
}

func (t *Table[T, K, S]) TryDefineUpsert(key string, spec UpsertSpec, opts ...StatementOption) (*UpsertPlan[T, K, S], error) {
	if t.plansOnly {
		return nil, ErrOperationDenied
	}
	if t.reg == nil {
		return nil, errors.New("tabula.Upsert " + t.name + ": table is not defined")
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf(t.prefix()+".Upsert "+t.name+": "+format, args...)
	}
	if spec.Where != "" && t.reg.SQLAuthority().DeniesLegacySQL() {
		return nil, ErrLegacySQL
	}
	if t.readOnly {
		return nil, fail("cannot define upsert on a ReadOnly table")
	}
	if !t.mode.allows(insertOp) {
		return nil, fail("%w: upsert requires inserts", ErrOperationDenied)
	}
	if t.mode == WriteInsertOnly && (len(spec.Conflict) != 0 || len(spec.ConflictIsNull) != 0 || len(spec.ConflictIsNotNull) != 0 || len(spec.Update) != 0 || len(spec.Returning) != 0 || strings.TrimSpace(spec.Where) != "") {
		return nil, fail("%w: WriteInsertOnly permits only targetless ON CONFLICT DO NOTHING without RETURNING", ErrOperationDenied)
	}
	if t.reg.deny&DenyUpsert != 0 {
		return nil, fmt.Errorf("%w: %s.Upsert %s: upsert is denied by registry policy", ErrCapabilityDenied, t.prefix(), t.name)
	}
	if key == "" {
		return nil, fail("statement key is required")
	}
	if len(spec.Conflict) == 0 && t.mode != WriteInsertOnly {
		return nil, fail("conflict columns are required")
	}
	if (len(spec.ConflictIsNull) > 0 || len(spec.ConflictIsNotNull) > 0) && len(spec.Conflict) == 0 {
		return nil, fail("ConflictIsNull and ConflictIsNotNull require Conflict columns")
	}
	seenConflict := make(map[string]bool, len(spec.Conflict))
	for _, col := range spec.Conflict {
		if _, ok := t.byName[col]; !ok {
			return nil, fail("conflict column %s is not declared", col)
		}
		if seenConflict[col] {
			return nil, fail("conflict column %s declared twice", col)
		}
		seenConflict[col] = true
	}
	seenConflictNull := make(map[string]bool, len(spec.ConflictIsNull))
	conflictPreds := make([]string, 0, len(spec.ConflictIsNull)+len(spec.ConflictIsNotNull))
	for _, col := range spec.ConflictIsNull {
		idx, ok := t.byName[col]
		if !ok {
			return nil, fail("ConflictIsNull column %s is not declared", col)
		}
		if seenConflictNull[col] {
			return nil, fail("ConflictIsNull column %s declared twice", col)
		}
		if t.usesScopePredicate() && idx == t.scope {
			return nil, fail("ConflictIsNull cannot reference scope column %s", col)
		}
		seenConflictNull[col] = true
		conflictPreds = append(conflictPreds, col+" IS NULL")
	}
	seenConflictNotNull := make(map[string]bool, len(spec.ConflictIsNotNull))
	for _, col := range spec.ConflictIsNotNull {
		idx, ok := t.byName[col]
		if !ok {
			return nil, fail("ConflictIsNotNull column %s is not declared", col)
		}
		if seenConflictNotNull[col] {
			return nil, fail("ConflictIsNotNull column %s declared twice", col)
		}
		if seenConflictNull[col] {
			return nil, fail("column %s cannot appear in both ConflictIsNull and ConflictIsNotNull", col)
		}
		if t.usesScopePredicate() && idx == t.scope {
			return nil, fail("ConflictIsNotNull cannot reference scope column %s", col)
		}
		seenConflictNotNull[col] = true
		conflictPreds = append(conflictPreds, col+" IS NOT NULL")
	}

	var b strings.Builder

	b.WriteString(" ON CONFLICT")
	if len(spec.Conflict) != 0 {
		b.WriteString(" (")
		b.WriteString(strings.Join(spec.Conflict, ", "))
		b.WriteByte(')')
		if len(conflictPreds) > 0 {
			b.WriteString(" WHERE ")
			b.WriteString(strings.Join(conflictPreds, " AND "))
		}
	}
	b.WriteByte(' ')

	if len(spec.Update) == 0 {
		if strings.TrimSpace(spec.Where) != "" {
			return nil, fail("Where requires at least one Update column")
		}
		b.WriteString("DO NOTHING")
	} else {
		seenUpdate := make(map[string]bool, len(spec.Update))
		sets := make([]string, 0, len(spec.Update))
		for _, col := range spec.Update {
			idx, ok := t.byName[col]
			if !ok {
				return nil, fail("update column %s is not declared", col)
			}
			if seenUpdate[col] {
				return nil, fail("update column %s declared twice", col)
			}
			c := t.cols[idx]
			if c.role == planrt.RoleKey || c.role == planrt.RoleScope {
				return nil, fail("column %s (%s) cannot be updated on conflict", col, c.role)
			}
			if c.once {
				return nil, fail("insert-only column %s cannot be updated on conflict", col)
			}
			seenUpdate[col] = true
			sets = append(sets, col+" = EXCLUDED."+col)
		}
		b.WriteString("DO UPDATE SET ")
		b.WriteString(strings.Join(sets, ", "))
		where := strings.TrimSpace(spec.Where)
		if t.scope >= 0 && !seenConflict[t.cols[t.scope].name] {
			col := t.cols[t.scope].name
			scopeGuard := t.name + "." + col + " = EXCLUDED." + col
			if where != "" {
				where = "(" + where + ") AND " + scopeGuard
			} else {
				where = scopeGuard
			}
		}
		if where != "" {
			b.WriteString(" WHERE ")
			b.WriteString(where)
		}
	}

	conflict := b.String()
	var retIdx []int
	if len(spec.Returning) > 0 {
		retIdx = make([]int, len(spec.Returning))
		for i, col := range spec.Returning {
			idx, ok := t.byName[col]
			if !ok {
				return nil, fail("returning column %s is not declared", col)
			}
			retIdx[i] = idx
		}
		b.WriteString(" RETURNING ")
		b.WriteString(t.columnList(retIdx))
	}

	insertCols := t.InsertColumns()
	if t.mode == WriteInsertOnly && len(insertCols) == 0 {
		insertCols = []string{t.cols[t.keys[0]].name}
	}
	privileges := []DefinedPrivilege{{Table: t.name, Privilege: "INSERT", Columns: insertCols}}
	if t.serial && t.mode.allows(insertOp) {
		privileges = append(privileges, DefinedPrivilege{Table: t.name, Privilege: "USAGE", Sequence: t.cols[t.keys[0]].name})
	}
	selectSeen := make(map[string]bool)
	var selectCols []string
	for _, col := range spec.Conflict {
		selectCols = appendUniqueCol(selectCols, selectSeen, col)
	}
	for _, col := range spec.ConflictIsNull {
		selectCols = appendUniqueCol(selectCols, selectSeen, col)
	}
	for _, col := range spec.ConflictIsNotNull {
		selectCols = appendUniqueCol(selectCols, selectSeen, col)
	}
	for _, col := range spec.Update {
		selectCols = appendUniqueCol(selectCols, selectSeen, col)
	}
	if len(spec.Update) > 0 && t.scope >= 0 && !seenConflict[t.cols[t.scope].name] {
		selectCols = appendUniqueCol(selectCols, selectSeen, t.cols[t.scope].name)
	}
	for _, col := range spec.Returning {
		selectCols = appendUniqueCol(selectCols, selectSeen, col)
	}
	if len(selectCols) > 0 {
		privileges = append(privileges, DefinedPrivilege{Table: t.name, Privilege: "SELECT", Columns: selectCols})
	}
	if len(spec.Update) > 0 {
		privileges = append(privileges, DefinedPrivilege{Table: t.name, Privilege: "UPDATE", Columns: slices.Clone(spec.Update)})
	}

	meta := statementMeta(t.name+"."+key, opts)
	shape, hasShape := t.buildUpsertShape(spec, retIdx, privileges, selectCols, meta)

	return &UpsertPlan[T, K, S]{
		t:          t,
		key:        key,
		sql:        t.stmt.values + b.String(),
		conflict:   conflict,
		retIdx:     retIdx,
		meta:       meta,
		privileges: privileges,
		shape:      shape,
		hasShape:   hasShape,
	}, nil
}

func (t *Table[T, K, S]) buildUpsertShape(
	spec UpsertSpec,
	retIdx []int,
	privileges []DefinedPrivilege,
	selectCols []string,
	meta stmtMeta,
) (StatementShape, bool) {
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
			return StatementShape{}, false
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
				return StatementShape{}, false
			}
			result[i] = ShapeField{Name: c.name, Nullable: c.nullable, AllowedTypes: allowed}
		}
	}
	access := []ShapeAccess{{Relation: t.name, Command: "INSERT"}}
	if len(spec.Update) > 0 {
		access = append(access, ShapeAccess{Relation: t.name, Command: "UPDATE"})
	}
	if len(selectCols) > 0 {
		access = append(access, ShapeAccess{Relation: t.name, Command: "SELECT"})
	}
	schemaUsage, forceRLS := t.shapeMetadata()
	return StatementShape{
		Inputs:      inputs,
		Result:      result,
		Effects:     EffectWrite,
		Privileges:  clonePrivileges(privileges),
		Access:      access,
		ForceRLS:    forceRLS,
		SchemaUsage: schemaUsage,
		StructSQL:   true,
	}, true
}

func (r *Rows[T, K, S]) Upsert(ctx context.Context, plan *UpsertPlan[T, K, S], row *T) (bool, error) {
	if err := r.CheckWrite(row); err != nil {
		return false, err
	}
	if err := r.checkPlan(plan); err != nil {
		return false, err
	}
	args, secret := r.Args(*row), r.t.insertSecretMask()
	if len(plan.retIdx) > 0 {
		return r.returning(ctx, "upsert", plan.meta, plan.sql, args, secret, nil, r.targets(row, plan.retIdx)...)
	}
	n, err := r.execWrite(ctx, "upsert", plan.meta, plan.sql, args, secret, 0, 1, r.t.reg.rowCountErr())
	return n == 1 && err == nil, err
}

func (r *Rows[T, K, S]) UpsertMany(ctx context.Context, plan *UpsertPlan[T, K, S], rows []T) (int64, error) {
	if err := r.checkWriteAccess(insertOp); err != nil {
		return 0, err
	}
	if err := r.checkPlan(plan); err != nil {
		return 0, err
	}
	return r.writeMany(ctx, "upsert_many", plan.meta, plan.conflict, rows)
}

func (r *Rows[T, K, S]) checkPlan(plan *UpsertPlan[T, K, S]) error {
	if plan == nil || plan.t != r.t {
		if r.t.mode == WriteInsertOnly {
			return ErrOperationDenied
		}
		panic(r.t.prefix() + ".Upsert " + r.t.name + ": upsert plan does not belong to this table")
	}
	return nil
}

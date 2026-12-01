package plan

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/0xJean/tabula"
)

// --- Row Locks ---

// RowLockStrength selects the PostgreSQL locking clause on a physical relation.
type RowLockStrength uint8

const (
	ForUpdate RowLockStrength = iota + 1
	ForNoKeyUpdate
	ForShare
	ForKeyShare
)

// LockWait selects how an operation handles contention.
type LockWait uint8

const (
	// Wait blocks until PostgreSQL grants the lock or the operation ends.
	Wait LockWait = iota + 1
	// SkipLocked excludes conflicting rows from a locking read.
	SkipLocked
	// NoWait raises PostgreSQL lock_not_available on a conflicting row.
	NoWait
	// Try returns false immediately on an advisory lock conflict.
	Try
)

// RowLock identifies a locking strength, a specific occurrence and a wait mode.
type RowLock struct {
	strength RowLockStrength
	target   *occurrence
	wait     LockWait
	declared bool
}

// ForRows declares a lock on target. Wait, SkipLocked and NoWait are valid.
func ForRows[T any](strength RowLockStrength, target Rel[T], wait LockWait) RowLock {
	return RowLock{strength: strength, target: target.source, wait: wait, declared: true}
}

func (l RowLock) clause(c *typedCompiler, meta *tabula.StatementShape) (string, error) {
	if _, ok := c.sources[l.target]; !ok {
		return "", errors.New("tabula: row lock target is outside this query")
	}
	if err := l.target.checkCommand("UPDATE"); err != nil {
		return "", err
	}
	alias := l.target.alias
	if c.block != nil {
		if err := c.block.resolvePhysical(l.target, 0); err != nil {
			return "", err
		}
		if c.block.physicalAliases[l.target] != "" {
			alias = c.block.physicalAliases[l.target]
		}
	}
	var strength, wait string
	switch l.strength {
	case ForUpdate:
		strength = "UPDATE"
	case ForNoKeyUpdate:
		strength = "NO KEY UPDATE"
	case ForShare:
		strength = "SHARE"
	case ForKeyShare:
		strength = "KEY SHARE"
	default:
		return "", errors.New("tabula: invalid row lock strength")
	}
	switch l.wait {
	case Wait:
	case SkipLocked:
		wait = " SKIP LOCKED"
	case NoWait:
		wait = " NOWAIT"
	default:
		return "", errors.New("tabula: a row lock requires Wait, SkipLocked or NoWait")
	}
	meta.Effects |= tabula.EffectRowLock
	if !slices.Contains(meta.AnyColumnUpdate, l.target.table.SQL()) {
		meta.AnyColumnUpdate = append(meta.AnyColumnUpdate, l.target.table.SQL())
	}
	return " FOR " + strength + " OF " + typedQuote(alias) + wait, nil
}

// Locks replaces the query's locks with this ordered list of distinct physical
// occurrence targets. Each target keeps its own strength and wait mode.
func (q ReadSelect) Locks(first RowLock, rest ...RowLock) ReadSelect {
	q.lock = RowLock{}
	q.locks = slices.Concat([]RowLock{first}, rest)
	return q
}

func (q ReadSelect) hasRowLocks() bool { return q.lock.declared || len(q.locks) != 0 }

func (q ReadSelect) rowLocks() []RowLock {
	if q.lock.declared {
		return []RowLock{q.lock}
	}
	return q.locks
}

func (q ReadSelect) checkRowLocks(c *typedCompiler, aggregate bool, outer map[*occurrence]bool) error {
	if !q.hasRowLocks() {
		return nil
	}
	if aggregate || q.distinct || len(q.distinctOn) != 0 || q.hasWindows() {
		return fmt.Errorf("tabula: row locks require ungrouped physical rows without distinct or window results")
	}
	local := make(map[*occurrence]bool)
	add := func(source ReadSource) {
		if !isNilBound(source) {
			if physical, err := source.readSource(); err == nil {
				local[physical.rel] = true
			}
		}
	}
	add(q.from)
	for _, join := range q.joins {
		add(join.source)
	}
	seen := make(map[*occurrence]bool)
	for _, lock := range q.rowLocks() {
		if !lock.declared || lock.target == nil || !local[lock.target] {
			return fmt.Errorf("tabula: row lock needs a visible physical occurrence in this query block")
		}
		if seen[lock.target] {
			return fmt.Errorf("tabula: duplicate row lock target %q", lock.target.alias)
		}
		seen[lock.target] = true
		if outer[lock.target] {
			return fmt.Errorf("tabula: row locks require a preserved occurrence")
		}
		if _, err := lock.clause(c, &tabula.StatementShape{}); err != nil {
			return err
		}
	}
	return nil
}

func (q ReadSelect) rowLockClauses(c *typedCompiler, meta *tabula.StatementShape) (string, error) {
	var sql strings.Builder
	for _, lock := range q.rowLocks() {
		clause, err := lock.clause(c, meta)
		if err != nil {
			return "", err
		}
		sql.WriteString(clause)
	}
	return sql.String(), nil
}

// --- Advisory Locks ---

// AdvisoryMode selects an exclusive or shared transaction-level advisory lock.
type AdvisoryMode uint8

const (
	Exclusive AdvisoryMode = iota + 1
	Shared
)

// AdvisoryLock declares a transaction-level PostgreSQL advisory operation.
// The bigint and two-integer key spaces are independent in PostgreSQL.
type AdvisoryLock struct {
	mode AdvisoryMode
	wait LockWait
	keys []advisoryKey
}

type advisoryKey struct {
	part     expressionPart
	kind     catalogType
	nullable bool
}

// AdvisoryXactLock uses a single bigint key. Wait blocks, Try returns false
// on contention. Both modes hold an acquired lock until transaction end.
func AdvisoryXactLock(mode AdvisoryMode, wait LockWait, key Expr[int64]) AdvisoryLock {
	return AdvisoryLock{mode, wait, []advisoryKey{{key.part, typeID(key.kind), key.nullable}}}
}

// AdvisoryXactLockPair uses the separate PostgreSQL (integer, integer) overload.
func AdvisoryXactLockPair(mode AdvisoryMode, wait LockWait, first, second Expr[int32]) AdvisoryLock {
	return AdvisoryLock{mode, wait, []advisoryKey{
		{first.part, typeID(first.kind), first.nullable}, {second.part, typeID(second.kind), second.nullable},
	}}
}

// AdvisoryLockPlan acquires a registered advisory lock through an authorized
// transaction session. Its View owns the statement in the registry.
type AdvisoryLockPlan[T, S any] struct{ query effectRows[T, S] }

// DefineAdvisoryLock registers a transaction lock independently of any table
// access. The output view has one boolean column indicating acquisition.
func DefineAdvisoryLock[T, S any](view *tabula.View[T, S], key string, lock AdvisoryLock) *AdvisoryLockPlan[T, S] {
	p, err := TryDefineAdvisoryLock(view, key, lock)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineAdvisoryLock registers the complete operation or returns an error.
func TryDefineAdvisoryLock[T, S any](view *tabula.View[T, S], key string, lock AdvisoryLock) (*AdvisoryLockPlan[T, S], error) {
	owner := planView(view)
	if owner == nil || owner.Entry == nil || len(owner.Columns) != 1 || owner.Columns[0].GoType != typeID(Bool()).GoType || !typedIdent(owner.Columns[0].Name) || key == "" {
		return nil, errors.New("tabula: an advisory lock needs a registered one-boolean view and key")
	}
	function := "pg_advisory_xact_lock"
	switch lock.wait {
	case Wait:
	case Try:
		function = "pg_try_advisory_xact_lock"
	default:
		return nil, errors.New("tabula: an advisory lock requires Wait or Try")
	}
	switch lock.mode {
	case Exclusive:
	case Shared:
		function += "_shared"
	default:
		return nil, errors.New("tabula: invalid advisory lock mode")
	}
	want := typeID(Int8())
	switch len(lock.keys) {
	case 1:
	case 2:
		want = typeID(Int4())
	default:
		return nil, errors.New("tabula: an advisory lock needs one bigint or two integers")
	}
	c, err := newQueryCompiler(false, owner.Issuer, nil)
	if err != nil {
		return nil, err
	}
	name := physicalName{Schema: "pg_catalog", Name: function}
	params, types := make([]string, len(lock.keys)), make([]string, len(lock.keys))
	for i, k := range lock.keys {
		if k.part == nil || k.nullable || !sameSQLType(want, k.kind) {
			return nil, errors.New("tabula: advisory key needs the exact non-null PostgreSQL type")
		}
		value, err := renderTypedArgument(c, k.part, want)
		if err != nil {
			return nil, err
		}
		types[i] = want.Qualified()
		params[i] = value
	}
	col := owner.Columns[0]
	call := name.SQL() + "(" + strings.Join(params, ", ") + ")"
	query := "SELECT " + call + " AS " + typedQuote(col.Name)
	if lock.wait == Wait {
		query = "SELECT TRUE AS " + typedQuote(col.Name) + " FROM " + call
	}
	c.hasSecret = col.Secret
	sig := name.SQL() + "(" + strings.Join(types, ", ") + ")"
	shape, err := c.finishShape(key+".lock", query, catalogType{}, tabula.StatementShape{
		Effects: tabula.EffectRead | tabula.EffectAdvisoryLock, SchemaUsage: []string{"pg_catalog"},
		Privileges: []tabula.DefinedPrivilege{{Function: sig, Privilege: "EXECUTE"}},
		Result:     []tabula.ShapeField{{Name: col.Name, Type: typeID(Bool()).Qualified()}},
	})
	if err != nil {
		return nil, err
	}
	if err := registerShapes(owner, key, []*compiledShape{shape}); err != nil {
		return nil, err
	}
	return &AdvisoryLockPlan[T, S]{effectRows[T, S]{owner, shape}}, nil
}

// BoundAdvisoryLockPlan executes a transaction-level advisory lock on one session.
type BoundAdvisoryLockPlan[T, S any] struct {
	plan    *AdvisoryLockPlan[T, S]
	session tabula.Session[S]
}

// Bind attaches the advisory lock plan to a session from its registry.
func (p *AdvisoryLockPlan[T, S]) Bind(s tabula.Session[S]) *BoundAdvisoryLockPlan[T, S] {
	return &BoundAdvisoryLockPlan[T, S]{plan: p, session: s}
}

// Acquire reports whether this transaction holds the requested lock. Wait
// returns true on success. Try returns false while another transaction holds
// a conflicting lock. Direct rejects both modes.
func (b *BoundAdvisoryLockPlan[T, S]) Acquire(ctx context.Context, args ...Binding) (bool, error) {
	if b == nil || b.plan == nil || b.plan.query.shape == nil {
		return false, tabula.ErrStatementAuthority
	}
	var held bool
	err := b.plan.query.scan(ctx, b.session, tabula.CallScan, args, func() []any { return []any{&held} })
	return held, err
}

// --- Stored Routines ---

// RoutineCardinality is the number of results a function can return.
type RoutineCardinality uint8

const (
	// RoutineOne declares an ordinary function returning one value, possibly NULL.
	RoutineOne RoutineCardinality = iota + 1
	// RoutineSet declares a function returning SETOF its result type.
	RoutineSet
)

// RoutineSpec declares a scalar or set-returning PostgreSQL function.
// ReadOnly is an explicit assertion about the reviewed body. The default
// requires write authorization. Nullable describes individual result values.
type RoutineSpec[V any] struct {
	Schema, Name                        string
	Result                              tabula.PGType[V]
	Cardinality                         RoutineCardinality
	Nullable, ReadOnly, SecurityDefiner bool
}

// RoutineParameter declares one input in PostgreSQL signature order.
type RoutineParameter struct {
	name string
	kind catalogType
}

// Parameter names a formal parameter and its exact PostgreSQL type.
func Parameter[V any](name string, kind tabula.PGType[V]) RoutineParameter {
	return RoutineParameter{name, typeID(kind)}
}

// Routine is an immutable, schema-qualified function signature.
type Routine[V any] struct {
	spec        RoutineSpec[V]
	params      []RoutineParameter
	requirement tabula.RoutineRequirement
}

// DeclareRoutine freezes a function signature at startup. Supply the parameters
// in catalog order. Use AdvisoryXactLock for built-in advisory operations.
func DeclareRoutine[V any](spec RoutineSpec[V], params ...RoutineParameter) *Routine[V] {
	resID := typeID(spec.Result)
	if !typedIdent(spec.Schema) || !typedIdent(spec.Name) || resID.GoType == nil {
		panic("plan.DeclareRoutine: a qualified name and a result type are required")
	}
	if spec.Cardinality != RoutineOne && spec.Cardinality != RoutineSet {
		panic("plan.DeclareRoutine: specify RoutineOne or RoutineSet")
	}
	if spec.Schema == "pg_catalog" && (strings.HasPrefix(spec.Name, "pg_advisory_") || strings.HasPrefix(spec.Name, "pg_try_advisory_")) {
		panic("plan.DeclareRoutine: built-in advisory locks require a transaction lock declaration")
	}
	names := make(map[string]bool, len(params))
	types := make([]string, len(params))
	for i, p := range params {
		if !typedIdent(p.name) || names[p.name] || p.kind.GoType == nil {
			panic("plan.DeclareRoutine: invalid or duplicate parameter")
		}
		names[p.name] = true
		types[i] = p.kind.Qualified()
	}
	name := physicalName{Schema: spec.Schema, Name: spec.Name}
	return &Routine[V]{spec: spec, params: slices.Clone(params), requirement: tabula.RoutineRequirement{
		Signature: name.SQL() + "(" + strings.Join(types, ", ") + ")", ResultType: resID.Qualified(),
		ReturnsSet: spec.Cardinality == RoutineSet, ReadOnly: spec.ReadOnly, SecurityDefiner: spec.SecurityDefiner,
	}}
}

// Formal is a typed argument position owned by one declared routine.
type Formal[V any] struct{ param *RoutineParameter }

// FormalOf resolves a named parameter on this exact signature.
func FormalOf[R, V any](r *Routine[R], name string, kind tabula.PGType[V]) Formal[V] {
	id := typeID(kind)
	if r != nil {
		for i, p := range r.params {
			if name == p.name && sameSQLType(p.kind, id) && p.kind.GoType == id.GoType {
				return Formal[V]{&r.params[i]}
			}
		}
	}
	panic("plan.FormalOf: unknown parameter or mismatched type")
}

// RoutineArgument assigns a typed expression to a signature's formal.
type RoutineArgument struct {
	param *RoutineParameter
	part  expressionPart
	kind  catalogType
}

// Arg pairs a formal with an expression of the same Go type. Registration
// checks its PostgreSQL type and emits an explicit cast at the call site.
func Arg[V any](formal Formal[V], value Expr[V]) RoutineArgument {
	return RoutineArgument{formal.param, value.part, typeID(value.kind)}
}

func (r *Routine[V]) arguments(c *typedCompiler, args []RoutineArgument) ([]string, error) {
	if len(args) != len(r.params) {
		return nil, fmt.Errorf("tabula: %s needs %d routine arguments", r.requirement.Signature, len(r.params))
	}
	values := make(map[*RoutineParameter]expressionPart, len(args))
	for _, a := range args {
		if a.param == nil || a.part == nil || values[a.param] != nil || !sameSQLType(a.param.kind, a.kind) {
			return nil, fmt.Errorf("tabula: invalid, duplicate or mistyped routine argument")
		}
		values[a.param] = a.part
	}
	sql := make([]string, len(r.params))
	for i, p := range r.params {
		value := values[&r.params[i]]
		if value == nil {
			return nil, fmt.Errorf("tabula: missing argument for %s parameter %q", r.requirement.Signature, p.name)
		}
		arg, err := renderTypedArgument(c, value, p.kind)
		if err != nil {
			return nil, err
		}
		sql[i] = arg
	}
	return sql, nil
}

func renderTypedArgument(c *typedCompiler, part expressionPart, kind catalogType) (string, error) {
	expr, err := part.render(c)
	if err != nil {
		return "", err
	}
	if _, slot := part.(*typedInput); slot {
		return expr, nil
	}
	return kind.Cast(expr), nil
}

// RoutinePlan executes one registered function call using its declared result
// cardinality and a one-column View's decoder.
type RoutinePlan[T, S any] struct {
	query effectRows[T, S]
	set   bool
}

// DefineRoutine registers a standalone call to a declared function.
func DefineRoutine[T, S, V any](view *tabula.View[T, S], key string, r *Routine[V], args ...RoutineArgument) *RoutinePlan[T, S] {
	p, err := TryDefineRoutine(view, key, r, args...)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineRoutine registers the complete call or returns a declaration error.
func TryDefineRoutine[T, S, V any](view *tabula.View[T, S], key string, r *Routine[V], args ...RoutineArgument) (*RoutinePlan[T, S], error) {
	owner := planView(view)
	if owner == nil || owner.Entry == nil || len(owner.Columns) != 1 || key == "" || r == nil || typeID(r.spec.Result).GoType == nil {
		return nil, errors.New("tabula: a registered one-column view, key and declared routine are required")
	}
	col := owner.Columns[0]
	result := typeID(r.spec.Result).GoType
	if !typedIdent(col.Name) || (col.GoType != result && (col.GoType.Kind() != reflect.Pointer || col.GoType.Elem() != result)) ||
		(r.spec.Nullable && !col.Nullable) {
		return nil, fmt.Errorf("tabula: incompatible result column %q for %s", col.Name, r.requirement.Signature)
	}
	c, err := newQueryCompiler(false, owner.Issuer, nil)
	if err != nil {
		return nil, err
	}
	values, err := r.arguments(c, args)
	if err != nil {
		return nil, err
	}
	name := physicalName{Schema: r.spec.Schema, Name: r.spec.Name}
	call := name.SQL() + "(" + strings.Join(values, ", ") + ")"
	sql := "SELECT " + call + " AS " + typedQuote(col.Name)
	if r.spec.Cardinality == RoutineOne {
		sql = "SELECT (SELECT " + call + ") AS " + typedQuote(col.Name)
	}
	meta := tabula.StatementShape{
		Effects: tabula.EffectWrite, SchemaUsage: []string{r.spec.Schema},
		Routines:   []tabula.RoutineRequirement{r.requirement},
		Privileges: []tabula.DefinedPrivilege{{Function: r.requirement.Signature, Privilege: "EXECUTE"}},
		Result:     []tabula.ShapeField{{Name: col.Name, Type: r.requirement.ResultType, Nullable: r.spec.Nullable}},
	}
	if r.spec.ReadOnly {
		meta.Effects = tabula.EffectRead
	}
	for _, p := range r.params {
		meta.SchemaUsage = append(meta.SchemaUsage, p.kind.Schema)
	}
	c.hasSecret = c.hasSecret || col.Secret
	shape, err := c.finishShape(key+".call", sql, catalogType{}, meta)
	if err != nil {
		return nil, err
	}
	shape.compiled.WriteEffects = statementEffects{Bits: uint8(meta.Effects), WriteRoutine: !r.spec.ReadOnly}
	if err := registerShapes(owner, key, []*compiledShape{shape}); err != nil {
		return nil, err
	}
	return &RoutinePlan[T, S]{query: effectRows[T, S]{owner, shape}, set: r.requirement.ReturnsSet}, nil
}

// BoundRoutinePlan executes a registered function on one session.
type BoundRoutinePlan[T, S any] struct {
	plan    *RoutinePlan[T, S]
	session tabula.Session[S]
}

// Bind attaches the function plan to a session from its registry.
func (p *RoutinePlan[T, S]) Bind(s tabula.Session[S]) *BoundRoutinePlan[T, S] {
	return &BoundRoutinePlan[T, S]{plan: p, session: s}
}

// One decodes the single value of a RoutineOne call into the registered view.
func (b *BoundRoutinePlan[T, S]) One(ctx context.Context, args ...Binding) (T, error) {
	var row T
	if b == nil || b.plan == nil || b.plan.query.shape == nil {
		return row, tabula.ErrStatementAuthority
	}
	p := b.plan
	if p.set {
		return row, errors.New("tabula: One requires a scalar routine")
	}
	method := tabula.CallScan
	if p.query.shape.shape.Effects&tabula.EffectWrite != 0 {
		method = tabula.CallReturning
	}
	err := p.query.scan(ctx, b.session, method, args, func() []any {
		return p.query.owner.Addrs(&row)
	})
	if err != nil {
		var zero T
		return zero, err
	}
	return row, nil
}

// All decodes every value of a RoutineSet call, including an empty result.
func (b *BoundRoutinePlan[T, S]) All(ctx context.Context, args ...Binding) ([]T, error) {
	if b == nil || b.plan == nil || b.plan.query.shape == nil {
		return nil, tabula.ErrStatementAuthority
	}
	p := b.plan
	if !p.set {
		return nil, errors.New("tabula: All requires a set-returning routine")
	}
	method := tabula.CallEach
	if p.query.shape.shape.Effects&tabula.EffectWrite != 0 {
		method = tabula.CallReturningEach
	}
	return p.query.all(ctx, b.session, method, args)
}

type effectRows[T, S any] struct {
	owner *descriptor[T, S]
	shape *compiledShape
}

func (q effectRows[T, S]) run(ctx context.Context, s tabula.Session[S], method tabula.CallMethod, bindings []Binding,
	execute func(context.Context, tabula.AuthorizedSession, tabula.AuthorizedStatement) (int64, error),
) error {
	call, err := bindShapeCall(q.owner, q.shape, s, method, bindings, false, false)
	if err != nil {
		return err
	}
	driver, ok := s.(tabula.AuthorizedSession)
	if !ok {
		return tabula.ErrStatementAuthority
	}
	_, err = runOwnerOp(ctx, q.owner, s, "", stmtMeta{}, call, func(ctx context.Context) (int64, error) {
		return execute(ctx, driver, call)
	})
	return err
}

func (q effectRows[T, S]) scan(ctx context.Context, s tabula.Session[S], method tabula.CallMethod, bindings []Binding, targets func() []any) error {
	return q.run(ctx, s, method, bindings, func(ctx context.Context, driver tabula.AuthorizedSession, call tabula.AuthorizedStatement) (int64, error) {
		if err := driver.ScanAuthorized(ctx, call, targets()...); err != nil {
			return 0, err
		}
		return 1, nil
	})
}

func (q effectRows[T, S]) all(ctx context.Context, s tabula.Session[S], method tabula.CallMethod, bindings []Binding) ([]T, error) {
	var rows []T
	err := q.run(ctx, s, method, bindings, func(ctx context.Context, driver tabula.AuthorizedSession, call tabula.AuthorizedStatement) (int64, error) {
		dst := make([]any, len(q.owner.Columns))
		err := driver.EachAuthorized(ctx, call, func(scan func(...any) error) error {
			var row T
			if err := scan(q.owner.FillAddrs(dst, &row)...); err != nil {
				return err
			}
			rows = append(rows, row)
			return nil
		})
		return int64(len(rows)), err
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

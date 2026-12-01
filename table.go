package tabula

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/0xJean/tabula/internal/planrt"
)

// Column is an escape-hatch column of a row type T (TableSpec.Columns): its name
// and the address of the value that holds it, for a column the db tags do not
// declare (a legacy conversion, a generated column, or an array wrapper).
type Column[T any] struct {
	Name   string
	Addr   func(*T) any
	once   bool
	secret bool
}

// Col declares an escape-hatch column. A field with a db tag cannot also be
// declared here: tag it db:"-" first.
func Col[T any](name string, addr func(*T) any) Column[T] { return Column[T]{Name: name, Addr: addr} }

// Once marks a column as written on insert only.
func (c Column[T]) Once() Column[T] { c.once = true; return c }

// Secret marks a column's values as redacted in statement logs even when
// LogConfig.Values is ValuesAllowed.
func (c Column[T]) Secret() Column[T] { c.secret = true; return c }

// TableSpec declares one table of rows T keyed by K: the qualified
// name, the default order of All/Iter, optional SoftDelete config, and the row
// type's db tags, read once by Define.
// Tag options: key, serial, scope, deleted, version, once, json, zero, array, secret.
type TableSpec[T, K any] struct {
	// RelationScope declares how a typed query may access this physical table.
	// A tagged scope column implies ByScopeColumn when this field is zero.
	// An untagged table needs an explicit ByRLS or Global declaration for typed use.
	RelationScope RelationScope
	Name, Order   string
	Columns       []Column[T]
	SoftDelete    *SoftDelete
	// ReadOnly restricts this table to read operations only: no INSERT/UPDATE/DELETE
	// statements or write privileges are derived, and write methods return ErrReadOnly.
	ReadOnly bool
	// AllowDelete opts this table into physical DELETE statements (Delete)
	// and derives the table-level DELETE privilege for sqlcheck. Cannot combine with ReadOnly.
	AllowDelete bool
	// WriteMode restricts derived SQL, privileges and bound operations. An explicit
	// mode excludes ReadOnly and AllowDelete.
	WriteMode WriteMode
	// UpdateColumns limits WriteUpdateOnly to these columns, in descriptor order.
	// Nil selects every updatable column. A version column must be included.
	UpdateColumns []string
}

// Table is the compiled handle for a TableSpec. Its column bindings, SQL and
// access modes are fixed by Define.
type Table[T, K, S any] struct {
	descriptor[T, S]
	relationScope           RelationScope
	order                   string
	readOnly, allowDelete   bool
	mode                    WriteMode
	updateColumns           map[string]bool
	keys                    []int
	keyBinders              []func(*K) any
	keyBuilder              func(*T) K
	scope, deleted, version int // column index, -1 when absent
	del                     deleteSpec
	serial                  bool
	stmt                    statements
}

type statements struct {
	columns, get, lock, insert, insertRet, update, updateRet string
	count, unscopedCount, countEst                           string
	list, unscopedList, exists, unscopedExists               string
	getMany, unscopedGetMany, lockMany, unscopedLockMany     string
	values, insertPrefix                                     string
	keyWhere, unscopedKeyWhere                               string
	deleteStmt, unscopedDelete                               string
	unscopedGet, unscopedLock                                string
	insertColumns, setColumns, onceColumns                   []int
	metaByKey                                                map[string]stmtMeta
	metaGet, metaLock                                        stmtMeta
}

type column[T any] struct {
	name      string
	fieldName string
	prefix    string
	role      planrt.ColumnRole
	once      bool
	secret    bool
	goType    reflect.Type
	nullable  bool
	// JSON and array codecs require an explicit catalog type for typed plans.
	needsColumnType bool
	target          func(*T) any
	field           func(*T) any
	wrap            func(any) any
}

// Definition is one defined table or SQL declaration as Registry.Defined lists it.
type Definition struct {
	Name       string
	Columns    []DefinedColumn
	Statements map[string]string
	// Privileges lists grants required by the descriptor itself. A plan
	// source declares an empty slice, with each plan's grants in StatementShapes.
	Privileges []DefinedPrivilege
	// StatementQueries records the owner of each registered SQL or plan variant.
	StatementQueries map[string]string `json:",omitempty"`
	// StatementShapes holds verification metadata for each typed or StructSQL variant.
	StatementShapes map[string]StatementShape `json:",omitempty"`
}

// DefinedColumn is one column's metadata for schema and privilege checks.
type DefinedColumn struct {
	Name     string
	GoType   string
	Nullable bool
	Role     string
	Once     bool
	Secret   bool
}

// Define validates spec, derives its fixed statements and column privileges,
// and records the table in r. Use DefinePlanSource for typed plans alone.
func Define[T, K, S any](r *Registry[S], spec TableSpec[T, K]) *Table[T, K, S] {
	d, err := TryDefine(r, spec)
	if err != nil {
		panic(err)
	}
	d.record()
	return d
}

// TryDefine validates spec and returns a compiled table without registering it.
func TryDefine[T, K, S any](r *Registry[S], spec TableSpec[T, K]) (*Table[T, K, S], error) {
	return compileTable(r, spec, false)
}

func compileTable[T, K, S any](r *Registry[S], spec TableSpec[T, K], plansOnly bool) (*Table[T, K, S], error) {
	constructor := ".Define"
	if plansOnly {
		constructor = ".DefinePlanSource"
	}
	if r == nil {
		return nil, errors.New("tabula" + constructor + ": registry is required")
	}
	if spec.Name == "" {
		return nil, errors.New(r.prefix + constructor + ": name is required")
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf(r.prefix+constructor+" "+spec.Name+": "+format, args...)
	}
	if err := spec.validateWriteMode(fail); err != nil {
		return nil, err
	}
	if spec.AllowDelete && r.deny&DenyDelete != 0 {
		return nil, fmt.Errorf("%w: %s%s %s: AllowDelete is denied by registry policy", ErrCapabilityDenied, r.prefix, constructor, spec.Name)
	}
	rt := reflect.TypeFor[T]()
	if rt.Kind() != reflect.Struct {
		return nil, fail("row type %s is not a struct", rt)
	}
	t := &Table[T, K, S]{
		descriptor: newDescriptor[T](r, spec.Name),
		order:      spec.Order, readOnly: spec.ReadOnly, allowDelete: spec.AllowDelete, mode: spec.WriteMode,
		scope: -1, deleted: -1, version: -1,
	}
	t.plansOnly = plansOnly
	if plansOnly {
		if err := spec.checkPlanSource(); err != nil {
			return nil, fail("%w", err)
		}
	}
	if err := walkFields(rt, nil, "", nil, func(f reflect.StructField, idx []int, _, tag string) error { return t.tagged(f, idx, tag, fail) }, fail); err != nil {
		return nil, err
	}
	for _, c := range spec.Columns {
		if err := t.escape(c, fail); err != nil {
			return nil, err
		}
	}
	if plansOnly || r.SQLAuthority().DeniesLegacySQL() {
		if err := t.checkFixedIdentifiers(); err != nil {
			return nil, err
		}
	}
	if err := t.bindUpdateColumns(spec.UpdateColumns, fail); err != nil {
		return nil, err
	}
	if err := t.bindRelationScope(spec.RelationScope); err != nil {
		return nil, fail("%v", err)
	}
	if plansOnly && t.relationScope.kind == 0 {
		return nil, fail("declare ByScopeColumn, ByRLS or Global for the physical relation")
	}
	if err := t.bindKeys(fail); err != nil {
		return nil, err
	}
	if err := t.bindSoftDelete(spec.SoftDelete, fail); err != nil {
		return nil, err
	}
	if plansOnly {
		return t, nil
	}
	t.derive()
	if t.mode == WriteUpdateOnly && len(t.stmt.setColumns) == 0 {
		return nil, fail("WriteUpdateOnly needs an updatable column")
	}
	return t, nil
}

type parsedTag struct {
	name    string
	role    planrt.ColumnRole
	options map[string]bool
}

func parseColumnTag(tag string) (parsedTag, error) {
	parts := strings.Split(tag, ",")
	name := parts[0]
	if name == "" {
		return parsedTag{}, errors.New("db tag has no column name")
	}
	var roles []planrt.ColumnRole
	options := map[string]bool{}
	for _, option := range parts[1:] {
		switch option {
		case "key":
			roles = append(roles, planrt.RoleKey)
		case "scope":
			roles = append(roles, planrt.RoleScope)
		case "deleted":
			roles = append(roles, planrt.RoleDeleted)
		case "version":
			roles = append(roles, planrt.RoleVersion)
		case "serial", "once", "json", "zero", "array", "secret":
		default:
			return parsedTag{}, fmt.Errorf("column %s: option %s is unknown", name, option)
		}
		options[option] = true
	}
	r := planrt.RolePlain
	if len(roles) > 0 {
		r = roles[0]
	}
	switch {
	case len(roles) > 1:
		return parsedTag{}, fmt.Errorf("column %s: option %s cannot combine with %s", name, roles[0], roles[1])
	case options["json"] && options["zero"]:
		return parsedTag{}, fmt.Errorf("column %s: option json cannot combine with zero", name)
	case options["array"] && options["json"]:
		return parsedTag{}, fmt.Errorf("column %s: option array cannot combine with json", name)
	case options["array"] && options["zero"]:
		return parsedTag{}, fmt.Errorf("column %s: option array cannot combine with zero", name)
	}
	for _, option := range []string{"once", "json", "zero", "array", "secret"} {
		if r != planrt.RolePlain && options[option] {
			return parsedTag{}, fmt.Errorf("column %s: option %s cannot combine with %s", name, option, r)
		}
	}
	return parsedTag{name: name, role: r, options: options}, nil
}

func (t *Table[T, K, S]) tagged(f reflect.StructField, index []int, tag string, fail func(string, ...any) error) error {
	parsed, err := parseColumnTag(tag)
	if err != nil {
		if parsed.name == "" && strings.HasPrefix(err.Error(), "db tag") {
			return fail("field %s: %s", f.Name, err.Error())
		}
		return fail("%s", err.Error())
	}
	name, r, options := parsed.name, parsed.role, parsed.options
	if options["serial"] && (r != planrt.RoleKey || !integer(f.Type)) {
		return fail("serial requires an integer key column")
	}
	if err := t.role(name, r, f.Type, fail); err != nil {
		return err
	}
	if t.reg.scopeType != nil && f.Type == t.reg.scopeType && r != planrt.RoleScope {
		return fail("column %s: %s maps only the scope column", name, t.reg.scopeType)
	}
	wrap, isRaw, err := t.reg.resolveTarget(f.Type, options["json"], options["zero"], options["array"])
	if err != nil {
		return fail("column %s: %w", name, err)
	}
	t.serial = t.serial || options["serial"]
	field := fieldAccessor[T](reflect.TypeFor[T](), index)
	return t.add(column[T]{
		name: name, fieldName: f.Name, role: r, once: options["once"], secret: options["secret"], field: field,
		goType: f.Type, nullable: isNullableGoType(f.Type) || options["zero"] || options["array"],
		needsColumnType: options["json"] || options["array"],
		target:          composeTarget(field, wrap, isRaw), wrap: wrap,
	}, fail)
}

func (t *Table[T, K, S]) role(name string, r planrt.ColumnRole, ft reflect.Type, fail func(string, ...any) error) error {
	var slot *int
	switch r {
	case planrt.RolePlain:
		return nil
	case planrt.RoleKey:
		t.keys = append(t.keys, len(t.cols))
		return nil
	case planrt.RoleScope:
		if ft != t.reg.scopeType {
			return fail("scope column %s must be %s", name, t.reg.scopeType)
		}
		slot = &t.scope
	case planrt.RoleDeleted:
		slot = &t.deleted
	case planrt.RoleVersion:
		if !integer(ft) {
			return fail("version column %s must be an integer", name)
		}
		slot = &t.version
	}
	if *slot >= 0 {
		return fail("%s column declared twice", r)
	}
	*slot = len(t.cols)
	return nil
}

func integer(ft reflect.Type) bool {
	switch ft.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}

func (t *Table[T, K, S]) liveWhereClause(scoped bool) string {
	var parts []string
	if scoped && t.scope >= 0 {
		parts = append(parts, t.cols[t.scope].name+" = $1")
	}
	if t.deleted >= 0 {
		parts = append(parts, t.del.aliveSQL)
	}
	if len(parts) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(parts, " AND ")
}

func (t *Table[T, K, S]) derive() {
	names := make([]string, len(t.cols))
	for i, c := range t.cols {
		names[i] = c.name
		if t.mode.allows(updateOp) && c.updatable() && t.permitsColumn(c.name) {
			t.stmt.setColumns = append(t.stmt.setColumns, i)
		}
		if c.once && t.mode.allows(updateOp) {
			t.stmt.onceColumns = append(t.stmt.onceColumns, i)
		}
		skipSerial := t.serial && len(t.keys) == 1 && i == t.keys[0]
		skipDeleted := i == t.deleted && t.del.excludeIns
		if t.mode.allows(insertOp) && !skipSerial && !skipDeleted {
			t.stmt.insertColumns = append(t.stmt.insertColumns, i)
		}
	}
	t.stmt.columns = strings.Join(names, ", ")
	if t.mode.allows(insertOp) {
		t.deriveInsert()
	}
	if !t.mode.allows(selectOp) {
		return
	}

	keyParts := make([]string, len(t.keys))
	for pos, keyIdx := range t.keys {
		keyParts[pos] = names[keyIdx] + " = $" + strconv.Itoa(pos+1)
	}
	byKey := " WHERE " + strings.Join(keyParts, " AND ")
	alive := ""
	if t.deleted >= 0 {
		alive = " AND " + t.del.aliveSQL
	}
	next := len(t.keys) + 1
	where := byKey + alive
	if t.scope >= 0 {
		where = byKey + " AND " + names[t.scope] + " = $" + strconv.Itoa(next) + alive
		next++
	}
	t.stmt.keyWhere, t.stmt.unscopedKeyWhere = where, byKey+alive
	t.stmt.get = "SELECT " + t.stmt.columns + " FROM " + t.name + where
	t.stmt.lock = t.stmt.get + " FOR UPDATE"
	t.stmt.unscopedGet = "SELECT " + t.stmt.columns + " FROM " + t.name + byKey + alive
	t.stmt.unscopedLock = t.stmt.unscopedGet + " FOR UPDATE"

	order := ""
	if t.order != "" {
		order = " ORDER BY " + t.order
	}
	scopedWhere := t.liveWhereClause(true)
	unscopedWhere := t.liveWhereClause(false)
	t.stmt.list = "SELECT " + t.stmt.columns + " FROM " + t.name + scopedWhere + order
	t.stmt.unscopedList = "SELECT " + t.stmt.columns + " FROM " + t.name + unscopedWhere + order
	t.stmt.count = "SELECT count(*) FROM " + t.name + scopedWhere
	t.stmt.unscopedCount = "SELECT count(*) FROM " + t.name + unscopedWhere
	t.stmt.countEst = "SELECT greatest(reltuples::bigint, 0) FROM pg_class WHERE oid = $1::regclass"
	t.stmt.exists = "SELECT EXISTS (SELECT 1 FROM " + t.name + scopedWhere + ")"
	t.stmt.unscopedExists = "SELECT EXISTS (SELECT 1 FROM " + t.name + unscopedWhere + ")"

	if len(t.keys) == 1 {
		keyCol := names[t.keys[0]]
		manyUnscoped := " WHERE " + keyCol + " = ANY($1)" + alive
		manyScoped := manyUnscoped
		if t.scope >= 0 {
			manyScoped = " WHERE " + keyCol + " = ANY($1) AND " + names[t.scope] + " = $2" + alive
		}
		t.stmt.getMany = "SELECT " + t.stmt.columns + " FROM " + t.name + manyScoped + order
		t.stmt.unscopedGetMany = "SELECT " + t.stmt.columns + " FROM " + t.name + manyUnscoped + order
		t.stmt.lockMany = "SELECT " + t.stmt.columns + " FROM " + t.name + manyScoped + " ORDER BY " + keyCol + " ASC FOR UPDATE"
		t.stmt.unscopedLockMany = "SELECT " + t.stmt.columns + " FROM " + t.name + manyUnscoped + " ORDER BY " + keyCol + " ASC FOR UPDATE"
	}

	sets := make([]string, 0, len(t.stmt.setColumns))
	cas := ""
	for _, i := range t.stmt.setColumns {
		holder := "$" + strconv.Itoa(next)
		sets = append(sets, names[i]+" = "+holder)
		if i == t.version {
			cas = " AND " + names[i] + " = " + holder + " - 1"
		}
		next++
	}
	t.stmt.update = "UPDATE " + t.name + " SET " + strings.Join(sets, ", ") + where + cas
	t.stmt.updateRet = t.stmt.update + " RETURNING " + t.stmt.columns
	t.stmt.deleteStmt = "DELETE FROM " + t.name + where
	t.stmt.unscopedDelete = "DELETE FROM " + t.name + byKey + alive
	t.stmt.metaGet = stmtMeta{key: t.name + ".get"}
	t.stmt.metaLock = stmtMeta{key: t.name + ".lock"}
	t.stmt.metaByKey = map[string]stmtMeta{
		"get":              t.stmt.metaGet,
		"lock":             t.stmt.metaLock,
		"get_many":         {key: t.name + ".get_many"},
		"lock_many":        {key: t.name + ".lock_many"},
		"insert":           {key: t.name + ".insert"},
		"insert_returning": {key: t.name + ".insert_returning"},
		"update":           {key: t.name + ".update"},
		"update_returning": {key: t.name + ".update_returning"},
		"delete":           {key: t.name + ".delete"},
		"count":            {key: t.name + ".count"},
		"count_estimate":   {key: t.name + ".count_estimate"},
		"list":             {key: t.name + ".list"},
		"exists":           {key: t.name + ".exists"},
	}
}

func (t *Table[T, K, S]) deriveInsert() {
	names := t.InsertColumns()
	switch {
	case len(names) > 0:
		holders := make([]string, len(names))
		for i := range holders {
			holders[i] = "$" + strconv.Itoa(i+1)
		}
		t.stmt.insertPrefix = "INSERT INTO " + t.name + " (" + strings.Join(names, ", ") + ") VALUES "
		t.stmt.values = t.stmt.insertPrefix + "(" + strings.Join(holders, ", ") + ")"
	case t.mode == WriteInsertOnly:
		// Name the serial key so the required column grant is determinate.
		t.stmt.values = "INSERT INTO " + t.name + " (" + t.cols[t.keys[0]].name + ") VALUES (DEFAULT)"
	default:
		t.stmt.values = "INSERT INTO " + t.name + " DEFAULT VALUES"
	}
	t.stmt.insert = t.stmt.values
	if t.serial && t.mode.allows(selectOp) {
		t.stmt.insert += " RETURNING " + t.cols[t.keys[0]].name
	}
	if t.mode.allows(selectOp) {
		t.stmt.insertRet = t.stmt.values + " RETURNING " + t.stmt.columns
	}
}

// Cols is the comma-separated column list in struct field order.
func (t *Table[T, K, S]) Cols() string { return t.stmt.columns }

// Insert is the INSERT base without RETURNING. WriteUpdateOnly returns an empty string.
func (t *Table[T, K, S]) Insert() string { return t.stmt.values }

// InsertColumns returns the columns bound from each input row for INSERT and COPY, in bind order.
func (t *Table[T, K, S]) InsertColumns() []string {
	out := make([]string, len(t.stmt.insertColumns))
	for i, colIdx := range t.stmt.insertColumns {
		out[i] = t.cols[colIdx].name
	}
	return out
}

// Bind binds the table's fixed CRUD and lifecycle operations to a session.
// A table registered with DefinePlanSource returns ErrOperationDenied from
// these operations. Bind its typed plans directly to the session.
func (t *Table[T, K, S]) Bind(s Session[S]) *Rows[T, K, S] {
	r := &Rows[T, K, S]{t: t, sessionBinding: bindSession(t.reg, s, false, t.entry != nil)}
	if t.plansOnly && r.bindErr == nil {
		r.bindErr = ErrOperationDenied
	}
	if len(t.stmt.onceColumns) > 0 {
		r.locks = &lockedRows{}
	}
	return r
}

// ReadOnly reports whether the declaration permits only reads.
func (t *Table[T, K, S]) ReadOnly() bool { return t.readOnly }

// AllowsDelete reports whether the table permits physical deletes.
func (t *Table[T, K, S]) AllowsDelete() bool { return t.allowDelete }

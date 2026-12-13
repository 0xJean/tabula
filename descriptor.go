package tabula

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/0xJean/tabula/internal/planrt"
)

type descriptor[T, S any] struct {
	reg       *Registry[S]
	name      string
	cols      []column[T]
	byName    map[string]int
	entry     *registration
	fixed     map[string]*planrt.CompiledShape
	plansOnly bool
}

func newDescriptor[T, S any](reg *Registry[S], name string) descriptor[T, S] {
	return descriptor[T, S]{reg: reg, name: name, byName: make(map[string]int)}
}

func (d *descriptor[T, S]) Name() string { return d.name }
func (d *descriptor[T, S]) prefix() string {
	if d.reg == nil {
		return "tabula"
	}
	return d.reg.prefix
}

func (d *descriptor[T, S]) definedColumns() []DefinedColumn {
	cols := make([]DefinedColumn, len(d.cols))
	for i, c := range d.cols {
		name := c.physName
		if name == "" {
			name = c.name
		}
		cols[i] = DefinedColumn{Name: name, GoType: c.goType.String(), Nullable: c.nullable, Role: c.role.String(), Once: c.once, Secret: c.secret}
	}
	return cols
}

func (d *descriptor[T, S]) registered() *registration {
	if d.entry == nil {
		panic(d.prefix() + ": descriptor " + d.name + " is not registered")
	}
	return d.entry
}

func (d *descriptor[T, S]) Definition() Definition {
	e := d.registered()
	d.reg.mu.RLock()
	defer d.reg.mu.RUnlock()
	return cloneDefinition(e.def)
}

func (d *descriptor[T, S]) registerStatement(key, query, queryKey string) string {
	e := d.registered()
	d.reg.mu.Lock()
	defer d.reg.mu.Unlock()
	if queryKey != "" {
		for shapeKey := range e.def.StatementShapes {
			if e.def.StatementQueries[shapeKey] == queryKey {
				panic(fmt.Sprintf("%s: %s plan %q already registered", d.prefix(), d.name, queryKey))
			}
		}
	}
	if _, ok := e.def.Statements[key]; ok {
		panic(fmt.Sprintf("%s.Statement %s: key %s declared twice", d.prefix(), d.name, key))
	}
	e.def.Statements[key] = query
	if queryKey != "" {
		if e.def.StatementQueries == nil {
			e.def.StatementQueries = make(map[string]string)
		}
		e.def.StatementQueries[key] = queryKey
	}
	return query
}

func statementMeta(key string, opts []StatementOption) stmtMeta {
	m := stmtMeta{key: key}
	for _, opt := range opts {
		if opt != nil {
			opt(&m)
		}
	}
	return m
}

func (d *descriptor[T, S]) require(p DefinedPrivilege, err error) {
	if d.plansOnly {
		panic(ErrOperationDenied)
	}
	if err != nil {
		panic(fmt.Sprintf("%s.Requires %s: %v", d.prefix(), d.name, err))
	}
	e := d.registered()
	d.reg.mu.Lock()
	defer d.reg.mu.Unlock()
	e.def.Privileges = append(e.def.Privileges, p)
}

func walkFields(
	rt reflect.Type, prefixIdx []int, namePrefix string,
	nested func(reflect.Type) bool, visit func(reflect.StructField, []int, string, string) error,
	fail func(string, ...any) error,
) error {
	for i := range rt.NumField() {
		f := rt.Field(i)
		index := append(slices.Clone(prefixIdx), i)
		tag, tagged := f.Tag.Lookup("db")
		if tag == "-" {
			continue
		}
		if !f.IsExported() {
			if !tagged && f.Anonymous && f.Type.Kind() == reflect.Struct {
				if err := walkFields(f.Type, index, namePrefix, nested, visit, fail); err != nil {
					return err
				}
			}
			continue
		}
		switch {
		case !tagged && f.Anonymous && f.Type.Kind() == reflect.Struct:
			if err := walkFields(f.Type, index, namePrefix, nested, visit, fail); err != nil {
				return err
			}
			continue
		case !tagged:
			return fail(`exported field %s has no db tag (use db:"-" to skip)`, f.Name)
		}
		if nested != nil && !strings.Contains(tag, ",") && nested(f.Type) {
			if err := walkFields(f.Type, index, namePrefix+tag, nested, visit, fail); err != nil {
				return err
			}
			continue
		}
		if err := visit(f, index, namePrefix, tag); err != nil {
			return err
		}
	}
	return nil
}

func isNullableGoType(ft reflect.Type) bool {
	return networkType(ft) || ft.Kind() == reflect.Pointer || strings.HasPrefix(ft.Name(), "Null")
}

func (d *descriptor[T, S]) registerTablePlanShape(key, query string, shape StatementShape) error {
	if d.entry == nil {
		return fmt.Errorf("%s: descriptor %s is not registered", d.prefix(), d.name)
	}
	d.reg.mu.Lock()
	defer d.reg.mu.Unlock()
	e := d.entry
	for shapeKey := range e.def.StatementShapes {
		if e.def.StatementQueries[shapeKey] == key {
			return fmt.Errorf("%s: %s plan %q already registered", d.prefix(), d.name, key)
		}
	}
	if _, ok := e.def.Statements[key]; ok {
		return fmt.Errorf("%s.Statement %s: key %s declared twice", d.prefix(), d.name, key)
	}
	if e.def.Statements == nil {
		e.def.Statements = make(map[string]string)
	}
	if e.def.StatementQueries == nil {
		e.def.StatementQueries = make(map[string]string)
	}
	if e.def.StatementShapes == nil {
		e.def.StatementShapes = make(map[string]StatementShape)
	}
	e.def.Statements[key] = query
	e.def.StatementQueries[key] = key
	e.def.StatementShapes[key] = shape.Clone()
	return nil
}

func (d *descriptor[T, S]) escape(c Column[T], fail func(string, ...any) error) error {
	if c.Name == "" || c.Addr == nil {
		return fail("Col %q needs a name and an address", c.Name)
	}
	target := c.Addr
	arg := c.Addr
	argWrap := raw
	vt := reflect.TypeOf(c.Addr(new(T)))
	if !scanner(vt) {
		if vt == nil || vt.Kind() != reflect.Pointer {
			return fail("column %s: Col must address a field, got %v", c.Name, vt)
		}
		ft := vt.Elem()
		wrap, aw, isRaw, err := d.reg.resolveColumnCodecs(ft, false, false, false)
		if err != nil {
			return fail("column %s: %w", c.Name, err)
		}
		target = composeTarget(c.Addr, wrap, isRaw)
		arg = composeTarget(c.Addr, aw, isRaw && ft.Kind() != reflect.Pointer)
		argWrap = aw
	}
	held := vt
	if held.Kind() == reflect.Pointer {
		held = held.Elem()
	}
	var coalesceLit string
	if c.coalesce {
		var err error
		coalesceLit, err = d.reg.coalesceZeroLiteral(held, false)
		if err != nil {
			return fail("column %s: %w", c.Name, err)
		}
	}
	nullable := isNullableGoType(held) || c.coalesce
	return d.add(column[T]{
		name: c.Name, once: c.once, secret: c.secret, coalesceLit: coalesceLit,
		target: target, arg: arg, argWrap: argWrap, goType: held, nullable: nullable,
	}, fail)
}

func (d *descriptor[T, S]) add(c column[T], fail func(string, ...any) error) error {
	if _, ok := d.byName[c.name]; ok {
		return fail("column %s declared twice", c.name)
	}
	d.byName[c.name] = len(d.cols)
	d.cols = append(d.cols, c)
	return nil
}

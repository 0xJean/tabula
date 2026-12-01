package tabula

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// ViewSpec declares a read-only row projection T (such as a JOIN result,
// summary, PostgreSQL view, or typed-plan output shape) without requiring a
// key, scope, deleted, or version column. It reuses the Registry's db-tag
// codecs (UUID, JSON, Zero, Array, custom Scanner/Valuer) and supports nested
// struct column prefixes (e.g. `Job JobRow` tagged `db:"j_"` maps j_id, j_code, ...).
type ViewSpec[T any] struct {
	Name    string
	Columns []Column[T]
}

// View is a compiled named row projection registered on a Registry for
// typed query plans (tabula/plan) and schema verification (sqlcheck).
type View[T, S any] struct {
	descriptor[T, S]
	colList string
}

// ViewDefinition describes a registered query projection or SQL declaration.
type ViewDefinition = Definition

// DefineView validates spec against r (panicking on declaration mistakes at
// package initialization) and records it in r.DefinedViews().
func DefineView[T, S any](r *Registry[S], spec ViewSpec[T]) *View[T, S] {
	d, err := TryDefineView(r, spec)
	if err != nil {
		panic(err)
	}
	d.entry = r.record(Definition{Name: d.name, Columns: d.definedColumns(), Statements: map[string]string{}}, true)
	return d
}

// TryDefineView validates spec without recording it in r.
func TryDefineView[T, S any](r *Registry[S], spec ViewSpec[T]) (*View[T, S], error) {
	if r == nil {
		return nil, errors.New("tabula.DefineView: registry is required")
	}
	if spec.Name == "" {
		return nil, errors.New(r.prefix + ".DefineView: name is required")
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf(r.prefix+".DefineView "+spec.Name+": "+format, args...)
	}
	rt := reflect.TypeFor[T]()
	if rt.Kind() != reflect.Struct {
		return nil, fail("row type %s is not a struct", rt)
	}
	v := &View[T, S]{descriptor: newDescriptor[T](r, spec.Name)}
	if err := walkFields(rt, nil, "", v.isNestedStruct, func(f reflect.StructField, idx []int, prefix, tag string) error {
		return v.tagged(f, idx, prefix, tag, fail)
	}, fail); err != nil {
		return nil, err
	}
	for _, c := range spec.Columns {
		c.once = false // Insert-only has no meaning on a projection.
		if err := v.escape(c, fail); err != nil {
			return nil, err
		}
	}
	if len(v.cols) == 0 {
		return nil, fail("at least one column is required")
	}
	names := make([]string, len(v.cols))
	for i, c := range v.cols {
		names[i] = c.name
	}
	v.colList = strings.Join(names, ", ")
	return v, nil
}

func (v *View[T, S]) isNestedStruct(ft reflect.Type) bool {
	if ft.Kind() != reflect.Struct {
		return false
	}
	if ft == reflect.TypeFor[time.Time]() {
		return false
	}
	if scanner(reflect.PointerTo(ft)) {
		return false
	}
	v.reg.mu.RLock()
	_, hasType := v.reg.types[ft]
	_, hasZero := v.reg.zeros[ft]
	v.reg.mu.RUnlock()
	return !hasType && !hasZero
}

func (v *View[T, S]) tagged(f reflect.StructField, index []int, namePrefix, tag string, fail func(string, ...any) error) error {
	parts := strings.Split(tag, ",")
	rawName := parts[0]
	if rawName == "" {
		return fail("field %s: db tag has no column name", f.Name)
	}
	name := namePrefix + rawName
	options := map[string]bool{}
	for _, option := range parts[1:] {
		switch option {
		case "json", "zero", "array", "secret":
			options[option] = true
		default:
			return fail("column %s: option %s is not supported on a View", name, option)
		}
	}
	switch {
	case options["json"] && options["zero"]:
		return fail("column %s: option json cannot combine with zero", name)
	case options["array"] && options["json"]:
		return fail("column %s: option array cannot combine with json", name)
	case options["array"] && options["zero"]:
		return fail("column %s: option array cannot combine with zero", name)
	}
	wrap, isRaw, err := v.reg.resolveTarget(f.Type, options["json"], options["zero"], options["array"])
	if err != nil {
		return fail("column %s: %w", name, err)
	}
	field := fieldAccessor[T](reflect.TypeFor[T](), index)
	return v.add(column[T]{
		name:     name,
		secret:   options["secret"],
		field:    field,
		goType:   f.Type,
		nullable: isNullableGoType(f.Type) || options["zero"] || options["array"],
		target:   composeTarget(field, wrap, isRaw),
		wrap:     wrap,
		prefix:   namePrefix,
	}, fail)
}

// Cols returns the comma-separated select column list in struct field order.
func (v *View[T, S]) Cols() string { return v.colList }

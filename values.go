package tabula

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"reflect"
	"time"
	"unsafe"
)

func fieldOffset(rt reflect.Type, index []int) (uintptr, reflect.Type) {
	var offset uintptr
	cur := rt
	for _, i := range index {
		f := cur.Field(i)
		offset += f.Offset
		cur = f.Type
	}
	return offset, cur
}

func fieldAccessor[T any](rt reflect.Type, index []int) func(*T) any {
	offset, cur := fieldOffset(rt, index)
	switch cur {
	case reflect.TypeFor[int64]():
		return func(row *T) any { return (*int64)(unsafe.Add(unsafe.Pointer(row), offset)) }
	case reflect.TypeFor[int]():
		return func(row *T) any { return (*int)(unsafe.Add(unsafe.Pointer(row), offset)) }
	case reflect.TypeFor[int32]():
		return func(row *T) any { return (*int32)(unsafe.Add(unsafe.Pointer(row), offset)) }
	case reflect.TypeFor[string]():
		return func(row *T) any { return (*string)(unsafe.Add(unsafe.Pointer(row), offset)) }
	case reflect.TypeFor[bool]():
		return func(row *T) any { return (*bool)(unsafe.Add(unsafe.Pointer(row), offset)) }
	case reflect.TypeFor[float64]():
		return func(row *T) any { return (*float64)(unsafe.Add(unsafe.Pointer(row), offset)) }
	case reflect.TypeFor[time.Time]():
		return func(row *T) any { return (*time.Time)(unsafe.Add(unsafe.Pointer(row), offset)) }
	case reflect.TypeFor[*time.Time]():
		return func(row *T) any { return (**time.Time)(unsafe.Add(unsafe.Pointer(row), offset)) }
	case reflect.TypeFor[*string]():
		return func(row *T) any { return (**string)(unsafe.Add(unsafe.Pointer(row), offset)) }
	case reflect.TypeFor[*int64]():
		return func(row *T) any { return (**int64)(unsafe.Add(unsafe.Pointer(row), offset)) }
	case reflect.TypeFor[[]byte]():
		return func(row *T) any { return (*[]byte)(unsafe.Add(unsafe.Pointer(row), offset)) }
	case reflect.TypeFor[[]string]():
		return func(row *T) any { return (*[]string)(unsafe.Add(unsafe.Pointer(row), offset)) }
	default:
		ft := cur
		return func(row *T) any { return reflect.NewAt(ft, unsafe.Add(unsafe.Pointer(row), offset)).Interface() }
	}
}

var (
	scannerType = reflect.TypeFor[sql.Scanner]()
	valuerType  = reflect.TypeFor[driver.Valuer]()
	timeType    = reflect.TypeFor[time.Time]()
)

func zeroOf[V any](p any) any { return &ZeroValue[V]{p.(*V)} }
func raw(p any) any           { return p }

func (r *Registry[S]) Resolve(ft reflect.Type, jsonOption, zeroOption bool) (func(any) any, error) {
	wrap, _, err := r.resolveTarget(ft, jsonOption, zeroOption, false)
	return wrap, err
}

func composeTarget[T any](field func(*T) any, wrap func(any) any, isRaw bool) func(*T) any {
	if isRaw {
		return field
	}
	return func(row *T) any { return wrap(field(row)) }
}

func (r *Registry[S]) resolveTarget(ft reflect.Type, jsonOption, zeroOption, arrayOption bool) (func(any) any, bool, error) {
	targetWrap, _, isRaw, err := r.resolveColumnCodecs(ft, jsonOption, zeroOption, arrayOption)
	return targetWrap, isRaw, err
}

func (r *Registry[S]) resolveColumnCodecs(ft reflect.Type, jsonOption, zeroOption, arrayOption bool) (targetWrap, argWrap func(any) any, isRaw bool, err error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	switch {
	case arrayOption:
		if r.arrayColFn == nil {
			return nil, nil, false, fmt.Errorf("array option requires RegistryConfig.ArrayColumn for type %s", ft)
		}
		fn, err := r.arrayColFn(ft)
		return fn, fn, false, err
	case jsonOption:
		return JSON, JSON, false, nil
	case zeroOption:
		if wrap, ok := r.zeros[ft]; ok {
			return wrap, wrap, false, nil
		}
		return nil, nil, false, fmt.Errorf("zero option has no registered type %s", ft)
	}
	if wrap, ok := r.types[ft]; ok {
		return wrap, wrap, false, nil
	}
	if ft.Kind() == reflect.Pointer {
		if elemWrap, ok := r.types[ft.Elem()]; ok {
			return wrapPtrType(ft.Elem(), elemWrap), ptrRegisteredArgWrap(elemWrap), false, nil
		}
	}
	base := ft
	if base.Kind() == reflect.Pointer {
		base = base.Elem()
	}
	supported := scanner(reflect.PointerTo(base)) && reflect.PointerTo(base).Implements(valuerType)
	if !supported {
		switch base.Kind() {
		case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
			reflect.Float32, reflect.Float64, reflect.String:
			supported = true
		case reflect.Slice:
			supported = base.Elem().Kind() == reflect.Uint8
		case reflect.Struct:
			supported = base == timeType
		}
	}
	if !supported {
		return nil, nil, false, fmt.Errorf("unsupported Go type %s (implement sql.Scanner and driver.Valuer, or use json/zero)", ft)
	}
	if ft.Kind() == reflect.Pointer {
		return raw, rawPtrArgWrap(ft, base), true, nil
	}
	return raw, raw, true, nil
}

func ptrRegisteredArgWrap(elemWrap func(any) any) func(any) any {
	return func(p any) any {
		ptr := reflect.ValueOf(p).Elem()
		if ptr.IsNil() {
			return nil
		}
		return elemWrap(ptr.Interface())
	}
}

func rawPtrArgWrap(ft, base reflect.Type) func(any) any {
	if base.Implements(valuerType) {
		return func(p any) any {
			ptr := reflect.ValueOf(p).Elem()
			if ptr.IsNil() {
				return nil
			}
			return ptr.Elem().Interface()
		}
	}
	switch ft {
	case reflect.TypeFor[*string]():
		return func(p any) any {
			if v := *p.(**string); v != nil {
				return v
			}
			return nil
		}
	case reflect.TypeFor[*int64]():
		return func(p any) any {
			if v := *p.(**int64); v != nil {
				return v
			}
			return nil
		}
	case reflect.TypeFor[*time.Time]():
		return func(p any) any {
			if v := *p.(**time.Time); v != nil {
				return v
			}
			return nil
		}
	}
	return func(p any) any {
		ptr := reflect.ValueOf(p).Elem()
		if ptr.IsNil() {
			return nil
		}
		return ptr.Interface()
	}
}

type ptrTypeCodec struct {
	elem     reflect.Type
	elemWrap func(any) any
	dst      any
}

func wrapPtrType(elem reflect.Type, elemWrap func(any) any) func(any) any {
	return func(p any) any {
		return &ptrTypeCodec{elem: elem, elemWrap: elemWrap, dst: p}
	}
}

func (c *ptrTypeCodec) Scan(src any) error {
	dv := reflect.ValueOf(c.dst).Elem()
	if src == nil {
		dv.SetZero()
		return nil
	}
	v := reflect.New(c.elem)
	wrapped := c.elemWrap(v.Interface())
	sc, ok := wrapped.(sql.Scanner)
	if !ok {
		return fmt.Errorf("tabula: registered type %s wrapper %T does not implement sql.Scanner", c.elem, wrapped)
	}
	if err := sc.Scan(src); err != nil {
		return err
	}
	dv.Set(v)
	return nil
}

func (c *ptrTypeCodec) Value() (driver.Value, error) {
	ptr := reflect.ValueOf(c.dst).Elem()
	if ptr.IsNil() {
		return nil, nil
	}
	wrapped := c.elemWrap(ptr.Interface())
	if val, ok := wrapped.(driver.Valuer); ok {
		return val.Value()
	}
	return driver.DefaultParameterConverter.ConvertValue(wrapped)
}

func scanner(t reflect.Type) bool { return t != nil && t.Implements(scannerType) }

type JSONValue struct{ p any }

func JSON(p any) any { return &JSONValue{p} }

func (v *JSONValue) Scan(src any) error {
	reflect.ValueOf(v.p).Elem().SetZero()
	switch s := src.(type) {
	case nil:
		return nil
	case []byte:
		return json.Unmarshal(s, v.p)
	case string:
		return json.Unmarshal([]byte(s), v.p)
	}
	return fmt.Errorf("json column: unsupported %T", src)
}

func (v *JSONValue) Value() (driver.Value, error) {
	if e := reflect.ValueOf(v.p).Elem(); e.Kind() == reflect.Pointer && e.IsNil() {
		return nil, nil
	}
	b, err := json.Marshal(v.p)
	return string(b), err
}

type ZeroValue[V any] struct{ p *V }

func Zero[V any](p *V) any { return &ZeroValue[V]{p} }

func (v *ZeroValue[V]) Scan(src any) error {
	var n sql.Null[V]
	if err := n.Scan(src); err != nil {
		return err
	}
	*v.p = n.V
	return nil
}

func (v *ZeroValue[V]) Value() (driver.Value, error) {
	return driver.DefaultParameterConverter.ConvertValue(*v.p)
}

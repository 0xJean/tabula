package tabula

import (
	"database/sql/driver"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"time"

	"github.com/0xJean/tabula/internal/pgvalue"
	"github.com/0xJean/tabula/internal/planrt"
)

type RelationScope struct{ kind uint8 }

const (
	relationColumn uint8 = iota + 1
	relationRLS
	relationGlobal
)

func ByScopeColumn() RelationScope { return RelationScope{relationColumn} }

func ByRLS() RelationScope { return RelationScope{relationRLS} }

func Global() RelationScope { return RelationScope{relationGlobal} }

func (t *Table[T, K, S]) bindRelationScope(scope RelationScope) error {
	switch scope.kind {
	case 0:
		if t.scope >= 0 {
			scope = ByScopeColumn()
		}
	case relationColumn:
		if t.scope < 0 {
			return fmt.Errorf("ByScopeColumn requires a tagged scope column")
		}
	case relationGlobal:
		if t.scope >= 0 {
			return fmt.Errorf("Global conflicts with the tagged scope column")
		}
	case relationRLS:
	default:
		return fmt.Errorf("invalid relation scope")
	}
	t.relationScope = scope
	return nil
}

type PGType[V any] struct {
	_        [0]func(V)
	id       planrt.CatalogType
	nullable bool
}

func (t PGType[V]) PlanType(seal planrt.Seal) planrt.PGTypeInfo {
	if !seal.Valid() {
		panic("tabula: invalid internal bridge seal")
	}
	return planrt.PGTypeInfo{ID: t.id, Nullable: t.nullable}
}

func CatalogType[V any](schema, name string, encode func(V) any) PGType[V] {
	if !planrt.Ident(schema) || !planrt.Ident(name) {
		panic("tabula.CatalogType: invalid schema or type name")
	}
	typ := reflect.TypeFor[V]()
	nullable := encode != nil
	switch typ.Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		nullable = nullable || typ.NumMethod() > 0
	default:
		nullable = nullable || typ != reflect.TypeFor[time.Time]()
	}
	t := PGType[V]{id: planrt.CatalogType{Schema: schema, Name: name, GoType: typ}, nullable: nullable}
	if encode != nil {
		return t.WithEncoder(func(v V) (any, error) { return encode(v), nil })
	}
	return t
}

func (t PGType[V]) WithEncoder(encode func(V) (any, error)) PGType[V] {
	if t.id.GoType == nil || encode == nil {
		panic("tabula.PGType.WithEncoder: a declared type and an encoder are required")
	}
	t.id.Encoder = &planrt.InputEncoder{Encode: func(value any) (any, error) {
		if value == nil {
			var zero V
			return encode(zero)
		}
		return encode(value.(V))
	}}
	t.nullable = true
	return t
}

func ArrayOf[V any](element PGType[V]) PGType[[]V] {
	if element.id.GoType == nil || element.id.Element != nil {
		panic("tabula.ArrayOf: a declared scalar element type is required")
	}
	elem := element.id
	kind := planrt.CatalogType{
		Schema: element.id.Schema, GoType: reflect.TypeFor[[]V](),
		VarcharLength: element.id.VarcharLength, Element: &elem,
	}
	return PGType[[]V]{id: kind, nullable: true}
}

func ArrayOfNullable[V any](element PGType[V]) PGType[[]*V] {
	kind := ArrayOf(element).id
	kind.GoType = reflect.TypeFor[[]*V]()
	return PGType[[]*V]{id: kind, nullable: true}
}

func Varchar(n int) PGType[string] {
	if n < 1 || n > 10_485_760 {
		panic("tabula.Varchar: length must be between 1 and 10485760 characters")
	}
	t := CatalogType[string]("pg_catalog", "varchar", nil)
	t.id.VarcharLength = int32(n)
	return t
}

type TypeDefault struct {
	kind planrt.CatalogType
	typ  any
}

func (d TypeDefault) PlanDefault(seal planrt.Seal) planrt.DefaultType {
	if !seal.Valid() {
		panic("tabula: invalid internal bridge seal")
	}
	return planrt.DefaultType{Kind: d.kind, Typ: d.typ}
}

func TypeMapping[V any](kind PGType[V]) TypeDefault {
	return TypeDefault{kind: kind.id, typ: kind}
}

func registryTypeDefaults(defaults []TypeDefault) map[reflect.Type]TypeDefault {
	if len(defaults) == 0 {
		return nil
	}
	types := make(map[reflect.Type]TypeDefault, len(defaults))
	for _, d := range defaults {
		t := d.kind.GoType
		if t == nil {
			panic("tabula.NewRegistry: DefaultTypes requires declared PostgreSQL types")
		}
		if _, ok := types[t]; ok {
			panic(fmt.Sprintf("tabula.NewRegistry: duplicate default type for %s", t))
		}
		types[t] = d
	}
	return types
}

type network interface{ netip.Addr | netip.Prefix }
type networkValue[T network] struct {
	value    *T
	optional **T
}

func networkType(t reflect.Type) bool {
	return t == reflect.TypeFor[netip.Addr]() || t == reflect.TypeFor[netip.Prefix]()
}

func networkTypes() map[reflect.Type]func(any) any {
	return map[reflect.Type]func(any) any{
		reflect.TypeFor[netip.Addr]():    wrapNetwork[netip.Addr],
		reflect.TypeFor[*netip.Addr]():   wrapNetwork[netip.Addr],
		reflect.TypeFor[netip.Prefix]():  wrapNetwork[netip.Prefix],
		reflect.TypeFor[*netip.Prefix](): wrapNetwork[netip.Prefix],
	}
}

func wrapNetwork[T network](p any) any {
	if dst, ok := p.(*T); ok {
		return networkValue[T]{value: dst}
	}
	return networkValue[T]{optional: p.(**T)}
}

func (v networkValue[T]) Scan(src any) error {
	var result T
	if src != nil {
		var text string
		switch s := src.(type) {
		case string:
			text = s
		case []byte:
			text = string(s)
		default:
			return fmt.Errorf("tabula: cannot scan %T as a network address", src)
		}
		var prefix netip.Prefix
		var err error
		if strings.Contains(text, "/") {
			prefix, err = netip.ParsePrefix(text)
		} else {
			var addr netip.Addr
			addr, err = netip.ParseAddr(text)
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		if err != nil {
			return err
		}
		switch p := any(&result).(type) {
		case *netip.Prefix:
			*p = prefix
		case *netip.Addr:
			if prefix.Bits() != prefix.Addr().BitLen() {
				return fmt.Errorf("tabula: %s needs a netip.Prefix", prefix)
			}
			*p = prefix.Addr()
		}
	}
	if v.value != nil {
		*v.value = result
	} else if src == nil {
		*v.optional = nil
	} else {
		*v.optional = &result
	}
	return nil
}

func (v networkValue[T]) Value() (driver.Value, error) {
	p := v.value
	if v.optional != nil {
		p = *v.optional
	}
	if p == nil {
		return nil, nil
	}
	return pgvalue.Network(*p)
}

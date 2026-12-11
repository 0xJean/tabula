package planrt

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/0xJean/tabula/internal/pgstmt"
)

func Ident(s string) bool {
	if s == "" || len(s) > 63 || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func Quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func CatalogIdentifier(token pgstmt.Span) string {
	switch token.Kind {
	case pgstmt.Word:
		return token.Text
	case pgstmt.Quoted:
		return strings.ReplaceAll(token.Text[1:len(token.Text)-1], `""`, `"`)
	default:
		return ""
	}
}

func parseIdentSpan(token pgstmt.Span) (phys, sqlName string, ok bool) {
	switch token.Kind {
	case pgstmt.Word:
		if !Ident(token.Text) {
			return "", "", false
		}
		return token.Text, token.Text, true
	case pgstmt.Quoted:
		phys = strings.ReplaceAll(token.Text[1:len(token.Text)-1], `""`, `"`)
		if !Ident(phys) {
			return "", "", false
		}
		return phys, Quote(phys), true
	default:
		return "", "", false
	}
}

type PhysicalName struct{ Schema, Name string }

func ParseRelationName(text string) (PhysicalName, string, error) {
	tokens, err := pgstmt.ScanFragment(text)
	if err != nil {
		return PhysicalName{}, "", fmt.Errorf("tabula: invalid relation name")
	}
	switch len(tokens) {
	case 1:
		if tokens[0].Start != 0 || tokens[0].End != len(text) {
			return PhysicalName{}, "", fmt.Errorf("tabula: invalid relation name")
		}
		name, sqlName, ok := parseIdentSpan(tokens[0])
		if !ok {
			return PhysicalName{}, "", fmt.Errorf("tabula: invalid relation name")
		}
		return PhysicalName{Name: name}, sqlName, nil
	case 3:
		if tokens[1].Kind != pgstmt.Symbol || tokens[1].Text != "." ||
			tokens[0].Start != 0 || tokens[0].End != tokens[1].Start ||
			tokens[1].End != tokens[2].Start || tokens[2].End != len(text) {
			return PhysicalName{}, "", fmt.Errorf("tabula: invalid relation name")
		}
		schema, sqlSchema, ok1 := parseIdentSpan(tokens[0])
		name, sqlName, ok2 := parseIdentSpan(tokens[2])
		if !ok1 || !ok2 {
			return PhysicalName{}, "", fmt.Errorf("tabula: invalid relation name")
		}
		return PhysicalName{Schema: schema, Name: name}, sqlSchema + "." + sqlName, nil
	default:
		return PhysicalName{}, "", fmt.Errorf("tabula: invalid relation name")
	}
}

func ParseColumnName(text string) (phys, sqlName string, err error) {
	tokens, err := pgstmt.ScanFragment(text)
	if err != nil || len(tokens) != 1 || tokens[0].Start != 0 || tokens[0].End != len(text) {
		return "", "", fmt.Errorf("tabula: invalid column identifier")
	}
	phys, sqlName, ok := parseIdentSpan(tokens[0])
	if !ok {
		return "", "", fmt.Errorf("tabula: invalid column identifier")
	}
	return phys, sqlName, nil
}

func ParsePhysicalName(text string) (PhysicalName, error) {
	n, _, err := ParseRelationName(text)
	if err != nil || n.Schema == "" {
		return PhysicalName{}, fmt.Errorf("tabula: typed tables need a schema-qualified catalog name")
	}
	return n, nil
}

func (n PhysicalName) SQL() string { return Quote(n.Schema) + "." + Quote(n.Name) }

type InputEncoder struct{ Encode func(any) (any, error) }

type CatalogType struct {
	Schema, Name  string
	GoType        reflect.Type
	VarcharLength int32
	Element       *CatalogType
	Encoder       *InputEncoder
}

func (t CatalogType) Qualified() string {
	if t.Element != nil {
		return t.Element.Qualified() + "[]"
	}
	return Quote(t.Schema) + "." + Quote(t.Name)
}

func (t CatalogType) Cast(value string) string { return "CAST(" + value + " AS " + t.Qualified() + ")" }

func SameSQLType(a, b CatalogType) bool {
	if a.Element != nil || b.Element != nil {
		return a.Element != nil && b.Element != nil && SameSQLType(*a.Element, *b.Element)
	}
	return a.GoType != nil && b.GoType != nil && a.Schema == b.Schema && a.Name == b.Name
}

func (t CatalogType) CompatibleColumn(other CatalogType) bool {
	return SameSQLType(t, other) && (t.VarcharLength == 0 || other.VarcharLength == 0 || t.VarcharLength == other.VarcharLength)
}

func (t CatalogType) EncodeValue(value any) (any, error) {
	if t.Encoder != nil {
		encoded, err := t.Encoder.Encode(value)
		if err != nil {
			return nil, err
		}
		value = encoded
	}
	return t.Snapshot(value), nil
}

func (t CatalogType) EncodeScope(scope any) (any, error) {
	v := reflect.ValueOf(scope)
	if v.Kind() == reflect.Pointer && v.Type().Elem() == t.GoType {
		if v.IsNil() {
			return nil, nil
		}
		scope = v.Elem().Interface()
	}
	return t.EncodeValue(scope)
}

func (t CatalogType) Snapshot(value any) any {
	if t.Element == nil && (t.Schema != "pg_catalog" || t.Name != "bytea") {
		return value
	}
	v := reflect.ValueOf(value)
	if v.Kind() != reflect.Slice {
		return value
	}
	e := v.Type().Elem()
	if t.Element == nil && e.Kind() != reflect.Uint8 {
		return value
	}
	if v.IsNil() {
		if t.Element == nil {
			return nil
		}
		return value
	}
	clone := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
	reflect.Copy(clone, v)
	if e.Kind() == reflect.Pointer {
		for i := range clone.Len() {
			item := clone.Index(i)
			if item.IsNil() {
				continue
			}
			ptr := reflect.New(e.Elem())
			ptr.Elem().Set(item.Elem())
			if elem := ptr.Elem(); elem.Kind() == reflect.Slice && elem.Type().Elem().Kind() == reflect.Uint8 {
				elem.SetBytes(bytes.Clone(elem.Bytes()))
			}
			item.Set(ptr)
		}
	}
	if e.Kind() == reflect.Slice && e.Elem().Kind() == reflect.Uint8 {
		for i := range clone.Len() {
			raw := clone.Index(i)
			raw.SetBytes(bytes.Clone(raw.Bytes()))
		}
	}
	return clone.Interface()
}

type PhysicalColumn struct {
	Table PhysicalName
	Name  string
}

func (col PhysicalColumn) Record(types map[PhysicalColumn]CatalogType, kind CatalogType) error {
	if prior, ok := types[col]; ok {
		if !prior.CompatibleColumn(kind) {
			return fmt.Errorf("tabula: conflicting PostgreSQL types for %s.%s", col.Table.SQL(), Quote(col.Name))
		}
		if kind.VarcharLength == 0 {
			kind.VarcharLength = prior.VarcharLength
		}
	}
	types[col] = kind
	return nil
}

func (col PhysicalColumn) Snapshot(kind CatalogType) (relation, name, typ string, typeMod *int32) {
	relation, name, typ = col.Table.SQL(), col.Name, kind.Qualified()
	if kind.VarcharLength != 0 {
		mod := kind.VarcharLength + 4
		typeMod = &mod
	}
	return relation, name, typ, typeMod
}

package tabula

import (
	"fmt"
	"reflect"
	"strings"
)

func (c column[T]) selectSQL() string {
	if c.coalesceLit != "" {
		return "COALESCE(" + c.name + ", " + c.coalesceLit + ") AS " + c.name
	}
	return c.name
}

func (r *Registry[S]) coalesceZeroLiteral(ft reflect.Type, isArray bool) (string, error) {
	if ft == nil {
		return "", fmt.Errorf("coalesce requires a concrete Go type")
	}
	if isNullableGoType(ft) {
		return "", fmt.Errorf("coalesce is not allowed on nullable type %s", ft)
	}
	if ft == reflect.TypeFor[[]byte]() && !isArray {
		return "", fmt.Errorf("coalesce is not supported for Go type %s", ft)
	}
	r.mu.RLock()
	fam, hasFam := r.typeFamilies[ft]
	def, hasDef := r.defaultTypes[ft]
	r.mu.RUnlock()

	if hasFam {
		lit, ok := pgTypesCoalesceLiteral(fam)
		if !ok {
			return "", fmt.Errorf("coalesce is not supported for type %s with PostgreSQL family %v", ft, fam)
		}
		return lit, nil
	}
	if hasDef {
		lit, ok := pgTypesCoalesceLiteral([]string{def.kind.Qualified()})
		if !ok {
			return "", fmt.Errorf("coalesce is not supported for type %s with PostgreSQL type %s", ft, def.kind.Qualified())
		}
		return lit, nil
	}
	if isArray {
		if ft.Kind() != reflect.Slice {
			return "", fmt.Errorf("coalesce with array requires a slice type, got %s", ft)
		}
		return "'{}'", nil
	}
	switch ft.Kind() {
	case reflect.String:
		return "''", nil
	case reflect.Bool:
		return "false", nil
	default:
		if integer(ft) {
			return "0", nil
		}
		return "", fmt.Errorf("coalesce is not supported for Go type %s", ft)
	}
}

func pgTypesCoalesceLiteral(pgTypes []string) (string, bool) {
	if len(pgTypes) == 0 {
		return "", false
	}
	lit := ""
	for _, raw := range pgTypes {
		cur, ok := pgTypeCoalesceLiteral(raw)
		if !ok {
			return "", false
		}
		if lit == "" {
			lit = cur
		} else if lit != cur {
			return "", false
		}
	}
	return lit, lit != ""
}

func pgTypeCoalesceLiteral(raw string) (string, bool) {
	t := normalizeCoalescePGType(raw)
	if t == "" {
		return "", false
	}
	if strings.HasSuffix(t, "[]") || t == "array" {
		return "'{}'", true
	}
	switch t {
	case "text", "character varying", "varchar", "character", "char", "bpchar", "name", "citext":
		return "''", true
	case "boolean", "bool":
		return "false", true
	case "smallint", "int2", "integer", "int", "int4", "bigint", "int8",
		"numeric", "decimal", "real", "float4", "double precision", "float8",
		"smallserial", "serial", "bigserial":
		return "0", true
	default:
		return "", false
	}
}

func normalizeCoalescePGType(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	isArr := false
	for strings.HasSuffix(s, "[]") {
		isArr = true
		s = strings.TrimSpace(strings.TrimSuffix(s, "[]"))
	}
	if idx := strings.IndexByte(s, '('); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if isArr {
		return "array"
	}
	if schema, name, ok := strings.Cut(s, "."); ok {
		schema = strings.Trim(strings.TrimSpace(schema), `"`)
		name = strings.Trim(strings.TrimSpace(name), `"`)
		if !strings.EqualFold(schema, "pg_catalog") {
			return ""
		}
		s = name
	} else {
		s = strings.Trim(s, `"`)
	}
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

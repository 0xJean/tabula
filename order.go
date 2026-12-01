package tabula

import (
	"fmt"
	"maps"
	"strings"
)

// OrderSpec resolves caller-supplied sort field and direction against a fixed
// whitelist and returns a safe SQL ORDER BY expression for Listing.Order.
type OrderSpec struct {
	Columns          map[string]string
	DefaultColumn    string
	DefaultDirection string
	TieBreaker       string
	compiled         *compiledOrderSpec
}

type orderPair struct {
	asc  string
	desc string
}

type compiledOrderSpec struct {
	byKey      map[string]orderPair
	defaultCol orderPair
	defaultDir string
}

func formatOrder(column, direction, tieBreaker string) string {
	out := column + " " + direction
	if tieBreaker != "" && !sameLeadingColumn(column, tieBreaker) {
		out += ", " + tieBreaker
	}
	return out
}

// MustOrderSpec validates spec and returns an immutable copy. Any malformed
// specification panics at package initialization.
func MustOrderSpec(spec OrderSpec) OrderSpec {
	col := strings.TrimSpace(spec.DefaultColumn)
	if !safeOrderExpr(col) {
		panic(fmt.Sprintf("tabula.MustOrderSpec: invalid default column %q", spec.DefaultColumn))
	}
	dir := strings.ToUpper(strings.TrimSpace(spec.DefaultDirection))
	if dir == "" {
		dir = "DESC"
	}
	if dir != "ASC" && dir != "DESC" {
		panic(fmt.Sprintf("tabula.MustOrderSpec: invalid default direction %q", spec.DefaultDirection))
	}
	tie := strings.TrimSpace(spec.TieBreaker)
	if tie != "" && !safeOrderExpr(tie) {
		panic(fmt.Sprintf("tabula.MustOrderSpec: invalid tie-breaker %q", spec.TieBreaker))
	}
	cols := make(map[string]string, len(spec.Columns))
	byKey := make(map[string]orderPair, len(spec.Columns))
	for k, v := range spec.Columns {
		key, val := strings.TrimSpace(k), strings.TrimSpace(v)
		if key == "" || !safeOrderExpr(val) {
			panic(fmt.Sprintf("tabula.MustOrderSpec: invalid mapping %q -> %q", k, v))
		}
		cols[key] = val
		byKey[key] = orderPair{
			asc:  formatOrder(val, "ASC", tie),
			desc: formatOrder(val, "DESC", tie),
		}
	}
	return OrderSpec{
		Columns:          maps.Clone(cols),
		DefaultColumn:    col,
		DefaultDirection: dir,
		TieBreaker:       tie,
		compiled: &compiledOrderSpec{
			byKey: byKey,
			defaultCol: orderPair{
				asc:  formatOrder(col, "ASC", tie),
				desc: formatOrder(col, "DESC", tie),
			},
			defaultDir: dir,
		},
	}
}

// Resolve maps caller-provided sort key and direction to a safe SQL ORDER BY
// expression (without leading "ORDER BY").
func (s OrderSpec) Resolve(by, dir string) string {
	if c := s.compiled; c != nil {
		pair := c.defaultCol
		if by != "" {
			if p, ok := c.byKey[trimSpaceFast(by)]; ok {
				pair = p
			}
		}
		switch resolveDirFast(dir, c.defaultDir) {
		case "ASC":
			return pair.asc
		default:
			return pair.desc
		}
	}
	column := s.DefaultColumn
	if mapped, ok := s.Columns[trimSpaceFast(by)]; ok {
		column = mapped
	}
	defDir := s.DefaultDirection
	if defDir == "" {
		defDir = "DESC"
	}
	return formatOrder(column, resolveDirFast(dir, defDir), s.TieBreaker)
}

func trimSpaceFast(s string) string {
	if s == "" || (s[0] > ' ' && s[len(s)-1] > ' ') {
		return s
	}
	return strings.TrimSpace(s)
}

func resolveDirFast(dir, fallback string) string {
	d := trimSpaceFast(dir)
	switch len(d) {
	case 3:
		if (d[0]|0x20) == 'a' && (d[1]|0x20) == 's' && (d[2]|0x20) == 'c' {
			return "ASC"
		}
	case 4:
		if (d[0]|0x20) == 'd' && (d[1]|0x20) == 'e' && (d[2]|0x20) == 's' && (d[3]|0x20) == 'c' {
			return "DESC"
		}
	}
	return fallback
}

func sameLeadingColumn(primary, tieBreaker string) bool {
	lead, _, _ := strings.Cut(strings.TrimSpace(tieBreaker), " ")
	return strings.EqualFold(strings.TrimSpace(primary), lead)
}

func safeOrderExpr(expr string) bool {
	if expr == "" {
		return false
	}
	for term := range strings.SplitSeq(expr, ",") {
		fields := strings.Fields(term)
		if len(fields) == 0 || !safeOrderIdent(fields[0]) {
			return false
		}
		i := 1
		if i < len(fields) && (strings.EqualFold(fields[i], "ASC") || strings.EqualFold(fields[i], "DESC")) {
			i++
		}
		if i+1 < len(fields) && strings.EqualFold(fields[i], "NULLS") &&
			(strings.EqualFold(fields[i+1], "FIRST") || strings.EqualFold(fields[i+1], "LAST")) {
			i += 2
		}
		if i != len(fields) {
			return false
		}
	}
	return true
}

func safeOrderIdent(s string) bool {
	if s == "" {
		return false
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		for i := range len(p) {
			c := p[i]
			isLetter := c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
			if i == 0 && !isLetter {
				return false
			}
			if !isLetter && (c < '0' || c > '9') {
				return false
			}
		}
	}
	return true
}

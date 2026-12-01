package plan

import (
	"github.com/0xJean/tabula"
)

// Cast selects a closed PostgreSQL conversion. It never changes the Go input
// codec. Explicit targets must be unconstrained: use pgtype.Varchar() rather
// than pgtype.Varchar(n), so a cast cannot silently truncate a bound value.
func Cast[To, From any](target tabula.PGType[To], value Expr[From]) Expr[To] {
	n := scalarNode{syntax: scalarCast, name: "CAST", args: scalarArgs(value)}
	stability, ok := scalarCastSignature(typeID(value.kind), typeID(target))
	n.stability = stability
	if !ok || typeID(target).VarcharLength != 0 {
		n.err = scalarError("CAST", "a reviewed native conversion to an unconstrained catalog type (remove target modifiers)", n.args)
	}
	return scalarResult(target, n)
}

func scalarCastSignature(from, to catalogType) (expressionStability, bool) {
	if !reviewedType(from) || !reviewedType(to) {
		return expressionImmutable, false
	}
	if sameSQLType(from, to) {
		return expressionImmutable, true
	}
	if from.Element != nil && to.Element != nil {
		return scalarCastSignature(*from.Element, *to.Element)
	}
	if from.Element != nil || to.Element != nil {
		// Array I/O depends on element formatting and session settings.
		return expressionStable, nativeType(from, "text") || nativeType(to, "text")
	}
	if numericScalar(from) && numericScalar(to) {
		return expressionImmutable, true
	}
	text := func(t catalogType) bool { return nativeType(t, "text", "varchar", "bpchar") }
	if text(from) && text(to) {
		return expressionImmutable, true
	}
	if text(from) || text(to) {
		other := from
		if text(from) {
			other = to
		}
		if nativeType(other, "date", "time", "timetz", "timestamp", "timestamptz", "interval", "float4", "float8", "bytea") {
			return expressionStable, true
		}
		return expressionImmutable, true
	}
	if nativeType(from, "json", "jsonb") && nativeType(to, "json", "jsonb") {
		return expressionImmutable, true
	}
	switch from.Name + "/" + to.Name {
	case "date/timestamp", "timestamp/date", "timestamp/time", "interval/time", "time/interval", "timetz/time":
		return expressionImmutable, true
	case "date/timestamptz", "timestamp/timestamptz", "timestamptz/timestamp", "timestamptz/date", "timestamptz/time", "timestamptz/timetz", "time/timetz":
		return expressionStable, true
	}
	return expressionImmutable, false
}

func numericScalar(t catalogType) bool {
	return nativeType(t, "int2", "int4", "int8", "numeric", "float4", "float8")
}

func scalarCastFunctions(from, to catalogType) []string {
	if sameSQLType(from, to) {
		return nil
	}
	if from.Element != nil && to.Element != nil {
		return scalarCastFunctions(*from.Element, *to.Element)
	}
	if fn, ok := scalarNativeCasts[from.Name+"/"+to.Name]; ok && from.Element == nil && to.Element == nil {
		if fn == "" {
			return nil
		}
		return []string{fn}
	}
	source, target := from.Name, to.Name
	if from.Element != nil {
		source = "array"
	}
	if to.Element != nil {
		target = "array"
	}
	return []string{scalarTypeIO[source][1], scalarTypeIO[target][0]}
}

// Native casts with a pg_cast entry. An empty identity is a binary relabel.
// Reviewed pairs without an entry use CoerceViaIO and require both I/O grants.
var scalarNativeCasts = map[string]string{
	"bool/bpchar":           "pg_catalog.text(bool)",
	"bool/int4":             "pg_catalog.int4(bool)",
	"bool/text":             "pg_catalog.text(bool)",
	"bool/varchar":          "pg_catalog.text(bool)",
	"bpchar/name":           "pg_catalog.name(bpchar)",
	"bpchar/text":           "pg_catalog.text(bpchar)",
	"bpchar/varchar":        "pg_catalog.text(bpchar)",
	"cidr/bpchar":           "pg_catalog.text(inet)",
	"cidr/inet":             "",
	"cidr/text":             "pg_catalog.text(inet)",
	"cidr/varchar":          "pg_catalog.text(inet)",
	"date/timestamp":        "pg_catalog.timestamp(date)",
	"date/timestamptz":      "pg_catalog.timestamptz(date)",
	"float4/float8":         "pg_catalog.float8(float4)",
	"float4/int2":           "pg_catalog.int2(float4)",
	"float4/int4":           "pg_catalog.int4(float4)",
	"float4/int8":           "pg_catalog.int8(float4)",
	"float4/numeric":        "pg_catalog.numeric(float4)",
	"float8/float4":         "pg_catalog.float4(float8)",
	"float8/int2":           "pg_catalog.int2(float8)",
	"float8/int4":           "pg_catalog.int4(float8)",
	"float8/int8":           "pg_catalog.int8(float8)",
	"float8/numeric":        "pg_catalog.numeric(float8)",
	"inet/bpchar":           "pg_catalog.text(inet)",
	"inet/cidr":             "pg_catalog.cidr(inet)",
	"inet/text":             "pg_catalog.text(inet)",
	"inet/varchar":          "pg_catalog.text(inet)",
	"int2/float4":           "pg_catalog.float4(int2)",
	"int2/float8":           "pg_catalog.float8(int2)",
	"int2/int4":             "pg_catalog.int4(int2)",
	"int2/int8":             "pg_catalog.int8(int2)",
	"int2/numeric":          "pg_catalog.numeric(int2)",
	"int2/oid":              "pg_catalog.int4(int2)",
	"int4/bool":             "pg_catalog.bool(int4)",
	"int4/float4":           "pg_catalog.float4(int4)",
	"int4/float8":           "pg_catalog.float8(int4)",
	"int4/int2":             "pg_catalog.int2(int4)",
	"int4/int8":             "pg_catalog.int8(int4)",
	"int4/numeric":          "pg_catalog.numeric(int4)",
	"int4/oid":              "",
	"int8/float4":           "pg_catalog.float4(int8)",
	"int8/float8":           "pg_catalog.float8(int8)",
	"int8/int2":             "pg_catalog.int2(int8)",
	"int8/int4":             "pg_catalog.int4(int8)",
	"int8/numeric":          "pg_catalog.numeric(int8)",
	"int8/oid":              "pg_catalog.oid(int8)",
	"interval/time":         "pg_catalog.time(interval)",
	"jsonb/bool":            "pg_catalog.bool(jsonb)",
	"jsonb/float4":          "pg_catalog.float4(jsonb)",
	"jsonb/float8":          "pg_catalog.float8(jsonb)",
	"jsonb/int2":            "pg_catalog.int2(jsonb)",
	"jsonb/int4":            "pg_catalog.int4(jsonb)",
	"jsonb/int8":            "pg_catalog.int8(jsonb)",
	"jsonb/numeric":         "pg_catalog.numeric(jsonb)",
	"name/bpchar":           "pg_catalog.bpchar(name)",
	"name/text":             "pg_catalog.text(name)",
	"name/varchar":          "pg_catalog.varchar(name)",
	"numeric/float4":        "pg_catalog.float4(numeric)",
	"numeric/float8":        "pg_catalog.float8(numeric)",
	"numeric/int2":          "pg_catalog.int2(numeric)",
	"numeric/int4":          "pg_catalog.int4(numeric)",
	"numeric/int8":          "pg_catalog.int8(numeric)",
	"oid/int4":              "",
	"oid/int8":              "pg_catalog.int8(oid)",
	"text/bpchar":           "",
	"text/name":             "pg_catalog.name(text)",
	"text/varchar":          "",
	"time/interval":         "pg_catalog.interval(time)",
	"time/timetz":           "pg_catalog.timetz(time)",
	"timestamp/date":        "pg_catalog.date(timestamp)",
	"timestamp/time":        "pg_catalog.time(timestamp)",
	"timestamp/timestamptz": "pg_catalog.timestamptz(timestamp)",
	"timestamptz/date":      "pg_catalog.date(timestamptz)",
	"timestamptz/time":      "pg_catalog.time(timestamptz)",
	"timestamptz/timestamp": "pg_catalog.timestamp(timestamptz)",
	"timestamptz/timetz":    "pg_catalog.timetz(timestamptz)",
	"timetz/time":           "pg_catalog.time(timetz)",
	"varchar/bpchar":        "",
	"varchar/name":          "pg_catalog.name(varchar)",
	"varchar/text":          "",
}

var scalarTypeIO = map[string][2]string{
	"array":       {"pg_catalog.array_in(cstring,oid,int4)", "pg_catalog.array_out(anyarray)"},
	"bool":        {"pg_catalog.boolin(cstring)", "pg_catalog.boolout(bool)"},
	"bpchar":      {"pg_catalog.bpcharin(cstring,oid,int4)", "pg_catalog.bpcharout(bpchar)"},
	"bytea":       {"pg_catalog.byteain(cstring)", "pg_catalog.byteaout(bytea)"},
	"cidr":        {"pg_catalog.cidr_in(cstring)", "pg_catalog.cidr_out(cidr)"},
	"date":        {"pg_catalog.date_in(cstring)", "pg_catalog.date_out(date)"},
	"float4":      {"pg_catalog.float4in(cstring)", "pg_catalog.float4out(float4)"},
	"float8":      {"pg_catalog.float8in(cstring)", "pg_catalog.float8out(float8)"},
	"inet":        {"pg_catalog.inet_in(cstring)", "pg_catalog.inet_out(inet)"},
	"int2":        {"pg_catalog.int2in(cstring)", "pg_catalog.int2out(int2)"},
	"int4":        {"pg_catalog.int4in(cstring)", "pg_catalog.int4out(int4)"},
	"int8":        {"pg_catalog.int8in(cstring)", "pg_catalog.int8out(int8)"},
	"interval":    {"pg_catalog.interval_in(cstring,oid,int4)", "pg_catalog.interval_out(interval)"},
	"json":        {"pg_catalog.json_in(cstring)", "pg_catalog.json_out(json)"},
	"jsonb":       {"pg_catalog.jsonb_in(cstring)", "pg_catalog.jsonb_out(jsonb)"},
	"name":        {"pg_catalog.namein(cstring)", "pg_catalog.nameout(name)"},
	"numeric":     {"pg_catalog.numeric_in(cstring,oid,int4)", "pg_catalog.numeric_out(numeric)"},
	"oid":         {"pg_catalog.oidin(cstring)", "pg_catalog.oidout(oid)"},
	"text":        {"pg_catalog.textin(cstring)", "pg_catalog.textout(text)"},
	"time":        {"pg_catalog.time_in(cstring,oid,int4)", "pg_catalog.time_out(time)"},
	"timestamp":   {"pg_catalog.timestamp_in(cstring,oid,int4)", "pg_catalog.timestamp_out(timestamp)"},
	"timestamptz": {"pg_catalog.timestamptz_in(cstring,oid,int4)", "pg_catalog.timestamptz_out(timestamptz)"},
	"timetz":      {"pg_catalog.timetz_in(cstring,oid,int4)", "pg_catalog.timetz_out(timetz)"},
	"uuid":        {"pg_catalog.uuid_in(cstring)", "pg_catalog.uuid_out(uuid)"},
	"varchar":     {"pg_catalog.varcharin(cstring,oid,int4)", "pg_catalog.varcharout(varchar)"},
}

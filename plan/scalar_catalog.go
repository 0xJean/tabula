package plan

import (
	"slices"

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
		return expressionStable, nativeType(from, "text") || nativeType(to, "text")
	}
	if numericScalar(from) && numericScalar(to) {
		return expressionImmutable, true
	}
	isText := func(t catalogType) bool { return nativeType(t, "text", "varchar", "bpchar") }
	if isText(from) && isText(to) {
		return expressionImmutable, true
	}
	if isText(from) || isText(to) {
		other := from
		if isText(from) {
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
	if from.Element == nil && to.Element == nil {
		if fn, ok := nativeCastFunction(from.Name, to.Name); ok {
			if fn == "" {
				return nil
			}
			return []string{fn}
		}
	}
	source, target := from.Name, to.Name
	if from.Element != nil {
		source = "array"
	}
	if to.Element != nil {
		target = "array"
	}
	return []string{typeIOFunc(source, false), typeIOFunc(target, true)}
}

func nativeCastFunction(from, to string) (string, bool) {
	// Binary relabels (no pg_proc function call).
	switch from + "/" + to {
	case "cidr/inet", "int4/oid", "oid/int4", "text/bpchar", "text/varchar", "varchar/bpchar", "varchar/text":
		return "", true
	}
	// Regular numeric, jsonb->scalar, name->text, and temporal casts: pg_catalog.<to>(<from>).
	isNum := func(s string) bool {
		return slices.Contains([]string{"int2", "int4", "int8", "float4", "float8", "numeric"}, s)
	}
	if isNum(from) && isNum(to) && from != to {
		return "pg_catalog." + to + "(" + from + ")", true
	}
	if from == "jsonb" && (to == "bool" || isNum(to)) {
		return "pg_catalog." + to + "(jsonb)", true
	}
	if from == "name" && (to == "bpchar" || to == "text" || to == "varchar") {
		return "pg_catalog." + to + "(name)", true
	}
	switch from + "/" + to {
	case "date/timestamp", "date/timestamptz", "interval/time", "time/interval", "time/timetz",
		"timestamp/date", "timestamp/time", "timestamp/timestamptz",
		"timestamptz/date", "timestamptz/time", "timestamptz/timestamp", "timestamptz/timetz",
		"timetz/time", "bool/int4", "int4/bool", "int8/oid", "oid/int8", "inet/cidr",
		"bpchar/name", "text/name", "varchar/name":
		return "pg_catalog." + to + "(" + from + ")", true
	case "bool/bpchar", "bool/text", "bool/varchar":
		return "pg_catalog.text(bool)", true
	case "bpchar/text", "bpchar/varchar":
		return "pg_catalog.text(bpchar)", true
	case "cidr/bpchar", "cidr/text", "cidr/varchar", "inet/bpchar", "inet/text", "inet/varchar":
		return "pg_catalog.text(inet)", true
	case "int2/oid":
		return "pg_catalog.int4(int2)", true
	}
	return "", false
}

func typeIOFunc(name string, in bool) string {
	noSep := slices.Contains([]string{"bool", "bpchar", "bytea", "float4", "float8", "int2", "int4", "int8", "name", "oid", "text", "varchar"}, name)
	sep := "_"
	if noSep {
		sep = ""
	}
	if in {
		if slices.Contains([]string{"array", "bpchar", "interval", "numeric", "time", "timestamp", "timestamptz", "timetz", "varchar"}, name) {
			return "pg_catalog." + name + sep + "in(cstring,oid,int4)"
		}
		return "pg_catalog." + name + sep + "in(cstring)"
	}
	arg := name
	if name == "array" {
		arg = "anyarray"
	}
	return "pg_catalog." + name + sep + "out(" + arg + ")"
}

func scalarOperatorFunction(op string, a, b catalogType) string {
	left, right := a.Name, b.Name
	if a.Element != nil && b.Element != nil {
		left, right = "anyarray", "anyarray"
		if op == "||" {
			left, right = "anycompatiblearray", "anycompatiblearray"
		}
	} else if b.Element != nil && nativeType(*b.Element, "text") {
		right = "text[]"
	}
	if left == "varchar" {
		left = "text"
	}
	if right == "varchar" {
		right = "text"
	}
	if left == "cidr" {
		left = "inet"
	}
	if right == "cidr" {
		right = "inet"
	}
	return resolveScalarOperator(left, op, right)
}

func resolveScalarOperator(left, op, right string) string {
	if word, ok := arithCompWord[op]; ok {
		if isIntType(left) && isIntType(right) {
			stem := left
			if left != right {
				stem = "int" + left[3:] + right[3:]
			}
			return "pg_catalog." + stem + word + "(" + left + "," + right + ")"
		}
		if (left == "float4" || left == "float8") && (right == "float4" || right == "float8") {
			stem := left
			if left != right {
				stem = "float" + left[5:] + right[5:]
			}
			return "pg_catalog." + stem + word + "(" + left + "," + right + ")"
		}
	}
	if op == "=" || op == "<>" {
		word := "eq"
		if op == "<>" {
			word = "ne"
		}
		if left == right {
			switch left {
			case "bool", "bpchar", "bytea", "oid", "text":
				return "pg_catalog." + left + word + "(" + left + "," + left + ")"
			case "date", "interval", "jsonb", "numeric", "time", "timestamp", "timestamptz", "timetz", "uuid":
				return "pg_catalog." + left + "_" + word + "(" + left + "," + left + ")"
			case "inet":
				return "pg_catalog.network_" + word + "(inet,inet)"
			case "anyarray":
				return "pg_catalog.array_" + word + "(anyarray,anyarray)"
			}
		}
		isDateTS := func(s string) bool { return s == "date" || s == "timestamp" || s == "timestamptz" }
		if isDateTS(left) && isDateTS(right) {
			return "pg_catalog." + left + "_" + word + "_" + right + "(" + left + "," + right + ")"
		}
	}
	if (left == "text" || left == "bpchar") && right == "text" {
		switch op {
		case "~":
			return "pg_catalog." + left + "regexeq(" + left + ",text)"
		case "~*":
			return "pg_catalog." + left + "icregexeq(" + left + ",text)"
		case "!~":
			return "pg_catalog." + left + "regexne(" + left + ",text)"
		case "!~*":
			return "pg_catalog." + left + "icregexne(" + left + ",text)"
		}
	}
	return scalarOperatorExtras[left+"/"+op+"/"+right]
}

func isIntType(s string) bool { return s == "int2" || s == "int4" || s == "int8" }

var arithCompWord = map[string]string{
	"+": "pl", "-": "mi", "*": "mul", "/": "div", "=": "eq", "<>": "ne",
}

var scalarOperatorExtras = map[string]string{
	"anyarray/&&/anyarray":                     "pg_catalog.arrayoverlap(anyarray,anyarray)",
	"anyarray/<@/anyarray":                     "pg_catalog.arraycontained(anyarray,anyarray)",
	"anyarray/@>/anyarray":                     "pg_catalog.arraycontains(anyarray,anyarray)",
	"anycompatiblearray/||/anycompatiblearray": "pg_catalog.array_cat(anycompatiblearray,anycompatiblearray)",
	"bytea/||/bytea":                           "pg_catalog.byteacat(bytea,bytea)",
	"text/||/text":                             "pg_catalog.textcat(text,text)",
	"date/-/date":                              "pg_catalog.date_mi(date,date)",
	"date/+/int4":                              "pg_catalog.date_pli(date,int4)",
	"date/-/int4":                              "pg_catalog.date_mii(date,int4)",
	"date/+/interval":                          "pg_catalog.date_pl_interval(date,interval)",
	"date/-/interval":                          "pg_catalog.date_mi_interval(date,interval)",
	"date/+/time":                              "pg_catalog.datetime_pl(date,time)",
	"date/+/timetz":                            "pg_catalog.datetimetz_pl(date,timetz)",
	"float8/*/interval":                        "pg_catalog.mul_d_interval(float8,interval)",
	"inet/&&/inet":                             "pg_catalog.network_overlap(inet,inet)",
	"inet/-/inet":                              "pg_catalog.inetmi(inet,inet)",
	"inet/+/int8":                              "pg_catalog.inetpl(inet,int8)",
	"inet/-/int8":                              "pg_catalog.inetmi_int8(inet,int8)",
	"int4/+/date":                              "pg_catalog.integer_pl_date(int4,date)",
	"int8/+/inet":                              "pg_catalog.int8pl_inet(int8,inet)",
	"interval/+/date":                          "pg_catalog.interval_pl_date(interval,date)",
	"interval/*/float8":                        "pg_catalog.interval_mul(interval,float8)",
	"interval///float8":                        "pg_catalog.interval_div(interval,float8)",
	"interval/+/interval":                      "pg_catalog.interval_pl(interval,interval)",
	"interval/-/interval":                      "pg_catalog.interval_mi(interval,interval)",
	"interval/+/time":                          "pg_catalog.interval_pl_time(interval,time)",
	"interval/+/timestamp":                     "pg_catalog.interval_pl_timestamp(interval,timestamp)",
	"interval/+/timestamptz":                   "pg_catalog.interval_pl_timestamptz(interval,timestamptz)",
	"interval/+/timetz":                        "pg_catalog.interval_pl_timetz(interval,timetz)",
	"json/#>/text[]":                           "pg_catalog.json_extract_path(json,text[])",
	"json/#>>/text[]":                          "pg_catalog.json_extract_path_text(json,text[])",
	"json/->/int4":                             "pg_catalog.json_array_element(json,int4)",
	"json/->>/int4":                            "pg_catalog.json_array_element_text(json,int4)",
	"json/->/text":                             "pg_catalog.json_object_field(json,text)",
	"json/->>/text":                            "pg_catalog.json_object_field_text(json,text)",
	"jsonb/#-/text[]":                          "pg_catalog.jsonb_delete_path(jsonb,text[])",
	"jsonb/#>/text[]":                          "pg_catalog.jsonb_extract_path(jsonb,text[])",
	"jsonb/#>>/text[]":                         "pg_catalog.jsonb_extract_path_text(jsonb,text[])",
	"jsonb/-/text[]":                           "pg_catalog.jsonb_delete(jsonb,text[])",
	"jsonb/-/int4":                             "pg_catalog.jsonb_delete(jsonb,int4)",
	"jsonb/->/int4":                            "pg_catalog.jsonb_array_element(jsonb,int4)",
	"jsonb/->>/int4":                           "pg_catalog.jsonb_array_element_text(jsonb,int4)",
	"jsonb/<@/jsonb":                           "pg_catalog.jsonb_contained(jsonb,jsonb)",
	"jsonb/@>/jsonb":                           "pg_catalog.jsonb_contains(jsonb,jsonb)",
	"jsonb/||/jsonb":                           "pg_catalog.jsonb_concat(jsonb,jsonb)",
	"jsonb/-/text":                             "pg_catalog.jsonb_delete(jsonb,text)",
	"jsonb/->/text":                            "pg_catalog.jsonb_object_field(jsonb,text)",
	"jsonb/->>/text":                           "pg_catalog.jsonb_object_field_text(jsonb,text)",
	"jsonb/?/text":                             "pg_catalog.jsonb_exists(jsonb,text)",
	"numeric/*/numeric":                        "pg_catalog.numeric_mul(numeric,numeric)",
	"numeric/+/numeric":                        "pg_catalog.numeric_add(numeric,numeric)",
	"numeric/-/numeric":                        "pg_catalog.numeric_sub(numeric,numeric)",
	"numeric///numeric":                        "pg_catalog.numeric_div(numeric,numeric)",
	"time/+/date":                              "pg_catalog.timedate_pl(time,date)",
	"time/+/interval":                          "pg_catalog.time_pl_interval(time,interval)",
	"time/-/interval":                          "pg_catalog.time_mi_interval(time,interval)",
	"time/-/time":                              "pg_catalog.time_mi_time(time,time)",
	"timestamp/+/interval":                     "pg_catalog.timestamp_pl_interval(timestamp,interval)",
	"timestamp/-/interval":                     "pg_catalog.timestamp_mi_interval(timestamp,interval)",
	"timestamp/-/timestamp":                    "pg_catalog.timestamp_mi(timestamp,timestamp)",
	"timestamptz/+/interval":                   "pg_catalog.timestamptz_pl_interval(timestamptz,interval)",
	"timestamptz/-/interval":                   "pg_catalog.timestamptz_mi_interval(timestamptz,interval)",
	"timestamptz/-/timestamptz":                "pg_catalog.timestamptz_mi(timestamptz,timestamptz)",
	"timetz/+/date":                            "pg_catalog.timetzdate_pl(timetz,date)",
	"timetz/+/interval":                        "pg_catalog.timetz_pl_interval(timetz,interval)",
	"timetz/-/interval":                        "pg_catalog.timetz_mi_interval(timetz,interval)",
}

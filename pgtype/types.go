package pgtype

import (
	"net/netip"
	"time"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/internal/pgvalue"
)

func catalog[V any](name string) tabula.PGType[V] {
	return tabula.CatalogType[V]("pg_catalog", name, nil)
}

func Bool() tabula.PGType[bool] { return catalog[bool]("bool") }

func Int2() tabula.PGType[int16] { return catalog[int16]("int2") }

func Int4() tabula.PGType[int32] { return catalog[int32]("int4") }

func Int8() tabula.PGType[int64] { return catalog[int64]("int8") }

func Float4() tabula.PGType[float32] { return catalog[float32]("float4") }

func Float8() tabula.PGType[float64] { return catalog[float64]("float8") }

func OID() tabula.PGType[uint32] { return catalog[uint32]("oid") }

func Text() tabula.PGType[string] { return catalog[string]("text") }

func BPChar() tabula.PGType[string] { return catalog[string]("bpchar") }

func Bytea() tabula.PGType[[]byte] { return catalog[[]byte]("bytea") }

func Varchar(length ...int) tabula.PGType[string] {
	switch len(length) {
	case 0:
		return catalog[string]("varchar")
	case 1:
		return tabula.Varchar(length[0])
	default:
		panic("pgtype.Varchar: expected zero or one length")
	}
}

func UUID[V any]() tabula.PGType[V] { return catalog[V]("uuid") }

func Numeric[V any]() tabula.PGType[V] { return catalog[V]("numeric") }

func Date() tabula.PGType[time.Time] { return catalog[time.Time]("date") }

func Timestamp() tabula.PGType[time.Time] { return catalog[time.Time]("timestamp") }

func Timestamptz() tabula.PGType[time.Time] { return catalog[time.Time]("timestamptz") }

func Time() tabula.PGType[string] { return catalog[string]("time") }

func Timetz() tabula.PGType[string] { return catalog[string]("timetz") }

func Interval() tabula.PGType[string] { return catalog[string]("interval") }

func Inet() tabula.PGType[netip.Addr] {
	return catalog[netip.Addr]("inet").WithEncoder(pgvalue.Network[netip.Addr])
}

func InetPrefix() tabula.PGType[netip.Prefix] {
	return catalog[netip.Prefix]("inet").WithEncoder(pgvalue.Network[netip.Prefix])
}

func CIDR() tabula.PGType[netip.Prefix] {
	return catalog[netip.Prefix]("cidr").WithEncoder(pgvalue.Network[netip.Prefix])
}

func ArrayOf[V any](element tabula.PGType[V]) tabula.PGType[[]V] { return tabula.ArrayOf(element) }

func ArrayOfNullable[V any](element tabula.PGType[V]) tabula.PGType[[]*V] {
	return tabula.ArrayOfNullable(element)
}

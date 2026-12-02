package planrt

import (
	"context"
	"reflect"
)

type PGTypeInfo struct {
	ID       CatalogType
	Nullable bool
}

type DefaultType struct {
	Kind CatalogType
	Typ  any
}

type Meta struct {
	Key    string
	Quiet  bool
	Secret bool
}

type ColumnRole uint8

const (
	RolePlain ColumnRole = iota
	RoleKey
	RoleScope
	RoleDeleted
	RoleVersion
)

func (r ColumnRole) String() string {
	switch r {
	case RoleKey:
		return "key"
	case RoleScope:
		return "scope"
	case RoleDeleted:
		return "deleted"
	case RoleVersion:
		return "version"
	default:
		return ""
	}
}

type DeleteKind uint8

const (
	DeleteNone DeleteKind = iota
	DeleteTimestamp
	DeleteBool
	DeleteStatus
)

type DeleteInfo struct {
	Kind       DeleteKind
	DeletedVal reflect.Value
	AliveVal   reflect.Value
}

type Column[T any] struct {
	Name            string
	Role            ColumnRole
	Once            bool
	Secret          bool
	Updatable       bool
	GoType          reflect.Type
	Nullable        bool
	NeedsColumnType bool
	Target          func(*T) any
	Field           func(*T) any
}

type ShapeRegistration struct {
	Compiled *CompiledShape
	Shape    any
	Columns  map[PhysicalColumn]CatalogType
	Check    func(issuer *Issuer) error
}

type Owner[T, S any] struct {
	Issuer         *Issuer
	Entry          *EntryID
	Name           string
	Columns        []Column[T]
	ByName         map[string]int
	HasScopeID     bool
	DefaultTypes   map[reflect.Type]DefaultType
	RegisterShapes func(plan string, shapes []ShapeRegistration) error
	StatementMeta  func(key string, opts any) Meta
	CheckSession   func(s any) error
	EligibleOwner  func(s any) bool
	EncodeScope    func(s any, scopeType CatalogType) (any, error)
	AdaptArray     func(slice any) any
	Authorize      func(s any, shape *CompiledShape, method uint8, args []any, secret []bool, quiet, allSecret, scoped bool) (any, error)
	ValidateAuth   func(s any, shape *CompiledShape, method uint8, scoped bool) error
	Run            func(ctx context.Context, s any, action string, meta Meta, call any, execute func(context.Context) (int64, error)) (int64, error)
	FillAddrs      func(dst []any, row *T) []any
	Addrs          func(row *T) []any
}

type Table[T, S any] struct {
	*Owner[T, S]
	RelationScopeKind uint8
	WriteMode         uint8
	ReadOnly          bool
	AllowDelete       bool
	ScopeIdx          int
	DeletedIdx        int
	VersionIdx        int
	Delete            DeleteInfo
	AllowsUpdate      func(string) bool
}

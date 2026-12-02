package tabula

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0xJean/tabula/internal/planrt"
)

type Session[S any] interface {
	Scope() S
	Unscoped() bool
	Exec(ctx context.Context, query string, args ...any) (int64, error)
	Scan(ctx context.Context, query string, args []any, dest ...any) error
	Returning(ctx context.Context, query string, args []any, dest ...any) error
	Each(ctx context.Context, query string, args []any, decode func(func(...any) error) error) error
}

type ErrorPolicy struct {
	Classify    func(ctx context.Context, err error) error
	Sanitize    func(err error) string
	Conflict    error
	OnceChanged error
	NotDeleted  error
	RowCount    error
}

type RegistryConfig[S any] struct {
	Prefix              string
	ScopeID             func(S) any
	ScopeWrap           func(*S) any
	ScopeLog            func(S) string
	ArrayArg            func(any) any
	ArrayColumn         func(reflect.Type) (func(any) any, error)
	Errors              ErrorPolicy
	Log                 LogConfig
	Tracer              Tracer
	RawErrorDiagnostics bool
	Metrics             Metrics
	SessionKey          SessionKey
	RequireSealed       bool
	Deny                Capability
	DefaultTypes        []TypeDefault
	TypeFamilies        []TypeFamily
	SessionGuard        SessionGuardConfig
}

type Registry[S any] struct {
	statementIssuer     *planrt.Issuer
	prefix              string
	scopeType           reflect.Type
	scopeID             func(S) any
	scopeLog            func(S) string
	arrayArgFn          func(any) any
	arrayColFn          func(reflect.Type) (func(any) any, error)
	defaultTypes        map[reflect.Type]TypeDefault
	sessionGuard        func(string) error
	errors              ErrorPolicy
	log                 *logState
	tracer              Tracer
	rawErrorDiagnostics bool
	metrics             Metrics
	requireSealed       bool
	sessionToken        atomic.Pointer[sessionToken]
	deny                Capability

	mu           sync.RWMutex
	types        map[reflect.Type]func(any) any
	zeros        map[reflect.Type]func(any) any
	typeFamilies map[reflect.Type][]string
	defs         []*registration
	views        []*registration
	typedColumns map[planrt.PhysicalColumn]planrt.CatalogType
}

func NewRegistry[S any](cfg RegistryConfig[S]) *Registry[S] {
	prefix := cfg.Prefix
	if prefix == "" {
		prefix = "tabula"
	}
	var sessionGuard func(string) error
	if len(cfg.SessionGuard.VariablePrefixes) > 0 || cfg.SessionGuard.ForbidRole ||
		cfg.SessionGuard.ForbidSessionAuthorization || cfg.SessionGuard.ForbidSetConfig ||
		cfg.SessionGuard.ForbidVariableReads {
		var err error
		sessionGuard, err = NewSessionGuard(cfg.SessionGuard)
		if err != nil {
			panic(prefix + ".NewRegistry: SessionGuard: " + err.Error())
		}
	}
	r := &Registry[S]{
		statementIssuer:     &planrt.Issuer{Strict: cfg.Deny&DenyLegacySQL != 0},
		prefix:              prefix,
		scopeType:           reflect.TypeFor[S](),
		scopeID:             cfg.ScopeID,
		scopeLog:            cfg.ScopeLog,
		arrayArgFn:          cfg.ArrayArg,
		arrayColFn:          cfg.ArrayColumn,
		defaultTypes:        registryTypeDefaults(cfg.DefaultTypes),
		sessionGuard:        sessionGuard,
		errors:              cfg.Errors,
		log:                 newLogState(cfg.Log),
		tracer:              cfg.Tracer,
		rawErrorDiagnostics: cfg.RawErrorDiagnostics,
		metrics:             cfg.Metrics,
		requireSealed:       cfg.RequireSealed,
		deny:                cfg.Deny,
		types:               networkTypes(),
		typeFamilies:        registryTypeFamilies(cfg.TypeFamilies),
		zeros: map[reflect.Type]func(any) any{
			reflect.TypeFor[string]():    zeroOf[string],
			reflect.TypeFor[bool]():      zeroOf[bool],
			reflect.TypeFor[int]():       zeroOf[int],
			reflect.TypeFor[int32]():     zeroOf[int32],
			reflect.TypeFor[int64]():     zeroOf[int64],
			reflect.TypeFor[float64]():   zeroOf[float64],
			reflect.TypeFor[time.Time](): zeroOf[time.Time],
		},
	}
	if cfg.SessionKey.token != nil {
		r.sessionToken.Store(cfg.SessionKey.token)
	}
	if cfg.ScopeWrap != nil {
		r.types[r.scopeType] = func(p any) any { return cfg.ScopeWrap(p.(*S)) }
	}
	return r
}

func (r *Registry[S]) SetLogLevel(level LogLevel) { r.log.level.Set(level) }

func (r *Registry[S]) LogLevel() LogLevel { return r.log.level.Level() }

func RegisterType[S, V any](r *Registry[S], wrap func(*V) any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.types[reflect.TypeFor[V]()] = func(p any) any { return wrap(p.(*V)) }
}

func RegisterZero[S, V any](r *Registry[S]) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.zeros[reflect.TypeFor[V]()] = zeroOf[V]
}

func (r *Registry[S]) Defined() []Definition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return snapshots(r.defs)
}

func (r *Registry[S]) DefinedViews() []ViewDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return snapshots(r.views)
}

func snapshots(entries []*registration) []Definition {
	out := make([]Definition, len(entries))
	for i, e := range entries {
		out[i] = cloneDefinition(e.def)
	}
	return out
}

type registration struct {
	id  *planrt.EntryID
	def Definition
}

func (r *Registry[S]) record(def Definition, view bool) *registration {
	e := &registration{id: new(planrt.EntryID), def: def}
	r.mu.Lock()
	defer r.mu.Unlock()
	if view {
		r.views = append(r.views, e)
	} else {
		r.defs = append(r.defs, e)
	}
	return e
}

func (r *Registry[S]) arrayArg(slice any) any {
	if r.arrayArgFn != nil {
		return r.arrayArgFn(slice)
	}
	return slice
}

func (r *Registry[S]) conflictErr() error {
	if r.errors.Conflict != nil {
		return r.errors.Conflict
	}
	return ErrConflict
}

func (r *Registry[S]) onceErr() error {
	if r.errors.OnceChanged != nil {
		return r.errors.OnceChanged
	}
	return ErrOnce
}

func (r *Registry[S]) notDeletedErr() error {
	if r.errors.NotDeleted != nil {
		return r.errors.NotDeleted
	}
	return ErrNotDeleted
}

func (r *Registry[S]) rowCountErr() error {
	if r.errors.RowCount != nil {
		return r.errors.RowCount
	}
	return ErrRowCount
}

func (r *Registry[S]) classifyErr(ctx context.Context, err error) error {
	if r.errors.Classify != nil {
		return r.errors.Classify(ctx, err)
	}
	_, sentinel := ClassifyError(ctx, err)
	if errors.Is(sentinel, ErrCanceled) {
		if ctx != nil && ctx.Err() != nil {
			return errors.Join(ErrCanceled, ctx.Err())
		}
		return errors.Join(ErrCanceled, err)
	}
	if sentinel != nil {
		return errors.Join(sentinel, err)
	}
	return err
}

func (r *Registry[S]) scopeValue(s S) any {
	if r.scopeID != nil {
		return r.scopeID(s)
	}
	return s
}

func cloneDefinition(d Definition) Definition {
	privs := slices.Clone(d.Privileges)
	for i := range privs {
		privs[i].Columns = slices.Clone(privs[i].Columns)
	}
	return Definition{
		Name:             d.Name,
		Columns:          slices.Clone(d.Columns),
		Statements:       maps.Clone(d.Statements),
		Privileges:       privs,
		StatementQueries: maps.Clone(d.StatementQueries),
		StatementShapes:  cloneShapeMap(d.StatementShapes),
	}
}

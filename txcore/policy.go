package txcore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/internal/sqlcache"
)

// UnscopedMode controls whether a Runner permits unscoped sessions.
type UnscopedMode uint8

const (
	// UnscopedDenied rejects every unscoped transaction before BEGIN (default).
	UnscopedDenied UnscopedMode = iota
	// UnscopedReadOnly permits unscoped reads in READ ONLY transactions or via
	// an explicitly configured UnscopedReadRole in WithinShared.
	UnscopedReadOnly
	// UnscopedReadWrite permits unscoped sessions in read-only and read-write transactions.
	UnscopedReadWrite
)

// Timeouts configures per-runner PostgreSQL transaction-local timeouts and an
// optional Go context deadline covering the entire attempt.
type Timeouts struct {
	Lock              time.Duration
	Statement         time.Duration
	IdleInTransaction time.Duration
	Transaction       time.Duration
}

// ScopePolicy configures transaction-local scope variables, context-derived
// variables, unscoped mode detection and SQL guards for a Runner.
type ScopePolicy[S any] struct {
	ManagedVars  []string
	ScopeVars    func(S) map[string]string
	ContextVars  func(context.Context) map[string]string
	IsUnscoped   func(S) bool
	UnscopedVars map[string]string
	InactiveVars map[string]string
	GuardQuery   func(query string) error
	ScopeLog     func(S) string
}

// NoScopePolicy returns an empty ScopePolicy for applications that do not use
// row-level scoping.
func NoScopePolicy() ScopePolicy[struct{}] { return ScopePolicy[struct{}]{} }

// RunnerOptions configures a role-bound, guarded Runner.
type RunnerOptions struct {
	RequireCallbackContext bool
	SingleStatement        bool
	Statements             tabula.StatementPolicy
	Role                   string
	RequireRole            bool
	ReadOnly               bool
	Unscoped               UnscopedMode
	UnscopedReadRole       string
	Timeouts               Timeouts
	SQLAuthority           tabula.SQLAuthority
	SessionKey             tabula.SessionKey
	ExposeTx               bool
	Tracer                 tabula.Tracer
	Metrics                tabula.Metrics
	Log                    tabula.LogConfig
	RawErrorDiagnostics    bool
	Sanitize               func(error) string
	TagStatements          bool
}

// RunOptions customizes a single runner transaction invocation, including an
// optional BeforeCommit step that receives a fresh session handle after the
// body handle is closed.
type RunOptions[O, Sess any] struct {
	TxOptions    O
	BeforeCommit func(context.Context, Sess) error
}

var reservedTimeoutVars = map[string]bool{
	"lock_timeout":                        true,
	"statement_timeout":                   true,
	"idle_in_transaction_session_timeout": true,
	"role":                                true,
	"session_authorization":               true,
}

func validateCustomGUC(name string) error {
	if name == "" || strings.TrimSpace(name) != name {
		return fmt.Errorf("invalid GUC name %q", name)
	}
	if reservedTimeoutVars[strings.ToLower(name)] {
		return fmt.Errorf("managed GUC %q collides with reserved runner setting", name)
	}
	dot := strings.IndexByte(name, '.')
	if dot <= 0 || dot == len(name)-1 || strings.Contains(name, "..") {
		return fmt.Errorf("managed GUC %q must be a dotted custom setting (namespace.name)", name)
	}
	for i := range len(name) {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' {
			continue
		}
		return fmt.Errorf("managed GUC %q contains invalid character %q", name, c)
	}
	return nil
}

func validateTimeouts(prefix string, t Timeouts) error {
	for _, item := range []struct {
		name string
		d    time.Duration
		db   bool
	}{
		{"Lock", t.Lock, true},
		{"Statement", t.Statement, true},
		{"IdleInTransaction", t.IdleInTransaction, true},
		{"Transaction", t.Transaction, false},
	} {
		if item.d < 0 {
			return fmt.Errorf("%s.NewRunner: negative %s timeout %v", prefix, item.name, item.d)
		}
		if item.db && item.d > 0 && item.d < time.Millisecond {
			return fmt.Errorf("%s.NewRunner: %s timeout %v must be at least 1ms", prefix, item.name, item.d)
		}
	}
	if t.Lock > 0 && t.Statement > 0 && t.Lock > t.Statement {
		return fmt.Errorf("%s.NewRunner: Lock timeout (%v) exceeds Statement timeout (%v)", prefix, t.Lock, t.Statement)
	}
	if t.Statement > 0 && t.Transaction > 0 && t.Statement > t.Transaction {
		return fmt.Errorf("%s.NewRunner: Statement timeout (%v) exceeds Transaction timeout (%v)", prefix, t.Statement, t.Transaction)
	}
	return nil
}

type compiledPolicy[S any] struct {
	prefix       string
	statements   tabula.StatementGuard
	policy       ScopePolicy[S]
	managed      map[string]bool
	managedOrder []string
	inactive     map[string]string
	guard        func(string) error
	builtInGuard func(string) error
	userGuard    func(string) error
	guardCache   *sqlcache.Cache
}

func guardFlags(method tabula.CallMethod, readOnly, readRole bool) uint8 {
	f := uint8(method) << 2
	if readOnly {
		f |= 1
	}
	if readRole {
		f |= 2
	}
	return f
}

func compilePolicy[S any](prefix string, policy ScopePolicy[S], opts RunnerOptions) (compiledPolicy[S], error) {
	if prefix == "" {
		prefix = "txcore"
	}
	if opts.RequireRole && strings.TrimSpace(opts.Role) == "" {
		return compiledPolicy[S]{}, errors.New(prefix + ".NewRunner: RequireRole requires a non-empty Role")
	}
	if opts.Role != "" && strings.TrimSpace(opts.Role) != opts.Role {
		return compiledPolicy[S]{}, fmt.Errorf("%s.NewRunner: invalid role %q", prefix, opts.Role)
	}
	if role := opts.UnscopedReadRole; role != "" {
		if opts.Unscoped != UnscopedReadOnly || opts.Role == "" || role == opts.Role {
			return compiledPolicy[S]{}, errors.New(prefix + ".NewRunner: UnscopedReadRole requires UnscopedReadOnly and a distinct scoped Role")
		}
		if strings.TrimSpace(role) != role || len(role) > 63 || len(opts.Role) > 63 ||
			strings.EqualFold(role, "none") || strings.EqualFold(opts.Role, "none") || strings.ContainsRune(role+opts.Role, 0) {
			return compiledPolicy[S]{}, errors.New(prefix + ".NewRunner: invalid shared role name")
		}
	}
	if opts.Unscoped > UnscopedReadWrite {
		return compiledPolicy[S]{}, fmt.Errorf("%s.NewRunner: invalid Unscoped mode %d", prefix, opts.Unscoped)
	}
	if opts.ReadOnly && opts.Unscoped == UnscopedReadWrite {
		return compiledPolicy[S]{}, errors.New(prefix + ".NewRunner: ReadOnly runner cannot allow UnscopedReadWrite")
	}
	if err := validateTimeouts(prefix, opts.Timeouts); err != nil {
		return compiledPolicy[S]{}, err
	}

	managed := make(map[string]bool, len(policy.ManagedVars))
	managedLower := make(map[string]string, len(policy.ManagedVars))
	managedOrder := make([]string, 0, len(policy.ManagedVars))
	for _, v := range policy.ManagedVars {
		if err := validateCustomGUC(v); err != nil {
			return compiledPolicy[S]{}, fmt.Errorf("%s.NewRunner: %w", prefix, err)
		}
		lower := strings.ToLower(v)
		if prev, dup := managedLower[lower]; dup {
			return compiledPolicy[S]{}, fmt.Errorf("%s.NewRunner: duplicate managed variable %q (conflicts with %q)", prefix, v, prev)
		}
		managed[v] = true
		managedLower[lower] = v
		managedOrder = append(managedOrder, v)
	}
	for k := range policy.UnscopedVars {
		if !managed[k] {
			return compiledPolicy[S]{}, fmt.Errorf("%s.NewRunner: UnscopedVars key %q is not declared in ManagedVars", prefix, k)
		}
	}
	inactive := make(map[string]string, len(policy.ManagedVars))
	for k, v := range policy.InactiveVars {
		if !managed[k] {
			return compiledPolicy[S]{}, fmt.Errorf("%s.NewRunner: InactiveVars key %q is not declared in ManagedVars", prefix, k)
		}
		inactive[k] = v
	}

	var guardPrefixes []string
	guardPrefixes = append(guardPrefixes, managedOrder...)
	hasTimeout := opts.Timeouts.Lock > 0 || opts.Timeouts.Statement > 0 || opts.Timeouts.IdleInTransaction > 0
	if opts.Timeouts.Lock > 0 {
		guardPrefixes = append(guardPrefixes, "lock_timeout")
	}
	if opts.Timeouts.Statement > 0 {
		guardPrefixes = append(guardPrefixes, "statement_timeout")
	}
	if opts.Timeouts.IdleInTransaction > 0 {
		guardPrefixes = append(guardPrefixes, "idle_in_transaction_session_timeout")
	}
	var builtInGuard func(string) error
	if opts.Role != "" || len(guardPrefixes) > 0 {
		var err error
		builtInGuard, err = tabula.NewSessionGuard(tabula.SessionGuardConfig{
			VariablePrefixes:           guardPrefixes,
			ForbidRole:                 opts.Role != "",
			ForbidSessionAuthorization: opts.Role != "",
			ForbidSetConfig:            len(managedOrder) > 0 || hasTimeout || opts.UnscopedReadRole != "",
		})
		if err != nil {
			return compiledPolicy[S]{}, fmt.Errorf("%s.NewRunner: session guard: %w", prefix, err)
		}
	}
	userGuard := policy.GuardQuery
	combinedGuard := composeGuards(builtInGuard, userGuard)

	statements, err := opts.Statements.Compile(opts.SingleStatement)
	if err != nil {
		return compiledPolicy[S]{}, fmt.Errorf("%s.NewRunner: %w", prefix, err)
	}

	cp := policy
	cp.ManagedVars = slices.Clone(managedOrder)
	cp.UnscopedVars = maps.Clone(policy.UnscopedVars)
	cp.InactiveVars = maps.Clone(inactive)
	return compiledPolicy[S]{
		prefix:       prefix,
		statements:   statements,
		policy:       cp,
		managed:      managed,
		managedOrder: managedOrder,
		inactive:     inactive,
		guard:        combinedGuard,
		builtInGuard: builtInGuard,
		userGuard:    userGuard,
		guardCache:   new(sqlcache.Cache),
	}, nil
}

func composeGuards(a, b func(string) error) func(string) error {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	default:
		return func(q string) error {
			if err := a(q); err != nil {
				return err
			}
			return b(q)
		}
	}
}

type gucPair struct {
	key string
	val string
}

func (cp compiledPolicy[S]) collectVars(ctx context.Context, scope S, unscoped, fillInactive bool) ([]gucPair, error) {
	vals := make(map[string]string, len(cp.managedOrder))
	if fillInactive {
		for _, k := range cp.managedOrder {
			vals[k] = cp.inactive[k]
		}
	}
	seenSource := make(map[string]bool, len(cp.managedOrder))
	addMap := func(src string, m map[string]string) error {
		for k, v := range m {
			if !cp.managed[k] {
				return fmt.Errorf("%s: %s returned undeclared GUC %q", cp.prefix, src, k)
			}
			if seenSource[k] {
				return fmt.Errorf("%s: duplicate GUC %q across policy callbacks", cp.prefix, k)
			}
			seenSource[k] = true
			vals[k] = v
		}
		return nil
	}
	if unscoped {
		if err := addMap("UnscopedVars", cp.policy.UnscopedVars); err != nil {
			return nil, err
		}
	} else if cp.policy.ScopeVars != nil {
		if err := addMap("ScopeVars", cp.policy.ScopeVars(scope)); err != nil {
			return nil, err
		}
	}
	if cp.policy.ContextVars != nil {
		if err := addMap("ContextVars", cp.policy.ContextVars(ctx)); err != nil {
			return nil, err
		}
	}
	out := make([]gucPair, 0, len(vals))
	for _, k := range cp.managedOrder {
		if v, ok := vals[k]; ok {
			out = append(out, gucPair{key: k, val: v})
		}
	}
	return out, nil
}

func timeoutPairs(t Timeouts) []gucPair {
	var out []gucPair
	if t.Lock > 0 {
		out = append(out, gucPair{"lock_timeout", strconv.FormatInt(t.Lock.Milliseconds(), 10)})
	}
	if t.Statement > 0 {
		out = append(out, gucPair{"statement_timeout", strconv.FormatInt(t.Statement.Milliseconds(), 10)})
	}
	if t.IdleInTransaction > 0 {
		out = append(out, gucPair{"idle_in_transaction_session_timeout", strconv.FormatInt(t.IdleInTransaction.Milliseconds(), 10)})
	}
	return out
}

func execSetConfigBatch(ctx context.Context, tx Tx, pairs []gucPair) error {
	if len(pairs) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("SELECT ")
	args := make([]any, 0, len(pairs)*2)
	for i, p := range pairs {
		if i > 0 {
			b.WriteString(", ")
		}
		args = append(args, p.key, p.val)
		kSlot := strconv.Itoa(len(args) - 1)
		vSlot := strconv.Itoa(len(args))
		b.WriteString("pg_catalog.set_config($" + kSlot + ", $" + vSlot + ", true)")
	}
	_, err := tx.Exec(ctx, b.String(), args)
	return err
}

// SetLocalConfig sets a PostgreSQL transaction-local GUC via set_config(..., true).
func SetLocalConfig(ctx context.Context, prefix string, tx Tx, key, value string) error {
	if key == "" {
		return errors.New(prefix + ".SetLocalConfig: key is required")
	}
	_, err := tx.Exec(ctx, `SELECT pg_catalog.set_config($1, $2, true)`, []any{key, value})
	return err
}

// SetLocalRole switches the PostgreSQL role for the duration of tx.
func SetLocalRole(ctx context.Context, prefix string, tx Tx, role string) error {
	if role == "" {
		return errors.New(prefix + ".SetLocalRole: role is required")
	}
	_, err := tx.Exec(ctx, `SET LOCAL ROLE `+QuoteIdent(role), nil)
	return err
}

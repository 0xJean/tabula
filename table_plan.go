package tabula

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/0xJean/tabula/internal/pgstmt"
	"github.com/0xJean/tabula/internal/planrt"
)

type ColumnParam struct {
	Column string
	Param  string
}

func validatePlanKey(key string) error {
	if key == "" || strings.TrimSpace(key) != key || strings.ContainsRune(key, 0) {
		return errors.New("statement key is required")
	}
	return nil
}

func (t *Table[T, K, S]) declaredColumnSet() map[string]bool {
	cols := make(map[string]bool, len(t.cols))
	for _, col := range t.cols {
		tokens, err := pgstmt.ScanFragment(col.name)
		if err == nil && len(tokens) == 1 {
			if id := planrt.CatalogIdentifier(tokens[0]); id != "" {
				cols[id] = true
			}
		}
		cols[col.name] = true
	}
	return cols
}

func (t *Table[T, K, S]) shapeMetadata() (schemaUsage, forceRLS []string) {
	if phys, err := planrt.ParsePhysicalName(t.name); err == nil {
		schemaUsage = []string{phys.Schema}
		if t.relationScope == ByRLS() {
			forceRLS = []string{t.name}
		}
	}
	return schemaUsage, forceRLS
}

func (t *Table[T, K, S]) isSchemaQualified() bool {
	_, err := planrt.ParsePhysicalName(t.name)
	return err == nil
}

func tableArgTypeMatches[T, Args any](col column[T], arg sqlArgField[Args]) bool {
	if col.isJSON != arg.isJSON || col.isArray != arg.isArray {
		return false
	}
	if col.goType == arg.goType {
		return true
	}
	if col.goType.Kind() == reflect.Pointer && col.goType.Elem() == arg.goType {
		return true
	}
	if col.nullable && arg.goType.Kind() == reflect.Pointer && arg.goType.Elem() == col.goType {
		return true
	}
	return false
}

func tableColumnResultAllowedTypes[T, S any](r *Registry[S], c column[T]) ([]string, error) {
	allowed, err := r.allowedTypes(c.goType, c.isJSON, c.isArray, sqlTypeResult)
	if err != nil {
		return nil, err
	}
	if c.coalesceLit == "0" && (c.goType.Kind() == reflect.Int8 || c.goType.Kind() == reflect.Int16) {
		if !slices.Contains(allowed, "integer") {
			allowed = append(allowed, "integer")
		}
	}
	return allowed, nil
}

func validateNullabilityPredicates[T, K, S any](
	t *Table[T, K, S],
	isNull, isNotNull []string,
	eqCols map[string]bool,
	fail func(string, ...any) error,
) ([]string, []string, error) {
	seenNull := make(map[string]bool, len(isNull))
	nullCols := make([]string, 0, len(isNull))
	for _, col := range isNull {
		idx, ok := t.byName[col]
		if !ok {
			return nil, nil, fail("IsNull column %q is not declared", col)
		}
		if seenNull[col] {
			return nil, nil, fail("IsNull column %q declared twice", col)
		}
		if t.usesScopePredicate() && idx == t.scope {
			return nil, nil, fail("IsNull cannot reference scope column %q", col)
		}
		if eqCols[col] {
			return nil, nil, fail("column %q cannot appear in both Where and IsNull", col)
		}
		seenNull[col] = true
		nullCols = append(nullCols, col)
	}
	seenNotNull := make(map[string]bool, len(isNotNull))
	notNullCols := make([]string, 0, len(isNotNull))
	for _, col := range isNotNull {
		idx, ok := t.byName[col]
		if !ok {
			return nil, nil, fail("IsNotNull column %q is not declared", col)
		}
		if seenNotNull[col] {
			return nil, nil, fail("IsNotNull column %q declared twice", col)
		}
		if seenNull[col] {
			return nil, nil, fail("column %q cannot appear in both IsNull and IsNotNull", col)
		}
		if t.usesScopePredicate() && idx == t.scope {
			return nil, nil, fail("IsNotNull cannot reference scope column %q", col)
		}
		seenNotNull[col] = true
		notNullCols = append(notNullCols, col)
	}
	return nullCols, notNullCols, nil
}

func appendUniqueCol(dst []string, seen map[string]bool, name string) []string {
	if !seen[name] {
		seen[name] = true
		dst = append(dst, name)
	}
	return dst
}

func clonePrivileges(src []DefinedPrivilege) []DefinedPrivilege {
	if src == nil {
		return nil
	}
	out := make([]DefinedPrivilege, len(src))
	for i, p := range src {
		p.Columns = slices.Clone(p.Columns)
		out[i] = p
	}
	return out
}

func bindTablePlanSession[S any](reg *Registry[S], s Session[S]) sessionBinding[S] {
	if reg == nil {
		return sessionBinding[S]{bindErr: ErrStatementAuthority}
	}
	if err := reg.checkSession(s); err != nil {
		return sessionBinding[S]{reg: reg, bindErr: err}
	}
	var driver AuthorizedSession
	auth, ok := s.(AuthorizedSession)
	if reg.SQLAuthority().DeniesLegacySQL() {
		if !ok || !eligibleOwner(s) {
			return sessionBinding[S]{reg: reg, bindErr: ErrStatementAuthority}
		}
		driver = auth
	} else if carrier, has := s.(interface{ SQLAuthority() SQLAuthority }); has {
		sessAuth := carrier.SQLAuthority()
		if !sessAuth.IsZero() {
			if sessAuth != reg.SQLAuthority() || !ok || !eligibleOwner(s) {
				return sessionBinding[S]{reg: reg, bindErr: ErrStatementAuthority}
			}
			driver = auth
		}
	}
	ro, hasRO := s.(interface{ ReadOnly() bool })
	var observed ObserveMask
	if obs, ok := s.(interface{ TabulaObserved() ObserveMask }); ok {
		observed = obs.TabulaObserved()
	}
	return sessionBinding[S]{
		reg:             reg,
		s:               s,
		driver:          driver,
		directReadOnly:  hasRO && ro.ReadOnly(),
		sessionObserved: observed,
	}
}

func bindTablePlanValues[Args, S any](
	reg *Registry[S],
	s Session[S],
	argsDesc *compiledSQLArgs[Args],
	paramOrder []sqlParamSlot,
	paramSecret []bool,
	args *Args,
) ([]any, []bool, error) {
	if len(paramOrder) == 0 {
		return nil, nil, nil
	}
	values := make([]any, len(paramOrder))
	for i, slot := range paramOrder {
		if slot.isScope {
			if s.Unscoped() {
				return nil, nil, ErrStatementAuthority
			}
			values[i] = reg.scopeValue(s.Scope())
			continue
		}
		v, err := argsDesc.fields[slot.fieldIdx].bind(args)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: encode parameter %q: %w", reg.prefix, slot.name, err)
		}
		values[i] = v
	}
	return values, paramSecret, nil
}

func checkTablePlanAccess[S any](b *sessionBinding[S], effects ShapeEffects, requiresScope bool) error {
	if b.bindErr != nil {
		return b.bindErr
	}
	if effects&(EffectWrite|EffectRowLock) != 0 && b.directReadOnly {
		return ErrReadOnly
	}
	if effects&EffectWrite != 0 && b.reg.deny&DenyUnscopedWrites != 0 && b.s.Unscoped() {
		return ErrCapabilityDenied
	}
	if requiresScope && b.s.Unscoped() {
		return ErrStatementAuthority
	}
	return nil
}

func runTablePlanDirect[S any](
	ctx context.Context,
	b *sessionBinding[S],
	table, action string,
	meta stmtMeta,
	query string,
	args []any,
	secret []bool,
	execute func(context.Context) (int64, error),
) (int64, error) {
	ctx, span := b.start(ctx, table, action, meta, secret)
	n, raw := execute(ctx)
	span.finish(ctx, query, n, raw, args, secret, meta.secret, meta.quiet)
	if raw == nil {
		return n, nil
	}
	if errors.Is(raw, ErrNotFound) || errors.Is(raw, ErrMultipleRows) || errors.Is(raw, b.reg.rowCountErr()) {
		return n, raw
	}
	return n, b.fail(ctx, raw)
}

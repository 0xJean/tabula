package tabula

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula/internal/pgstmt"
	"github.com/0xJean/tabula/internal/planrt"
)

func propRand(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
}

func randomCase(rng *rand.Rand, s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' && rng.IntN(2) == 1 {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

func randomComment(rng *rand.Rand) string {
	switch rng.IntN(4) {
	case 0:
		return " "
	case 1:
		return " /* note */ "
	case 2:
		return " /* outer /* inner */ outer */ "
	default:
		return " -- line note\n"
	}
}

func randomIdent(rng *rand.Rand) string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	n := 3 + rng.IntN(8)
	b := make([]byte, n)
	for i := range b {
		b[i] = letters[rng.IntN(len(letters))]
	}
	return string(b)
}

// Property test for commit 2faca01: PostgreSQL E'...' escape string boundaries in SQL guards.
func TestPropertyBug_2faca01_EscapeStringsInGuards(t *testing.T) {
	rng := propRand(0x2faca01)
	payloads := []string{
		"SET ROLE postgres",
		"RESET ALL",
		"DISCARD ALL",
		"COMMIT",
		"DO $$BEGIN NULL; END;$$",
		"UPDATE pg_settings SET setting = 'x'",
	}
	for trial := range 200 {
		var body strings.Builder
		parts := 1 + rng.IntN(4)
		for range parts {
			switch rng.IntN(4) {
			case 0:
				body.WriteString(`\'`)
			case 1:
				body.WriteString(`\\`)
			case 2:
				body.WriteString(`''`)
			case 3:
				body.WriteString(strings.ReplaceAll(payloads[rng.IntN(len(payloads))], "'", `\'`))
			}
			if rng.IntN(2) == 1 {
				body.WriteString("; ")
			}
		}
		prefix := "E"
		if rng.IntN(2) == 1 {
			prefix = "e"
		}
		// Inside E'...' must never false-positive.
		safeSQL := "SELECT " + prefix + "'" + body.String() + "' FROM public.items"
		require.NoError(t, GuardNoSessionEscape(safeSQL), "trial %d: %s", trial, safeSQL)

		// Escape command immediately after the closing quote of E'...' must always be rejected.
		attack := payloads[rng.IntN(len(payloads))]
		attackSQL := safeSQL + ";" + randomComment(rng) + randomCase(rng, attack)
		require.ErrorIs(t, GuardNoSessionEscape(attackSQL), ErrForbiddenStatement, "trial %d: %s", trial, attackSQL)
	}
}

// Property test for commit a70a7f2 and counterexample C7: unified guards, Unicode identifiers vs bitwise '&', and row-lock detection.
func TestPropertyBug_a70a7f2_C7_UnifiedGuardsUnicodeAndRowLock(t *testing.T) {
	rng := propRand(0xa70a7f2)
	cfgGuard, err := NewSessionGuard(SessionGuardConfig{VariablePrefixes: []string{"demo."}, ForbidRole: true})
	require.NoError(t, err)

	lockClauses := []string{"FOR UPDATE", "FOR SHARE", "FOR NO KEY UPDATE", "FOR KEY SHARE"}
	for trial := range 200 {
		col := randomIdent(rng)
		// Bitwise u & "col" is allowed; Unicode-escaped U&"col" is rejected.
		bitwise := fmt.Sprintf(`SELECT u & "%s" FROM public.items`, col)
		require.NoError(t, GuardNoSessionEscape(bitwise), "trial %d", trial)
		require.NoError(t, cfgGuard(bitwise), "trial %d", trial)

		unicodeEsc := fmt.Sprintf(`SELECT %s"%s" FROM public.items`, randomCase(rng, "u&"), col)
		require.ErrorIs(t, GuardNoSessionEscape(unicodeEsc), ErrForbiddenStatement, "trial %d", trial)
		require.ErrorIs(t, cfgGuard(unicodeEsc), ErrForbiddenStatement, "trial %d", trial)

		// DISCARD ALL rejected uniformly.
		discard := "SELECT 1;" + randomComment(rng) + randomCase(rng, "discard") + randomComment(rng) + randomCase(rng, "all")
		require.ErrorIs(t, GuardNoSessionEscape(discard), ErrForbiddenStatement, "trial %d", trial)
		require.ErrorIs(t, cfgGuard(discard), ErrForbiddenStatement, "trial %d", trial)

		// C7: substring(... FOR share) inside a scalar expression is NOT a row lock,
		// while top-level or subquery FOR UPDATE/SHARE/NO KEY UPDATE/KEY SHARE IS a row lock.
		substrSQL := fmt.Sprintf("SELECT substring(%s FROM %d FOR share) FROM public.items", col, 1+rng.IntN(5))
		require.False(t, hasRowLock(pgstmt.Lex(substrSQL)), "trial %d: %s", trial, substrSQL)

		clause := randomCase(rng, lockClauses[rng.IntN(len(lockClauses))])
		topLock := fmt.Sprintf("SELECT %s FROM public.items %s", col, clause)
		require.True(t, hasRowLock(pgstmt.Lex(topLock)), "trial %d: %s", trial, topLock)

		cteLock := fmt.Sprintf("WITH locked AS (SELECT %s FROM public.items %s) SELECT %s FROM locked", col, clause, col)
		require.True(t, hasRowLock(pgstmt.Lex(cteLock)), "trial %d: %s", trial, cteLock)
	}
}

// Property test for commit 953207c: anonymous DO blocks and keyword-prefixed GUCs (local.*, session.*).
func TestPropertyBug_953207c_AnonymousDOAndKeywordPrefixedGUCs(t *testing.T) {
	rng := propRand(0x953207c)
	guard, err := NewSessionGuard(SessionGuardConfig{
		VariablePrefixes: []string{"session.", "local.", "demo."},
	})
	require.NoError(t, err)

	mods := []string{"", "LOCAL ", "SESSION "}
	prefixes := []string{"session", "local", "demo"}
	for trial := range 200 {
		// Anonymous DO block rejected at statement boundary.
		tag := "$" + randomIdent(rng) + "$"
		doSQL := "SELECT 1;" + randomComment(rng) + randomCase(rng, "do") + " " + tag + "BEGIN NULL; END;" + tag
		require.ErrorIs(t, guard(doSQL), ErrForbiddenStatement, "trial %d: %s", trial, doSQL)
		require.ErrorIs(t, GuardNoSessionEscape(doSQL), ErrForbiddenStatement, "trial %d: %s", trial, doSQL)

		// ON CONFLICT DO NOTHING / DO UPDATE remain permitted.
		upsertSQL := "INSERT INTO public.items (id) VALUES ($1) ON CONFLICT DO NOTHING"
		require.NoError(t, guard(upsertSQL), "trial %d", trial)

		// SET [LOCAL|SESSION] (session|local|demo).<key> rejected even with comments/quotes.
		mod := randomCase(rng, mods[rng.IntN(len(mods))])
		pfx := prefixes[rng.IntN(len(prefixes))]
		key := randomIdent(rng)
		var gucExpr string
		if rng.IntN(2) == 0 {
			gucExpr = fmt.Sprintf(`"%s"%s.%s"%s"`, pfx, randomComment(rng), randomComment(rng), key)
		} else {
			gucExpr = randomCase(rng, pfx) + "." + randomCase(rng, key)
		}
		setSQL := randomCase(rng, "set") + " " + mod + gucExpr + " = 'v'"
		require.ErrorIs(t, guard(setSQL), ErrForbiddenStatement, "trial %d: %s", trial, setSQL)

		// Unprotected namespace remains allowed.
		okSQL := randomCase(rng, "set") + " " + mod + "other." + key + " = 'v'"
		require.NoError(t, guard(okSQL), "trial %d: %s", trial, okSQL)
	}
}

// Property test for commits 50ac6c2, aba7c6e, bcadcab: transaction control and read-only default guards.
func TestPropertyBug_50ac6c2_aba7c6e_bcadcab_TxControlAndReadOnly(t *testing.T) {
	rng := propRand(0xbcadcab)
	txEnds := []string{
		"COMMIT", "COMMIT WORK", "COMMIT TRANSACTION", "COMMIT AND CHAIN",
		"END", "END WORK", "ABORT", "ABORT TRANSACTION",
		"ROLLBACK", "ROLLBACK WORK", "ROLLBACK TRANSACTION", "ROLLBACK AND CHAIN",
		"PREPARE TRANSACTION 'gid_1'",
	}
	roMutations := []string{
		"SET TRANSACTION READ WRITE",
		"SET TRANSACTION READ ONLY",
		"SET SESSION CHARACTERISTICS AS TRANSACTION READ WRITE",
		"SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL SERIALIZABLE, READ WRITE",
		"SET transaction_read_only = off",
		"SET LOCAL transaction_read_only TO false",
		"SET default_transaction_read_only = off",
		"RESET default_transaction_read_only",
		"RESET transaction_read_only",
		"SELECT set_config('transaction_read_only', 'off', true)",
		"SELECT set_config('default_transaction_read_only', 'off', false)",
	}
	for trial := range 200 {
		// Transaction-ending commands blocked in both GuardNoSessionEscape and GuardReadOnlyTransaction.
		cmd := randomCase(rng, txEnds[rng.IntN(len(txEnds))])
		q := "SELECT 1;" + randomComment(rng) + cmd
		require.ErrorIs(t, GuardNoSessionEscape(q), ErrForbiddenStatement, "trial %d: %s", trial, q)
		err := GuardReadOnlyTransaction(q)
		require.ErrorIs(t, err, ErrReadOnly, "trial %d: %s", trial, q)
		require.ErrorIs(t, err, ErrForbiddenStatement, "trial %d: %s", trial, q)

		// Savepoint rollback remains permitted.
		sp := randomIdent(rng)
		var spSQL string
		switch rng.IntN(3) {
		case 0:
			spSQL = randomCase(rng, "rollback to savepoint ") + sp
		case 1:
			spSQL = randomCase(rng, "rollback work to savepoint ") + sp
		default:
			spSQL = randomCase(rng, "rollback transaction to ") + sp
		}
		require.NoError(t, GuardNoSessionEscape(spSQL), "trial %d: %s", trial, spSQL)
		require.NoError(t, GuardReadOnlyTransaction(spSQL), "trial %d: %s", trial, spSQL)

		// Read-only mode/default changes match both ErrReadOnly and ErrForbiddenStatement.
		mut := randomCase(rng, roMutations[rng.IntN(len(roMutations))])
		roErr := GuardReadOnlyTransaction(mut)
		require.ErrorIs(t, roErr, ErrReadOnly, "trial %d: %s", trial, mut)
		require.ErrorIs(t, roErr, ErrForbiddenStatement, "trial %d: %s", trial, mut)
	}
}

// Property test for commits 2b19793, 6c3a4d5, and counterexample C1: pg_settings updates, ForbidVariableReads, and pg_show_all_settings.
func TestPropertyBug_2b19793_6c3a4d5_C1_SettingsAndVariableReads(t *testing.T) {
	rng := propRand(0x2b19793)
	readsGuard, err := NewSessionGuard(SessionGuardConfig{
		VariablePrefixes:    []string{"demo.", "scope."},
		ForbidVariableReads: true,
	})
	require.NoError(t, err)

	for trial := range 200 {
		// UPDATE [ONLY] [pg_catalog.]pg_settings rejected in all restricted guards.
		only := ""
		if rng.IntN(2) == 1 {
			only = randomCase(rng, "only") + randomComment(rng)
		}
		qual := ""
		if rng.IntN(2) == 1 {
			qual = randomCase(rng, "pg_catalog") + randomComment(rng) + "." + randomComment(rng)
		}
		upd := randomCase(rng, "update") + randomComment(rng) + only + qual + "pg_settings SET setting = 'x'"
		if rng.IntN(2) == 1 {
			upd = "WITH u AS (" + upd + " RETURNING name) SELECT name FROM u"
		}
		require.ErrorIs(t, GuardNoSessionEscape(upd), ErrForbiddenStatement, "trial %d: %s", trial, upd)
		require.ErrorIs(t, GuardReadOnlyTransaction(upd), ErrReadOnly, "trial %d: %s", trial, upd)
		require.ErrorIs(t, readsGuard(upd), ErrForbiddenStatement, "trial %d: %s", trial, upd)

		// C1: pg_show_all_settings(), pg_show_all_file_settings(), and pg_file_settings blocked under ForbidVariableReads.
		bypasses := []string{
			"SELECT * FROM " + qual + randomCase(rng, "pg_show_all_settings") + "()",
			"SELECT name, setting FROM " + qual + randomCase(rng, "pg_show_all_file_settings") + "()",
			"SELECT * FROM " + qual + randomCase(rng, "pg_file_settings"),
			"SELECT " + qual + randomCase(rng, "current_setting") + "('demo." + randomIdent(rng) + "', true)",
			randomCase(rng, "show") + " " + randomCase(rng, "demo.") + randomIdent(rng),
			randomCase(rng, "show all"),
		}
		q := bypasses[rng.IntN(len(bypasses))]
		require.ErrorIs(t, readsGuard(q), ErrForbiddenStatement, "trial %d: %s", trial, q)

		// 6c3a4d5: result labels named pg_settings and ORDER BY / GROUP BY on that label remain permitted.
		col := randomIdent(rng)
		labelOK := fmt.Sprintf("SELECT %s AS pg_settings FROM public.items GROUP BY pg_settings ORDER BY pg_settings", col)
		require.NoError(t, readsGuard(labelOK), "trial %d: %s", trial, labelOK)
	}
}

// Property test for commits 919d42f and aba7c6e: composed keyset fixed-direction ordering and sort placeholder rejection.
func TestPropertyBug_919d42f_aba7c6e_ComposedKeysetAndSortExpr(t *testing.T) {
	type row struct {
		ID   int64  `db:"id"`
		Code string `db:"code"`
	}
	reg := NewRegistry(RegistryConfig[struct{}]{})
	rng := propRand(0x919d42f)

	for trial := range 100 {
		// Fixed sort direction must override caller direction on ListKeyset After comparison.
		fixedDir := SortAsc
		wantOp := ">"
		wantOrder := "ASC"
		if rng.IntN(2) == 1 {
			fixedDir = SortDesc
			wantOp = "<"
			wantOrder = "DESC"
		}
		q, err := TryDefineSQLList[row, NoArgs](reg, SQLListSpec{
			Name:   fmt.Sprintf("q_%d", trial),
			Select: "SELECT id, code FROM public.items",
			Scope:  ScopeGlobal(),
			Order: QueryOrderSpec{
				Default: "code",
				Sorts: []QuerySort{
					{Key: "code", Expr: "code", Column: "code", Direction: fixedDir},
				},
				TieBreaker: []QuerySortTerm{
					{Expr: "id", Column: "id", Direction: fixedDir},
				},
			},
			MaxLimit: 50,
			Keyset:   true,
		})
		require.NoError(t, err)
		opposite := SortDesc
		if fixedDir == SortDesc {
			opposite = SortAsc
		}
		sess := &globalFakeSession{}
		_, err = q.Bind(sess).ListKeyset(t.Context(), NoArgs{}, QueryKeyset{
			Sort:      "code",
			Direction: opposite,
			After:     []any{"k", int64(trial + 1)},
			Limit:     10,
		})
		require.NoError(t, err)
		require.Contains(t, sess.lastQuery, "(code, id) "+wantOp+" ($1, $2)", "trial %d", trial)
		require.Contains(t, sess.lastQuery, "ORDER BY code "+wantOrder+", id "+wantOrder, "trial %d", trial)

		// aba7c6e: raw placeholders in sort expressions must fail, while quoted/commented placeholders pass.
		slot := 1 + rng.IntN(9)
		badExpr := fmt.Sprintf("coalesce(code, $%d)", slot)
		_, err = TryDefineSQLList[row, NoArgs](reg, SQLListSpec{
			Name:     fmt.Sprintf("bad_%d", trial),
			Select:   "SELECT id, code FROM public.items",
			Scope:    ScopeGlobal(),
			Order:    QueryOrderSpec{Default: "c", Sorts: []QuerySort{{Key: "c", Expr: badExpr}}},
			MaxLimit: 10,
		})
		require.Error(t, err, "trial %d: %s", trial, badExpr)

		okExpr := fmt.Sprintf("/* $%d */ coalesce(code, '$%d')", slot, slot)
		_, err = TryDefineSQLList[row, NoArgs](reg, SQLListSpec{
			Name:     fmt.Sprintf("ok_%d", trial),
			Select:   "SELECT id, code FROM public.items",
			Scope:    ScopeGlobal(),
			Order:    QueryOrderSpec{Default: "c", Sorts: []QuerySort{{Key: "c", Expr: okExpr}}},
			MaxLimit: 10,
		})
		require.NoError(t, err, "trial %d: %s", trial, okExpr)
	}
}

// Property test for commit ada4fe4: StatementPolicy single-statement, SELECT INTO, modifying CTE, and Returning rules.
func TestPropertyBug_ada4fe4_StatementPolicy(t *testing.T) {
	rng := propRand(0xada4fe4)
	guard, err := (StatementPolicy{
		Read:             []string{"select", "with"},
		Write:            []string{"insert", "update", "delete", "with"},
		RequireReturning: true,
	}).Compile(true)
	require.NoError(t, err)

	writes := []string{
		"INSERT INTO public.items (id) VALUES ($1)",
		"UPDATE public.items SET code = $1 WHERE id = $2",
		"DELETE FROM public.items WHERE id = $1",
	}
	for trial := range 200 {
		w := writes[rng.IntN(len(writes))]
		// Modifying CTE rejected on read methods (Scan / Each).
		modCTE := "WITH m AS (" + w + " RETURNING id) SELECT id FROM m"
		require.ErrorIs(t, guard.Check("Scan", modCTE), ErrForbiddenStatement, "trial %d", trial)
		require.ErrorIs(t, guard.Check("Each", modCTE), ErrForbiddenStatement, "trial %d", trial)

		// SELECT INTO rejected on read methods.
		selInto := "SELECT id INTO temp_copy_" + randomIdent(rng) + " FROM public.items"
		require.ErrorIs(t, guard.Check("Scan", selInto), ErrForbiddenStatement, "trial %d", trial)

		// Returning requires outer RETURNING clause.
		require.ErrorIs(t, guard.Check("Returning", w), ErrForbiddenStatement, "trial %d", trial)
		require.NoError(t, guard.Check("Returning", w+" RETURNING id"), "trial %d", trial)

		// Stacked statements always rejected.
		require.ErrorIs(t, guard.Check("Scan", "SELECT id FROM public.items; SELECT 1"), ErrForbiddenStatement, "trial %d", trial)
	}
}

// Property test for commit b3f4c44: error diagnostics redaction and callback context ownership.
func TestPropertyBug_b3f4c44_DiagnosticsAndCallbackContext(t *testing.T) {
	rng := propRand(0xb3f4c44)
	for trial := range 100 {
		secret := "secret_value_" + randomIdent(rng)
		rawErr := fmt.Errorf("duplicate key violates unique constraint (%s)", secret)

		infoDefault := TraceInfo{Key: "items.insert", RawErrorDiagnostics: false}
		redacted := infoDefault.traceError(t.Context(), rawErr)
		require.NotNil(t, redacted)
		require.NotContains(t, redacted.Error(), secret, "trial %d leaked raw error text", trial)

		infoRaw := TraceInfo{Key: "items.insert", RawErrorDiagnostics: true}
		exposed := infoRaw.traceError(t.Context(), rawErr)
		require.ErrorIs(t, exposed, rawErr, "trial %d", trial)

		// Callback context allows descendants, rejects unrelated contexts.
		cbCtx, check := BindCallbackContext(t.Context())
		childCtx, cancel := context.WithTimeout(cbCtx, time.Second)
		require.NoError(t, check(cbCtx), "trial %d", trial)
		require.NoError(t, check(childCtx), "trial %d", trial)
		require.ErrorIs(t, check(context.Background()), ErrCallbackContext, "trial %d", trial)
		cancel()
	}
}

// Property test for commit 1d183ef: StructSQL flag on zero-arg DefineSQLExec and DefaultTypes on SQLList keyset After.
func TestPropertyBug_1d183ef_StructSQLAndKeysetDefaultTypes(t *testing.T) {
	type tagCode string
	type itemRow struct {
		ID   int64   `db:"id"`
		Code tagCode `db:"code"`
	}
	encCalls := 0
	reg := NewRegistry(RegistryConfig[struct{}]{
		DefaultTypes: []TypeDefault{
			TypeMapping(CatalogType("pg_catalog", "text", func(v tagCode) any {
				encCalls++
				return "enc:" + string(v)
			})),
		},
	})
	execStmt := DefineSQLExec[NoArgs](reg, SQLSpec{
		Name:  "touch_items",
		SQL:   "UPDATE public.items SET updated_at = now()",
		Scope: ScopeGlobal(),
	})
	shape := execStmt.Definition().StatementShapes["sql"]
	require.True(t, shape.StructSQL)
	require.Empty(t, shape.Inputs)

	list := DefineSQLList[itemRow, NoArgs](reg, SQLListSpec{
		Name:   "list_items",
		Select: "SELECT id, code FROM public.items",
		Scope:  ScopeGlobal(),
		Order: QueryOrderSpec{
			Default:    "code",
			Sorts:      []QuerySort{{Key: "code", Expr: "code", Column: "code"}},
			TieBreaker: []QuerySortTerm{{Expr: "id", Column: "id"}},
		},
		MaxLimit: 20,
		Keyset:   true,
	})
	rng := propRand(0x1d183ef)
	for trial := range 50 {
		val := tagCode(randomIdent(rng))
		encCalls = 0
		var captured []any
		sess := &captureArgsAuthSession{auth: reg.SQLAuthority(), onArgs: func(args []any) { captured = slices.Clone(args) }}
		_, err := list.Bind(sess).ListKeyset(t.Context(), NoArgs{}, QueryKeyset{
			Sort:  "code",
			After: []any{val, int64(trial + 1)},
			Limit: 5,
		})
		require.NoError(t, err, "trial %d", trial)
		require.Equal(t, 1, encCalls, "trial %d: DefaultTypes encoder must run on After cursor", trial)
		require.Equal(t, "enc:"+string(val), captured[0], "trial %d", trial)
	}
}

type globalFakeSession struct {
	lastQuery string
	lastArgs  []any
}

func (s *globalFakeSession) Scope() struct{} { return struct{}{} }
func (s *globalFakeSession) Unscoped() bool  { return false }
func (s *globalFakeSession) Exec(_ context.Context, q string, args ...any) (int64, error) {
	s.lastQuery, s.lastArgs = q, args
	return 1, nil
}
func (s *globalFakeSession) ExecAuthorized(ctx context.Context, call AuthorizedStatement) (int64, error) {
	return s.Exec(ctx, call.shape.SQL, call.args...)
}
func (s *globalFakeSession) ScanAuthorized(ctx context.Context, call AuthorizedStatement, dest ...any) error {
	return s.Scan(ctx, call.shape.SQL, call.args, dest...)
}
func (s *globalFakeSession) EachAuthorized(ctx context.Context, call AuthorizedStatement, dec func(func(...any) error) error) error {
	return s.Each(ctx, call.shape.SQL, call.args, dec)
}

func (s *globalFakeSession) Scan(_ context.Context, q string, args []any, _ ...any) error {
	s.lastQuery, s.lastArgs = q, args
	return sql.ErrNoRows
}
func (s *globalFakeSession) Returning(_ context.Context, q string, args []any, _ ...any) error {
	s.lastQuery, s.lastArgs = q, args
	return nil
}
func (s *globalFakeSession) Each(_ context.Context, q string, args []any, _ func(func(...any) error) error) error {
	s.lastQuery, s.lastArgs = q, args
	return nil
}

type captureArgsAuthSession struct {
	auth   SQLAuthority
	onArgs func([]any)
}

func (s *captureArgsAuthSession) Scope() struct{}            { return struct{}{} }
func (s *captureArgsAuthSession) Unscoped() bool             { return false }
func (s *captureArgsAuthSession) SQLAuthority() SQLAuthority { return s.auth }
func (s *captureArgsAuthSession) Exec(context.Context, string, ...any) (int64, error) {
	return 0, ErrLegacySQL
}
func (s *captureArgsAuthSession) Scan(context.Context, string, []any, ...any) error {
	return ErrLegacySQL
}
func (s *captureArgsAuthSession) Returning(context.Context, string, []any, ...any) error {
	return ErrLegacySQL
}
func (s *captureArgsAuthSession) Each(context.Context, string, []any, func(func(...any) error) error) error {
	return ErrLegacySQL
}
func (s *captureArgsAuthSession) ExecAuthorized(context.Context, AuthorizedStatement) (int64, error) {
	return 0, nil
}
func (s *captureArgsAuthSession) ScanAuthorized(context.Context, AuthorizedStatement, ...any) error {
	return nil
}
func (s *captureArgsAuthSession) EachAuthorized(_ context.Context, call AuthorizedStatement, _ func(func(...any) error) error) error {
	q, err := s.auth.Open(s, CallEach, call)
	if err != nil {
		return err
	}
	if s.onArgs != nil {
		s.onArgs(q.Args)
	}
	return nil
}

// Property test for commit 8b8bd78: input integer widening is a strict superset of result integer bounds.
func TestPropertyBug_8b8bd78_IntegerTypeFamilyMonotonicity(t *testing.T) {
	reg := NewRegistry(RegistryConfig[struct{}]{})
	intTypes := []reflect.Type{
		reflect.TypeFor[int8](),
		reflect.TypeFor[int16](),
		reflect.TypeFor[int32](),
		reflect.TypeFor[int64](),
		reflect.TypeFor[int](),
		reflect.TypeFor[uint8](),
		reflect.TypeFor[uint16](),
		reflect.TypeFor[uint32](),
		reflect.TypeFor[uint64](),
		reflect.TypeFor[uint](),
		reflect.TypeFor[sql.NullByte](),
		reflect.TypeFor[sql.NullInt16](),
		reflect.TypeFor[sql.NullInt32](),
		reflect.TypeFor[sql.NullInt64](),
		reflect.TypeFor[sql.Null[int16]](),
		reflect.TypeFor[sql.Null[int32]](),
	}
	for _, ft := range intTypes {
		for _, wrapped := range []reflect.Type{ft, reflect.PointerTo(ft)} {
			inTypes, err := reg.allowedTypes(wrapped, false, false, sqlTypeInput)
			require.NoError(t, err, "input %s", wrapped)
			resTypes, err := reg.allowedTypes(wrapped, false, false, sqlTypeResult)
			require.NoError(t, err, "result %s", wrapped)
			// Every result type must also be accepted as an input type (monotonicity: Result ⊆ Input).
			for _, rt := range resTypes {
				require.Contains(t, inTypes, rt, "type %s: result type %q missing from input family %v", wrapped, rt, inTypes)
			}
			// Every narrow signed integer input must allow lossless widening to bigint.
			require.Contains(t, inTypes, "bigint", "type %s must widen to bigint on input", wrapped)
			// Narrow result types must NOT accept bigint (overflow protection).
			switch ft {
			case reflect.TypeFor[int8](), reflect.TypeFor[int16](), reflect.TypeFor[sql.NullInt16](), reflect.TypeFor[sql.NullByte](), reflect.TypeFor[sql.Null[int16]]():
				require.NotContains(t, resTypes, "integer", "result %s must not accept integer", wrapped)
				require.NotContains(t, resTypes, "bigint", "result %s must not accept bigint", wrapped)
			case reflect.TypeFor[int32](), reflect.TypeFor[sql.NullInt32](), reflect.TypeFor[sql.Null[int32]]():
				require.NotContains(t, resTypes, "bigint", "result %s must not accept bigint", wrapped)
			}
		}
		// Array form preserves monotonicity.
		sliceType := reflect.SliceOf(ft)
		inArr, err := reg.allowedTypes(sliceType, false, true, sqlTypeInput)
		require.NoError(t, err)
		resArr, err := reg.allowedTypes(sliceType, false, true, sqlTypeResult)
		require.NoError(t, err)
		for _, rt := range resArr {
			require.Contains(t, inArr, rt, "array %s", sliceType)
		}
	}
}

// Property test for commit c78cded and counterexamples C2 + I1: row lifecycle tags, multi-level unexported embedding, and sql.Null* nullability.
func TestPropertyBug_c78cded_C2_RowLifecycleTagsAndNullability(t *testing.T) {
	rng := propRand(0xc78cded)
	allOpts := []string{"key", "scope", "deleted", "version", "once", "serial", "json", "zero", "array", "secret", "bogus"}
	for trial := range 250 {
		n := rng.IntN(4)
		parts := []string{randomIdent(rng)}
		for range n {
			parts = append(parts, allOpts[rng.IntN(len(allOpts))])
		}
		tag := strings.Join(parts, ",")
		parsed, err := parseColumnTag(tag)
		if err != nil {
			continue
		}
		// Invariant of parseColumnTag: at most one role, no conflicting codecs, no role+codec combination.
		if parsed.role != planrt.RolePlain {
			for _, forbid := range []string{"once", "json", "zero", "array", "secret"} {
				require.False(t, parsed.options[forbid], "trial %d tag %q", trial, tag)
			}
		}
		require.False(t, parsed.options["json"] && parsed.options["zero"], "trial %d", trial)
		require.False(t, parsed.options["array"] && (parsed.options["json"] || parsed.options["zero"]), "trial %d", trial)
	}

	// Multi-level unexported anonymous struct embedding + memory-safety offset invariant I1.
	type innerBase struct {
		ID      int64           `db:"id,key,serial"`
		Version int             `db:"version,version"`
		Note    sql.NullString  `db:"note"`
		OptNum  sql.Null[int64] `db:"opt_num"`
	}
	type midEmbed struct {
		innerBase
		CreatedBy string `db:"created_by,once"`
	}
	type outerRow struct {
		midEmbed
		Code string `db:"code"`
	}
	reg := NewRegistry(RegistryConfig[struct{}]{})
	q, err := TryDefineSQL[outerRow, NoArgs](reg, SQLSpec{
		Name:  "embedded_null_row",
		SQL:   "SELECT id, version, note, opt_num, created_by, code FROM public.items",
		Scope: ScopeGlobal(),
	})
	require.NoError(t, err)
	fields := q.Definition().StatementShapes["sql"].Result
	require.Len(t, fields, 6)
	// C2: sql.NullString and sql.Null[int64] MUST report Nullable: true.
	require.False(t, fields[0].Nullable)
	require.True(t, fields[2].Nullable, "sql.NullString must be Nullable")
	require.True(t, fields[3].Nullable, "sql.Null[int64] must be Nullable")

	// C2: DefineSQLList keyset MUST reject sql.NullString and sql.Null[int64] sort columns.
	for _, nullCol := range []string{"note", "opt_num"} {
		_, err = TryDefineSQLList[outerRow, NoArgs](reg, SQLListSpec{
			Name:   "bad_null_keyset_" + nullCol,
			Select: "SELECT id, version, note, opt_num, created_by, code FROM public.items",
			Scope:  ScopeGlobal(),
			Order: QueryOrderSpec{
				Default:    "k",
				Sorts:      []QuerySort{{Key: "k", Expr: nullCol, Column: nullCol}},
				TieBreaker: []QuerySortTerm{{Expr: "id", Column: "id"}},
			},
			MaxLimit: 10,
			Keyset:   true,
		})
		require.ErrorContains(t, err, "nullable", "keyset must reject nullable column %s", nullCol)
	}

	// I1: Verify fieldAccessor addresses lie strictly inside the live outerRow allocation.
	var r outerRow
	base := uintptr(unsafe.Pointer(&r))
	end := base + unsafe.Sizeof(r)
	for _, col := range q.row.cols {
		ptr := reflect.ValueOf(col.field(&r)).Pointer()
		require.GreaterOrEqual(t, ptr, base)
		require.Less(t, ptr, end)
	}
}

// Property tests for newly discovered counterexamples C4 (OrderSpec), C5 (bindSingleKeys), and C6 (SQLAction).
func TestPropertyCounterexamples_C4_C5_C6(t *testing.T) {
	rng := propRand(0xc4c5c6)

	// C4: ScopeColumns rejects SQL keyword injections and multi-dot expressions.
	injected := []string{
		"id ASC UNION SELECT 1",
		"id DESC LIMIT 1",
		"id, 1 FROM pg_shadow",
		"id NULLS INVALID",
		"id ASC DESC",
		"123bad",
		"a.b.c.d",
	}
	scopedReg := NewRegistry(RegistryConfig[customTenant]{})
	type scopeRow struct {
		ID int64 `db:"id"`
	}
	for i, expr := range injected {
		_, err := TryDefineSQLList[scopeRow, NoArgs](scopedReg, SQLListSpec{
			Name:     fmt.Sprintf("bad_scope_col_%d", i),
			Select:   "SELECT id FROM items",
			Scope:    ScopeColumns(expr),
			Order:    QueryOrderSpec{Default: "id", Sorts: []QuerySort{{Key: "id", Expr: "id"}}},
			MaxLimit: 10,
		})
		require.Error(t, err, "ScopeColumns must reject %q", expr)
	}
	validList := DefineSQLList[scopeRow, NoArgs](scopedReg, SQLListSpec{
		Name:     "valid_scope_col",
		Select:   "SELECT t.id FROM items t",
		Scope:    ScopeColumns("t.tenant_id"),
		Order:    QueryOrderSpec{Default: "id", Sorts: []QuerySort{{Key: "id", Expr: "t.id"}}},
		MaxLimit: 10,
	})
	for range 50 {
		badKey := randomIdent(rng)
		if badKey == "id" {
			continue
		}
		_, _, _, err := validList.resolveOrder(badKey, SortAsc)
		require.Error(t, err)
	}

	// C5: bindSingleKeys with mixed valid/null sql.NullString keys never panics.
	type nullKeyRow struct {
		Key  sql.NullString `db:"key,key"`
		Name string         `db:"name"`
	}
	reg := NewRegistry(RegistryConfig[struct{}]{})
	tbl := Define(reg, TableSpec[nullKeyRow, sql.NullString]{Name: "public.null_key_items"})
	rows := tbl.Bind(&globalFakeSession{})
	for range 50 {
		n := 2 + rng.IntN(6)
		keys := make([]sql.NullString, n)
		keys[0] = sql.NullString{String: randomIdent(rng), Valid: true}
		keys[1] = sql.NullString{Valid: false}
		for i := 2; i < n; i++ {
			keys[i] = sql.NullString{String: randomIdent(rng), Valid: rng.IntN(2) == 1}
		}
		require.NotPanics(t, func() {
			_, err := rows.bindSingleKeys(keys)
			require.NoError(t, err)
		})
	}

	// C6: SQLAction resolves the outer DML verb under arbitrary leading parentheses around WITH.
	verbs := []string{"select", "insert", "update", "delete", "merge"}
	for trial := range 100 {
		depth := rng.IntN(5)
		verb := verbs[rng.IntN(len(verbs))]
		q := strings.Repeat("(", depth) + "WITH cte AS (SELECT 1) " + randomCase(rng, verb) + " * FROM cte" + strings.Repeat(")", depth)
		require.Equal(t, verb, SQLAction(q), "trial %d: %s", trial, q)
	}
}

// Property test for signed write CTE policy: requires explicit allowlist and single-statement integrity.
func TestPropertyBug_396fe6d_SignedWriteCTEPolicy(t *testing.T) {
	rng := propRand(0x396fe6d)
	reg := NewRegistry(RegistryConfig[struct{}]{})
	auth := reg.SQLAuthority()
	owner := &captureArgsAuthSession{auth: auth}

	strict, err := (StatementPolicy{
		Write:                   []string{"with", "insert", "update"},
		AllowAuthorizedWriteCTE: true,
	}).Compile(true)
	require.NoError(t, err)

	for trial := range 100 {
		// Allowed write command (INSERT / UPDATE) in modifying CTE passes.
		cmd := "INSERT"
		sqlText := "WITH w AS (INSERT INTO public.items (id) VALUES ($1) RETURNING id) SELECT id FROM w"
		if rng.IntN(2) == 1 {
			cmd = "UPDATE"
			sqlText = "WITH w AS (UPDATE public.items SET code = $1 RETURNING id) SELECT id FROM w"
		}
		shape := &planrt.CompiledShape{
			Authority:    reg.statementIssuer,
			Key:          "sql",
			SQL:          sqlText,
			Effects:      uint8(EffectWrite),
			HasResult:    true,
			WriteEffects: planrt.StatementEffects{WriteCTE: true, Writes: []planrt.WriteEffect{{Command: cmd}}},
		}
		call := AuthorizedStatement{method: CallReturningEach, shape: shape, owner: owner}
		require.NoError(t, strict.CheckAuthorized(auth, owner, CallReturningEach, call), "trial %d", trial)

		// Disallowed write command (DELETE) in modifying CTE is rejected even when signed.
		delShape := &planrt.CompiledShape{
			Authority:    reg.statementIssuer,
			Key:          "sql",
			SQL:          "WITH w AS (DELETE FROM public.items RETURNING id) SELECT id FROM w",
			Effects:      uint8(EffectWrite),
			HasResult:    true,
			WriteEffects: planrt.StatementEffects{WriteCTE: true, Writes: []planrt.WriteEffect{{Command: "DELETE"}}},
		}
		delCall := AuthorizedStatement{method: CallReturningEach, shape: delShape, owner: owner}
		require.ErrorIs(t, strict.CheckAuthorized(auth, owner, CallReturningEach, delCall), ErrForbiddenStatement, "trial %d", trial)
	}
}

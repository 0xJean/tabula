package tabula

import (
	"context"
	"testing"

	"github.com/0xJean/tabula/internal/pgstmt"
	"github.com/0xJean/tabula/internal/planrt"
)

const (
	benchMediumQuery = `SELECT i.id, i.tenant_id, i.code, i.name, i.amount, i.created_by, i.version
FROM public.items AS i
WHERE i.tenant_id = $1 AND i.code = $2 AND i.deleted_at IS NULL
ORDER BY i.created_at DESC, i.id DESC
LIMIT $3 OFFSET $4`

	benchNamedQuery = `SELECT i.id, i.tenant_id, i.code, i.name, i.amount, i.created_by, i.version
FROM public.items AS i
WHERE i.tenant_id = @tenant_id AND i.code = @code AND i.amount >= @min_amount AND i.deleted_at IS NULL
ORDER BY i.id DESC
LIMIT @limit`
)

func BenchmarkPGStmtLex(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		toks := pgstmt.Lex(benchMediumQuery)
		if len(toks) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkPGStmtRewriteNamedSQL(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		q, params, err := pgstmt.RewriteNamedSQL(benchNamedQuery, false)
		if err != nil || len(params) != 4 || q == "" {
			b.Fatal(err)
		}
	}
}

func BenchmarkGuardNoSessionEscape(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if err := GuardNoSessionEscape(benchMediumQuery); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNewSessionGuard(b *testing.B) {
	guard, err := NewSessionGuard(SessionGuardConfig{
		VariablePrefixes:           []string{"demo.scope", "demo.mode", "lock_timeout", "statement_timeout"},
		ForbidRole:                 true,
		ForbidSessionAuthorization: true,
		ForbidSetConfig:            true,
		ForbidVariableReads:        true,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := guard(benchMediumQuery); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStatementGuardCheck(b *testing.B) {
	guard, err := (StatementPolicy{
		Read:  []string{"select", "with"},
		Write: []string{"insert", "update", "delete", "with"},
	}).Compile(true)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := guard.Check("Scan", benchMediumQuery); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSQLFingerprint(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		fp := SQLFingerprint(benchMediumQuery)
		if len(fp) != 12 {
			b.Fatal(fp)
		}
	}
}

func BenchmarkSQLAction(b *testing.B) {
	const cteSQL = "WITH live AS (SELECT id FROM public.items WHERE deleted_at IS NULL) SELECT id FROM live"
	b.ReportAllocs()
	for b.Loop() {
		if act := SQLAction(cteSQL); act != "select" {
			b.Fatal(act)
		}
	}
}

type benchAuthSession struct {
	benchSession
	auth SQLAuthority
}

func (s *benchAuthSession) SQLAuthority() SQLAuthority { return s.auth }
func (s *benchAuthSession) ExecAuthorized(ctx context.Context, call AuthorizedStatement) (int64, error) {
	q, err := s.auth.Open(s, CallExec, call)
	if err != nil {
		return 0, err
	}
	return s.Exec(ctx, q.Query, q.Args...)
}
func (s *benchAuthSession) ScanAuthorized(ctx context.Context, call AuthorizedStatement, dest ...any) error {
	q, err := s.auth.Open(s, CallScan, call)
	if err != nil {
		return err
	}
	return s.Scan(ctx, q.Query, q.Args, dest...)
}
func (s *benchAuthSession) EachAuthorized(ctx context.Context, call AuthorizedStatement, visit func(func(...any) error) error) error {
	q, err := s.auth.Open(s, CallEach, call)
	if err != nil {
		return err
	}
	return s.Each(ctx, q.Query, q.Args, visit)
}

func BenchmarkDefineSQLAll100(b *testing.B) {
	type args struct {
		Code      string `db:"code"`
		MinAmount int64  `db:"min_amount"`
		Limit     int    `db:"limit"`
	}
	reg := NewRegistry(RegistryConfig[customTenant]{
		ScopeID: func(s customTenant) any { return string(s) },
	})
	q := DefineSQL[benchRow, args](reg, SQLSpec{
		Name:  "bench_items_by_code",
		SQL:   benchNamedQuery,
		Scope: ScopeParam("tenant_id"),
	})
	sess := &benchAuthSession{
		benchSession: benchSession{rows: make([][]any, 100)},
		auth:         reg.SQLAuthority(),
	}
	bound := q.Bind(sess)
	ctx := b.Context()
	in := args{Code: "ITEM-001", MinAmount: 100, Limit: 100}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, err := bound.All(ctx, in)
		if err != nil || len(out) != 100 {
			b.Fatal(err)
		}
	}
}

func BenchmarkDefineSQLBindArgs(b *testing.B) {
	type args struct {
		Code      string `db:"code"`
		MinAmount int64  `db:"min_amount"`
		Limit     int    `db:"limit"`
	}
	reg := NewRegistry(RegistryConfig[customTenant]{
		ScopeID: func(s customTenant) any { return string(s) },
	})
	q := DefineSQL[benchRow, args](reg, SQLSpec{
		Name:  "bench_bind_args",
		SQL:   benchNamedQuery,
		Scope: ScopeParam("tenant_id"),
	})
	sess := &benchAuthSession{auth: reg.SQLAuthority()}
	in := args{Code: "ITEM-001", MinAmount: 100, Limit: 100}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		vals, sec, err := q.plan.bindValues(sess, &in)
		if err != nil || len(vals) != 4 || len(sec) != 4 {
			b.Fatal(err)
		}
	}
}

func BenchmarkStatementGuardCheckAuthorized(b *testing.B) {
	guard, err := (StatementPolicy{
		Read:  []string{"select", "with"},
		Write: []string{"insert", "update", "delete", "with"},
	}).Compile(true)
	if err != nil {
		b.Fatal(err)
	}
	reg := NewRegistry(RegistryConfig[struct{}]{})
	auth := reg.SQLAuthority()
	owner := &benchAuthSession{auth: auth}
	shape := &planrt.CompiledShape{
		Authority: reg.statementIssuer,
		Key:       "sql",
		SQL:       benchMediumQuery,
		Effects:   uint8(EffectRead),
		HasResult: true,
	}
	call := AuthorizedStatement{method: CallScan, shape: shape, owner: owner}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := guard.CheckAuthorized(auth, owner, CallScan, call); err != nil {
			b.Fatal(err)
		}
	}
}

package stdsql

import (
	"context"
	"testing"

	"github.com/0xJean/tabula"
)

func BenchmarkSessionOpenAuthorized(b *testing.B) {
	type itemRow struct {
		ID int64 `db:"id,key"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{
		Deny: tabula.DenyLegacySQL,
	})
	q := tabula.DefineSQL[itemRow, tabula.NoArgs](reg, tabula.SQLSpec{
		Name: "bench_open_auth",
		SQL: `SELECT i.id
FROM public.items AS i
WHERE i.deleted_at IS NULL
ORDER BY i.id DESC
LIMIT 50`,
		Scope: tabula.ScopeGlobal(),
	})

	compiled, err := compilePolicy(ScopePolicy[struct{}]{
		ManagedVars: []string{"demo.scope", "demo.mode"},
	}, RunnerOptions{
		Role:            "scope_reader",
		ReadOnly:        true,
		SingleStatement: true,
		Statements: tabula.StatementPolicy{
			Read:  []string{"select", "with"},
			Write: []string{"insert", "update", "delete", "with"},
		},
		SQLAuthority: reg.SQLAuthority(),
	})
	if err != nil {
		b.Fatal(err)
	}

	sess := &Session[struct{}]{
		mu:           new(statementLock),
		readOnly:     true,
		authority:    reg.SQLAuthority(),
		statements:   compiled.statements,
		builtInGuard: compiled.builtInGuard,
		userGuard:    compiled.userGuard,
		guardCache:   compiled.guardCache,
		readQueries:  readQueries{guard: compiled.guard},
	}

	// Capture an AuthorizedStatement once by executing through a capturing wrapper.
	var captured tabula.AuthorizedStatement
	capSess := &captureAuthSession{Session: sess, onEach: func(c tabula.AuthorizedStatement) { captured = c }}
	_, _ = q.Bind(capSess).All(b.Context(), tabula.NoArgs{})
	if captured.Method() == 0 {
		b.Fatal("failed to capture AuthorizedStatement")
	}

	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		res, err := sess.openAuthorized(ctx, capSess, tabula.CallEach, captured)
		if err != nil || res.Query == "" {
			b.Fatal(err)
		}
	}
}

type captureAuthSession struct {
	*Session[struct{}]
	onEach func(tabula.AuthorizedStatement)
}

func (c *captureAuthSession) EachAuthorized(_ context.Context, call tabula.AuthorizedStatement, _ func(func(...any) error) error) error {
	c.onEach(call)
	return nil
}

# Choosing a Tabula API

Tabula offers three active SQL entry points on top of one shared `*tabula.Registry[S]`, `SQLAuthority`, `SessionGuard`, observability pipeline and `sqlcheck` verifier. Pick the lightest tier that satisfies your query's needs.

## Decision matrix by task

| Task | Recommended API | Package | Why |
| --- | --- | --- | --- |
| Primary-key lookup, lock, insert, optimistic update, soft delete, controlled upsert, `CopyFrom` | `tabula.Define` + `Table.Bind(s)` (`Get`, `Lock`, `Insert`, `Save`, `Set`, `Delete`, `Upsert`) | `tabula` | Zero hand-written SQL for single-table lifecycle operations; enforces `once`, `version`, `scope`, `deleted`, `coalesce` read projections, `WriteMode`, and optional `OmitDefaultStatements` automatically. |
| Static lookups, standalone inserts, conditional partial updates (including CAS), non-PK deletes, and partial-index upserts on a `Table` | `tabula.DefineLookup`, `tabula.DefineInsert`, `tabula.DefinePatch`, `tabula.DefineDeleteBy`, `Table.DefineUpsert` (`ConflictIsNull`/`ConflictIsNotNull`, `.Definition()`) | `tabula` | Compiles immutable SQL at init time from declared columns and typed structs; inherits `RelationScope`, soft-delete filters, and `coalesce` projections; exports exact per-statement `Definition` privileges and `StatementShape` metadata under `SQLAuthority`. |
| Joins, CTEs, aggregates, window queries, `RETURNING` writes, `MERGE`, `COLLATE`, advisory locks | `tabula.DefineSQL`, `DefineSQLExec`, `DefineSQLReturning` | `tabula` | Write ordinary PostgreSQL with `@name` parameters and `[Row, Args]` structs; verified against PostgreSQL via `sqlcheck` without executing writes, compatible with `DenyLegacySQL`. |
| Filtered, sorted, offset or keyset-paginated list endpoints | `tabula.DefineSQLList` | `tabula` | Registers finite filter/sort/pagination variants from named `@name` SQL fragments with automatic `Count` and `KeysetPage.Next` support under `SQLAuthority`. |
| Programmatic query/write composition, finite filter/assignment families, catalog-proven keyset cursors, or AST-derived column-level privileges | `plan.MapTable`, `plan.DefineTableRead`, `plan.DefineRead`, `plan.DefineExists`, `plan.DefineWrite`, `plan.DefineReturning`, `plan.DefineTableReturning`, `plan.DefineRoutine`, `plan.DefineAdvisoryLock` | `tabula/plan` | Derives exact column-level `SELECT`/`INSERT`/`UPDATE`/`DELETE` grants, `pg_attribute.atttypmod` checks, conflict-arbiter proofs and keyset uniqueness premises directly from the Go AST. |
| Table-level vs column-level grant auditing and restricted-column read guards | `sqlcheck.GranularityTable`, `sqlcheck.GranularityAll`, `sqlcheck.CheckRestrictedSelectColumns` | `tabula/sqlcheck` | Pair `DefineSQL*` with `GranularityTable` for fast adoption, pair `DefineLookup`/`DefineInsert`/`DefinePatch`/`DefineDeleteBy`/`DefineUpsert` or `tabula/plan` with `GranularityAll` for minimum column ACLs per role, and guard sensitive columns from unintended `SELECT` or DML `RETURNING` projections. |

### Strict registered SQL by default

Every tier—fixed `Table` CRUD, `DefineSQL*`, and `tabula/plan`—compiles immutable statements at initialization time, signs calls through `Registry.SQLAuthority()`, and executes under `Deny: tabula.DenyLegacySQL` on both `stdsql` and `pgxdriver`. Legacy `v0.3` string-fragment helpers (`Filter`, `OrderSpec`, `View.DefineQuery`, `View.Statement`, `UpsertSpec.Where`) have been retired in favor of `DefineSQL*` and `tabula/plan`.

## How `tabula` and `tabula/plan` fit together

Both tiers register their compiled SQL and `StatementShape` metadata on the same `*tabula.Registry[S]`:

- Declare your `Registry`, `Table` (or `DefinePlanSource`), and `View` once in `tabula`.
- Use `tabula.Table` for primary-key operations, `tabula.DefineSQL*` for everyday explicit SQL, and import `github.com/0xJean/tabula/plan` only in packages that need AST composition or column-level privilege derivation.
- Pass `reg.SQLAuthority()` to `stdsql.NewRunner` or `pgxdriver.NewRunner` once; every `Table` fixed operation, `DefineSQL*` declaration, and `plan.Define*` declaration executes through the same `AuthorizedSession` channel.

## Minimal application binding

Most services wrap Tabula in one small internal `db` package that owns the scope type, registry, session key, runner and startup readiness check:

```go
package db

import (
	"context"
	"fmt"
	"strings"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/pgxdriver"
	"github.com/0xJean/tabula/sqlcheck"
	"github.com/jackc/pgx/v5/pgxpool"
)

type ScopeID int64

var (
	sessionKey = tabula.NewSessionKey()
	Registry   = tabula.NewRegistry(tabula.RegistryConfig[ScopeID]{
		SessionKey:   sessionKey,
		Deny:         tabula.DenyLegacySQL | tabula.DenyDelete,
		TypeFamilies: []tabula.TypeFamily{tabula.TypeFamilyOf[ScopeID]("bigint")},
	})
)

type Item struct {
	ID      int64   `db:"id,key,serial"`
	ScopeID ScopeID `db:"scope_id,scope"`
	Code    string  `db:"code"`
	Name    string  `db:"name"`
	Version int     `db:"version,version"`
}

var Items = tabula.Define(Registry, tabula.TableSpec[Item, int64]{
	Name: "public.items",
})

type CodeArgs struct {
	Code string `db:"code"`
}

var FindItemByCode = tabula.DefineSQL[Item, CodeArgs](Registry, tabula.SQLSpec{
	Name:  "items.by_code",
	SQL:   `SELECT id, scope_id, code, name, version FROM public.items WHERE scope_id = @scope_id AND code = @code`,
	Scope: tabula.ScopeParam("scope_id"),
})

func NewRunner(pool *pgxpool.Pool, role string) (*pgxdriver.Runner[ScopeID], error) {
	policy := pgxdriver.ScopePolicy[ScopeID]{
		ManagedVars: []string{"demo.scope"},
		ScopeVars:   func(id ScopeID) map[string]string { return map[string]string{"demo.scope": fmt.Sprintf("%d", id)} },
	}
	return pgxdriver.NewRunner(pool, policy, pgxdriver.RunnerOptions{
		Role:         role,
		SessionKey:   sessionKey,
		SQLAuthority: Registry.SQLAuthority(),
	})
}

func VerifyAtStartup(ctx context.Context, pool *pgxpool.Pool, role string) error {
	// Verify all registered table and DefineSQL* statements against PostgreSQL without executing writes.
	defs := append(Registry.Defined(), sqlcheck.ViewsToDefinitions(Registry.DefinedViews())...)
	findings, err := sqlcheck.VerifyStatementsUsing(ctx, pgxdriver.SQLVerifier(pool), defs, role)
	if err != nil {
		return err
	}
	if len(findings) > 0 {
		return fmt.Errorf("sqlcheck: %s", strings.Join(findings, "; "))
	}
	return nil
}
```

Add `github.com/0xJean/tabula/plan` later only if a specific repository needs AST-derived column grants, finite query/mutation families, or catalog-verified keyset continuation proofs.

# Tabula Cookbook

Practical recipes showing how applications bind and use Tabula without an ORM.

For nested reads, use the [query composition guide](QUERY-COMPOSITION.md). The
[window guide](WINDOWS.md) covers frames, result pagination and multiple lock
targets. The [typed write guide](TYPED-WRITES.md) covers defaults, conflicts,
matching sources, modifying common tables, returned rows and finite batches.

## Named-parameter SQL with struct scanning

Register explicit PostgreSQL statements using `@name` placeholders and typed `[Row, Args]` structs. These declarations share the same `Registry`, `SQLAuthority` (`DenyLegacySQL`), `SessionGuard`, observability redaction (`db:",secret"`), and `sqlcheck` verification chain as typed plans while keeping boilerplate minimal. Result `Row` structs (directly or via anonymous struct embedding) may also reuse table structs declared for `Define`: table lifecycle tag options (`key`, `scope`, `deleted`, `version`, `once`, `serial`) are validated with the same rules as `Define` and treated as read-scan no-ops, while `Args` accepts only `json`, `zero`, `array` and `secret`.

```go
type GroupID int64

type ItemRow struct {
	ID      int64    `db:"id"`
	Code    string   `db:"code"`
	Name    string   `db:"name"`
	Status  string   `db:"status"`
	Rank    int32    `db:"rank"`
	Note    string   `db:"note,zero"`
	Tags    []string `db:"tags,array"`
}

type InsertItemArgs struct {
	Code   string   `db:"code"`
	Name   string   `db:"name"`
	Status string   `db:"status"`
	Rank   int32    `db:"rank"`
	Note   *string  `db:"note,secret"`
	Tags   []string `db:"tags,array"`
}

type ItemIDArgs struct {
	ID int64 `db:"id"`
}

type ListItemsArgs struct {
	Status   *string `db:"status"`
	MinRank  *int32  `db:"min_rank"`
	HighOnly bool    `db:"high_only"`
}

type LockKeyArgs struct {
	Key int64 `db:"lock_key"`
}

// Register optional custom Go type families on the registry before DefineSQL*.
tabula.RegisterTypeFamily[GroupID](reg, "bigint")

var (
	insertItem = tabula.DefineSQLReturning[ItemRow, InsertItemArgs](reg, tabula.SQLSpec{
		Name: "items.insert",
		SQL: `INSERT INTO public.items (group_id, code, name, status, rank, note, tags)
VALUES (@group_id, @code, @name, @status, @rank, @note, @tags)
RETURNING id, code, name, status, rank, note, tags`,
		Scope: tabula.ScopeParam("group_id"),
	})

	getItem = tabula.DefineSQL[ItemRow, ItemIDArgs](reg, tabula.SQLSpec{
		Name:  "items.get",
		SQL:   `SELECT id, code, name, status, rank, note, tags FROM public.items WHERE group_id = @group_id AND id = @id`,
		Scope: tabula.ScopeParam("group_id"),
	})

	// FOR UPDATE is detected automatically and marks EffectRowLock (rejected on WithinReadOnly and Direct).
	lockItem = tabula.DefineSQL[ItemRow, ItemIDArgs](reg, tabula.SQLSpec{
		Name:  "items.lock",
		SQL:   `SELECT id, code, name, status, rank, note, tags FROM public.items WHERE id = @id FOR UPDATE`,
		Scope: tabula.ScopeByRLS(),
	})

	// Transaction-level advisory locks opt into DefineSQLExec via AdvisoryLock: true.
	acquireItemLock = tabula.DefineSQLExec[LockKeyArgs](reg, tabula.SQLSpec{
		Name:         "items.xact_lock",
		SQL:          `SELECT pg_advisory_xact_lock(@lock_key)`,
		Scope:        tabula.ScopeGlobal(),
		AdvisoryLock: true,
	})

	// Modifying CTEs returning rows use DefineSQLReturning (admitted under StatementPolicy.AllowAuthorizedWriteCTE).
	archiveItem = tabula.DefineSQLReturning[ItemRow, ItemIDArgs](reg, tabula.SQLSpec{
		Name: "items.archive",
		SQL: `WITH moved AS (
	DELETE FROM public.items WHERE group_id = @group_id AND id = @id
	RETURNING id, code, name, status, rank, note, tags
)
SELECT id, code, name, status, rank, note, tags FROM moved`,
		Scope: tabula.ScopeParam("group_id"),
	})

	// Dynamic lists register finite SQL variants for sqlcheck and execute solely via AuthorizedSession.
	listItems = tabula.DefineSQLList[ItemRow, ListItemsArgs](reg, tabula.SQLListSpec{
		Name:      "items.list",
		Select:    `SELECT id, code, name, status, rank, note, tags FROM public.items`,
		Where:     `group_id = @group_id`,
		CountBase: `SELECT count(*) FROM public.items`,
		Scope:     tabula.ScopeParam("group_id"),
		Filters: []tabula.SQLFilter{
			{Name: "status", SQL: `status = @status`},      // auto-inferred from *string @status
			{Name: "min_rank", SQL: `rank >= @min_rank`},   // auto-inferred from *int32 @min_rank
			{Name: "high", SQL: `rank >= 50`, When: "high_only"},
		},
		Order: tabula.QueryOrderSpec{
			Default:          "id",
			DefaultDirection: tabula.SortAsc,
			Sorts: []tabula.QuerySort{
				{Key: "id", Expr: "id", Column: "id"},
				{Key: "rank", Expr: "rank", Column: "rank"},
			},
			TieBreaker: []tabula.QuerySortTerm{{Expr: "id", Column: "id"}},
		},
		MaxLimit: 100,
		Keyset:   true,
	})
)
```

Execute bound handles against either `stdsql` or `pgxdriver`, including under `DenyLegacySQL`:

```go
created, err := insertItem.Bind(sess).One(ctx, InsertItemArgs{
	Code: "A-1", Name: "Alpha", Status: "open", Rank: 10, Tags: []string{"blue"},
})
found, ok, err := getItem.Bind(sess).First(ctx, ItemIDArgs{ID: created.ID})
status := "open"
rows, total, err := listItems.Bind(sess).List(ctx, ListItemsArgs{Status: &status}, tabula.QueryPage{
	Sort: "rank", Direction: tabula.SortDesc, Size: 20,
})
```

All `DefineSQL*` registrations appear in `reg.DefinedViews()` and each handle's `.Definition()`. Verify every registered statement—including parameter OIDs, exact positional column names, and domain-unwrapped column OIDs—against PostgreSQL with `pgxdriver.SQLVerifier` (non-executing for writes and returning statements):

```go
defs := sqlcheck.ViewsToDefinitions(reg.DefinedViews())
failures, err := sqlcheck.VerifyStatementsUsing(ctx, pgxdriver.SQLVerifier(pool), defs, "scope_reader")
```

## Static non-PK table plans, COALESCE projections and restricted-column checks

Use `TableSpec.OmitDefaultStatements`, `db:"...,coalesce"` (or `Column[T].CoalesceZero()`), `DefineLookup`, `DefineInsert`, `DefinePatch`, `DefineDeleteBy`, and `UpsertPlan.Definition()` (with optional `ConflictIsNull`/`ConflictIsNotNull` partial-index predicates) when a table needs init-compiled queries and writes with exact per-statement column privileges under `DenyLegacySQL`:

```go
type ScopeKey string

type Item struct {
	ID         int64      `db:"id,key,serial"`
	ScopeID    ScopeKey   `db:"scope_id"`
	Code       string     `db:"code"`
	ExtKey     *string    `db:"ext_key"`
	Region     string     `db:"region"`
	State      string     `db:"state"`
	Note       string     `db:"note,coalesce"`
	Rank       int16      `db:"rank,coalesce"`
	Active     bool       `db:"active,coalesce"`
	Tags       []string   `db:"tags,array,coalesce"`
	SecretHash string     `db:"secret_hash,coalesce,secret"`
	Version    int        `db:"version,version"`
	ReleasedAt *time.Time `db:"released_at"`
	DeletedAt  *time.Time `db:"deleted_at,deleted"`
}

type CodeRegionArgs struct {
	Code   string `db:"code"`
	Region string `db:"region"`
}

type AdvanceStateArgs struct {
	Code            string     `db:"code"`
	State           string     `db:"state"`
	ExpectedState   string     `db:"expected_state"`
	Note            string     `db:"note"`
	Version         int        `db:"version"`
	ExpectedVersion int        `db:"expected_version"`
	ReleasedAt      *time.Time `db:"released_at"`
}

type RegionArgs struct {
	Region string `db:"region"`
}

var (
	items = tabula.Define(reg, tabula.TableSpec[Item, int64]{
		Name:                  "public.items",
		RelationScope:         tabula.ByRLS(),
		AllowDelete:           true,
		OmitDefaultStatements: true,
	})

	lookupByCodeRegion = tabula.DefineLookup[Item, int64, CodeRegionArgs](items, "by_code_region", tabula.LookupSpec{
		Where: []string{"code", "region"},
		Order: "id ASC",
		Limit: 10,
	})

	insertItemPlan = tabula.DefineInsert(items, "insert_item", tabula.InsertSpec{
		Returning: []string{"id", "note"},
	})

	advanceItemState = tabula.DefinePatch[Item, int64, AdvanceStateArgs](items, "advance_state", tabula.PatchSpec{
		Set:   []string{"state", "note", "version", "released_at"},
		Where: []string{"code"},
		WhereParams: []tabula.ColumnParam{
			{Column: "state", Param: "expected_state"},
			{Column: "version", Param: "expected_version"},
		},
		IsNull: []string{"released_at"},
	})

	upsertItem = items.DefineUpsert("put_item", tabula.UpsertSpec{
		Conflict:          []string{"scope_id", "ext_key"},
		ConflictIsNull:    []string{"deleted_at"},
		ConflictIsNotNull: []string{"ext_key"},
		Update:            []string{"state", "note"},
		Returning:         []string{"id", "note"},
	})

	purgeDeletedByRegion = tabula.DefineDeleteBy[Item, int64, RegionArgs](items, "purge_deleted", tabula.DeleteSpec{
		Where:     []string{"region"},
		IsNotNull: []string{"deleted_at"},
	})
)
```

Execute bound handles with the same `stdsql` or `pgxdriver` session:

```go
err := insertItemPlan.Bind(sess).Exec(ctx, &newItem)        // populates newItem.ID and coalesced newItem.Note; fails on 23505
inserted, err := insertItemPlan.Bind(sess).ExecMany(ctx, batch)

row, err := lookupByCodeRegion.Bind(sess).One(ctx, CodeRegionArgs{Code: "A1", Region: "us"})
rows, err := lookupByCodeRegion.Bind(sess).All(ctx, CodeRegionArgs{Code: "A1", Region: "us"})
ok, err := lookupByCodeRegion.Bind(sess).Exists(ctx, CodeRegionArgs{Code: "A1", Region: "us"})
count, err := lookupByCodeRegion.Bind(sess).Count(ctx, CodeRegionArgs{Code: "A1", Region: "us"})

err = advanceItemState.Bind(sess).ExecOne(ctx, AdvanceStateArgs{
	Code: "A1", State: "done", ExpectedState: "open",
	Note: "verified", Version: 2, ExpectedVersion: 1, ReleasedAt: &now,
}) // returns tabula.ErrNotFound when the CAS predicate matches 0 rows

removed, err := purgeDeletedByRegion.Bind(sess).Exec(ctx, RegionArgs{Region: "eu"})
```

Bind each standalone `.Definition()` to its least-privilege database role and audit sensitive columns against accidental `SELECT` or DML `RETURNING` projections:

```go
work := sqlcheck.RoleStatements{}
work.AddDefinitions("scope_reader", lookupByCodeRegion.Definition())
work.AddDefinitions("scope_inserter", insertItemPlan.Definition())
work.AddDefinitions("scope_writer", advanceItemState.Definition(), upsertItem.Definition())
work.AddDefinitions("scope_cleaner", purgeDeletedByRegion.Definition())

findings, err := sqlcheck.VerifyRoleStatementsUsing(ctx, pgxdriver.SQLVerifier(pool), work)

violations := sqlcheck.CheckRestrictedSelectColumns(reg.Defined(), []sqlcheck.RestrictedColumnRule{
	{
		Relation:          "public.items",
		Column:            "secret_hash",
		AllowedStatements: []string{"public.items.by_code_region"},
	},
})
```

## Operation savepoints

Both transaction sessions implement `tabula.OperationSession[S]`. `WithinOperation` receives a sealed child and a fresh callback context. Execute the whole operation through that child; returning an error or panicking rolls its changes back while preserving earlier transaction work. Parent and sibling handles remain reserved until the operation ends. Nested operations use nested savepoints.

A decoder error must be returned from the operation callback. A result iterator must be finished before returning from the runner; when using `iter.Pull2`, call `stop`. An unfinished operation or failed cleanup makes the enclosing runner roll back instead of committing partial work. A write error encountered while draining after an iterator break matches `ErrUnobservedWrite` and also prevents commit. Successful draining after a break keeps the declared write intact; use `All` when all returned rows and errors must be consumed directly. Direct pools do not provide this write capability.

## 1. Setup with `stdsql` and a row-scope / RLS plug-in

```go
type TenantID string

var reg = tabula.NewRegistry(tabula.RegistryConfig[TenantID]{
    RequireSealed: true,
    ScopeID:       func(t TenantID) any { return string(t) },
    ScopeLog:      func(t TenantID) string { return string(t) },
    ArrayArg:      pqdriver.Array,
    ArrayColumn:   pqdriver.ArrayColumn,
})

key := tabula.NewSessionKey()
runner, err := stdsql.NewRunner(db, stdsql.ScopePolicy[TenantID]{
    ManagedVars: []string{"demo.tenant"},
    ScopeVars: func(tenant TenantID) map[string]string {
        return map[string]string{"demo.tenant": string(tenant)}
    },
    ScopeLog: func(t TenantID) string { return string(t) },
}, stdsql.RunnerOptions{
    Role:        "scope_user",
    RequireRole: true,
    SessionKey:  key,
    Timeouts: stdsql.Timeouts{
        Lock:              time.Second,
        Statement:         5 * time.Second,
        IdleInTransaction: 10 * time.Second,
        Transaction:       30 * time.Second,
    },
    Log: tabula.LogConfig{
        Logger:        logger,
        Level:         tabula.LogSlow,
        SlowThreshold: 200 * time.Millisecond,
        Values:        tabula.ValuesNever,
    },
})
if err != nil {
    return err
}
if err := reg.Seal(key); err != nil {
    return err
}
```

For single-scope applications, pass `stdsql.NoScopePolicy()` and `stdsql.RunnerOptions{}` with scope type `struct{}`.

A runner that accepts only application reads and writes can set `RunnerOptions.Statements`. For example, allow `select` on `Scan` and `Each`, and `insert`, `update` and `delete` on `Exec` and `Returning`. Set `RequireReturning` when a write that scans a row must explicitly return one. The runner checks each statement locally, including descriptor-generated SQL. [Configuration example](MIGRATION.md#from-v035-to-v036)

## 2. Single-table CRUD with optimistic locking and `once` protection

```go
type Entry struct {
    ID           int64      `db:"id,key,serial"`
    Tenant       TenantID   `db:"tenant_id,scope"`
    Code         string     `db:"code"`
    Status       string     `db:"status"`
    CreatedAt    time.Time  `db:"created_at,once"`
    PasswordHash string     `db:"password_hash,secret"`
    CreatedBy    string     `db:"created_by,once"`
    Version      int        `db:"version,version"`
    DeletedAt    *time.Time `db:"deleted_at,deleted"`
}

var entries = tabula.Define(reg, tabula.TableSpec[Entry, int64]{
    Name:  "public.entries",
    Order: "id ASC",
})
```

Inside `runner.Within(ctx, tenant, ...)`:

```go
r := entries.Bind(sess)
row, err := r.Lock(ctx, id) // FOR UPDATE; remembers once columns
if err != nil { return err }
if row == nil { return ErrRecordMissing } // application error
row.Code = "updated"
row.Version++
err = r.Save(ctx, *row) // checks version CAS and once columns
```

### Give an update role access to two columns

```go
var editable = tabula.Define(reg, tabula.TableSpec[Entry, int64]{
    Name:          "public.entries",
    WriteMode:     tabula.WriteUpdateOnly,
    UpdateColumns: []string{"code", "version"},
})
```

A locked entry can be saved with a new code and an incremented version. The generated `UPDATE` assigns those two columns. The role needs `SELECT` on the declared columns for the lock and `UPDATE (code, version)` for the save. [Table write modes](AUTHORIZATION.md#table-write-modes)

## 3. Conditional state transitions (`UpdateWhere` / `SetWhere`)

```go
change := Entry{ID: id, Tenant: sess.Scope(), Status: "published"}
matched, err := r.SetWhere(ctx, change, []string{"status"}, "status = ?", "draft")
if err != nil {
    return err
}
if !matched {
    // zero rows is not an error — handle concurrent transition cleanly
}
```

## 4. Controlled Upsert (`DefineUpsert` + `Upsert`)

```go
var upsertConfig = configs.DefineUpsert("upsert_key", tabula.UpsertSpec{
    Conflict:  []string{"tenant_id", "config_key"},
    Update:    []string{"config_value", "updated_at"},
    Returning: []string{"id", "updated_at"},
})

changed, err := configs.Bind(sess).Upsert(ctx, upsertConfig, &row)
```

`DefineUpsert` refuses `key`, `scope`, and `once` columns in `Update` at start-up and
registers the SQL into `Definition.Statements` so `sqlcheck` verifies it against PostgreSQL.

## 5. JOIN projection with nested `View` prefixes

```go
type JobPart struct {
    ID   int64  `db:"id"`
    Code string `db:"code"`
}
type GroupPart struct {
    Name string `db:"name,zero"`
}
type JobSummary struct {
    Job    JobPart    `db:"j_"`
    Group GroupPart `db:"g_"`
}

var jobView = tabula.DefineView(reg, tabula.ViewSpec[JobSummary]{
    Name: "public.job_summaries",
})

var listJobsSQL = jobView.Statement("list",
    "SELECT "+jobView.SelectAs(map[string]string{"j_": "j", "g_": "g"})+
        " FROM public.jobs j JOIN public.groups g ON g.id = j.group_id WHERE j.tenant_id = $1",
)
```

## 6. Keyset pagination without `OFFSET`

```go
page, err := r.ListKeyset(ctx, func(f *tabula.Filter) {
    f.AndIf(status != "", "status = ?", status)
    f.Range("created_at", fromTime, toTime)
}, tabula.KeysetListing{
    SortColumn: "created_at",
    Direction:  "DESC",
    After:      cursor, // nil for page 1; []any{last.CreatedAt, last.ID} for next page
    Limit:      20,
})
```

## 7. Serializable transactions with explicit retry

```go
err := runner.WithinRetryWith(ctx, tenant, tabula.RetryConfig{MaxAttempts: 3}, stdsql.RunOptions[TenantID]{
    TxOptions: &sql.TxOptions{Isolation: sql.LevelSerializable},
}, func(ctx context.Context, s *stdsql.Session[TenantID]) error {
    // Callback must be idempotent apart from database writes.
    return nil
})
```

## 8. High-throughput bulk inserts with `pgxdriver.CopyFrom`

For thousands of rows in one batch, `pgxdriver.CopyFrom` streams directly over PostgreSQL's
binary `COPY` protocol while reusing your `Table` descriptor and codecs:

```go
n, err := pgxdriver.CopyFrom(ctx, pgxSession, entries, batch)
```

On UTF8 databases, `CopyFrom` uses the names already normalized by the table descriptor. On every database, the driver handles ASCII segments and double-quoted segments locally. For example, `public."Éitems"` with column `"Élabel"` needs no name lookup even on LATIN1.

For other or unknown server encodings, the driver sends only unquoted non-ASCII schema, table and column segments to PostgreSQL for case folding in one query. In addition to the usual COPY grants, this lookup requires `EXECUTE` on `pg_catalog.parse_ident(text, boolean)` and `pg_catalog.unnest(anyarray)`. Reusing that descriptor in the same transaction reuses the successful result. A new transaction, a separate `NewSession` wrapper, or a nested pgx savepoint starts with an empty cache.

## 9. CI verification with `tabula check`

Keep the `--tabula:snapshot 2` first line when present. The renderer adds it when SQL contains lines that could be mistaken for snapshot metadata. Every statement in this format needs a `--tabula:statement-lines` line with a line count and a `checksum:` prefix on the CRC32 value. Regenerate the file after editing SQL. The checksum detects accidental edits and provides no authentication. Files without the version line use the legacy grammar.

Commit the rendered SQL snapshot from your tests (`sqlcheck.RenderSnapshot(reg.Defined())`),
then run the CLI built from the same Tabula revision against a migrated test database:

```sh
tabula check \
  --dsn "$POSTGRES_DSN" \
  --snapshot test/sqlprepare/testdata/defined-statements.sql \
  --role scope_user

# Also audit Row-Level Security (ENABLE + FORCE + RESTRICTIVE):
tabula check-rls \
  --dsn "$POSTGRES_DSN" \
  --schema public \
  --force \
  --restrictive
```

## 10. Stream a worker batch

```go
for job, err := range jobs.Bind(sess).Iter(ctx, nil, tabula.Listing{
    Order: "id", Size: 50, Lock: tabula.LockSkipLocked,
}) {
    if err != nil { return err }
    ids = append(ids, job.ID)
}
// The cursor is closed. Process the claimed IDs in the same transaction.
```

Starting a range executes one query in the bound session. Each yielded row comes from that cursor. A break releases it. Finish the range or break before issuing another statement on the same transaction. Both drivers return `tabula.ErrSessionBusy` while the cursor is open, including when another handle from `WithinShared` issues the statement. PostgreSQL retains row locks until the transaction ends. Streaming a locked table with `once` columns retains a snapshot per locked row. Unlocked exports decode one row at a time. For hand-written SQL over the table columns use `rows.SelectIter(ctx, query, args...)`. For a projection, use `view.Bind(sess).Iter(ctx, query, args...)`.

When pulling rows with `next, stop := iter.Pull2(seq)`, place `defer stop()` in the `Within` or `Savepoint` callback that consumes the rows, immediately after creating the iterator. Both drivers close a partially consumed database cursor on transaction or savepoint exit. With a live context, a later pull reports `ErrSessionClosed`. A canceled context keeps its cancellation error. Calling `stop` also releases the Go iterator and lets you reuse the transaction earlier.

## 11. Batch upserts and atomic updates

```go
changed, err := configs.Bind(sess).UpsertMany(ctx, upsertConfig, batch)
if err != nil { return err }
// changed counts the rows inserted or updated.
err = jobs.Bind(sess).SetExpr(ctx, jobID,
    tabula.Add("attempts", 1), tabula.SetNow("updated_at"))
```

`UpsertMany` reports inserted and updated rows. A conflict skipped by `DO NOTHING` or a plan predicate contributes zero. The batch omits a single-row plan's `RETURNING` list and leaves its input untouched. Each chunk fits the PostgreSQL bind limit. Propagate an error out of the runner callback to roll back earlier chunks. Ensure a `DO UPDATE` chunk contains each conflict key at most once, as required by PostgreSQL.

`SetExpr` checks the key, session scope, live-row predicate and affected row count. `Add` takes a bound numeric value. `SetNow` uses the database transaction timestamp. Both operate on declared, mutable payload columns.

## 12. Single-statement reads on a pool

```go
pool, err := stdsql.Direct("postgres", readURL, stdsql.NoScopePolicy())
if err != nil { return err }
pool.SetMaxOpenConns(16)
pool.SetMaxIdleConns(4)
defer pool.Close()

row, err := settings.Bind(pool.Session(struct{}{})).Get(ctx, key)
```

Create the pool at startup and reuse it across requests. Both `stdsql.Direct` and `pgxdriver.Direct` set `default_transaction_read_only=on` when physical connections open. Tune pool limits via `stdsql.DirectPool`'s `SetMaxOpenConns`/`SetMaxIdleConns`/`SetConnMaxLifetime`/`SetConnMaxIdleTime` (and inspect `Stats()`), or pass `pgxdriver.DirectOption` callbacks to `pgxdriver.Direct` (and inspect `Stat()`); `pgxdriver.Direct` always re-enforces `default_transaction_read_only=on` after applying options. A `Get` or `View.One` uses one query round trip on a warm connection. A `List` with `CountExact` still issues a count and a page query, each with its own snapshot.

Use a read-role connection URL and application-owned SQL. Both Direct adapters apply `tabula.GuardReadOnly` before the application's `GuardQuery`. It accepts one `SELECT` or `WITH` statement at a time. PostgreSQL enforces read-only access inside the query. Use `WithinReadOnly` for transaction-local roles, scope GUCs or a shared transaction snapshot with an appropriate isolation level (`WithinReadOnly` sessions enforce `tabula.ErrReadOnly` consistently with `Direct`). Direct rejects a policy declaring managed transaction-local variables. For sealed registries, pass `stdsql.DirectSessionKey(key)` or `pgxdriver.DirectWithConfig(..., DirectConfig{SessionKey: key})`.

## 13. PostgreSQL network addresses and arrays

Use `netip.Addr` for a host address and `netip.Prefix` for CIDR networks or inet values with a subnet mask. An SQL NULL maps to an invalid address or prefix, or to nil for pointer fields. Scanning a subnet into a host address returns an error so the prefix length is preserved.

Set `RegistryConfig.ArrayColumn` to `pqdriver.ArrayColumn` or `pgxdriver.ArrayColumn` for one-dimensional bool, string, int16, int32, int64, uint32, float32 and float64 slices, including named element types. A nil slice represents SQL NULL and a non-nil empty slice represents an empty PostgreSQL array.

Use a pointer for each element when individual array entries may be NULL. For example, declare a field `Ranks []*int32` with the tag `db:",array"` and map it with `ColumnType("ranks", pg.ArrayOfNullable(pg.Int4()))`. The PostgreSQL value `ARRAY[0,NULL]` decodes to a pointer to zero followed by a nil pointer. An input declared with the same mapping preserves these distinctions across executions.

## 14. Composed lists and aggregates with `DefineSQLList`

For filtered, sorted, offset or keyset-paginated joins and aggregates written as explicit SQL, use `DefineSQL` and `DefineSQLList` (see [Named-parameter SQL with struct scanning](#named-parameter-sql-with-struct-scanning) above):

```go
type NoteSearchRow struct {
    ID      int64  `db:"id"`
    Rank    int32  `db:"rank"`
    Caption string `db:"caption"`
}
type NoteSearchArgs struct {
    Q *string `db:"q,secret"`
}

var listNotes = tabula.DefineSQLList[NoteSearchRow, NoteSearchArgs](reg, tabula.SQLListSpec{
    Name:      "notes.search",
    Select:    "SELECT n.id, n.rank, coalesce(g.caption, '') AS caption FROM public.notes n LEFT JOIN public.groups g ON g.id = n.group_id AND g.scope_id = n.scope_id",
    Where:     "n.scope_id = @scope_id AND n.deleted_at IS NULL",
    CountBase: "SELECT count(*) FROM public.notes n",
    Scope:     tabula.ScopeParam("scope_id"),
    Filters: []tabula.SQLFilter{
        {Name: "q", SQL: "n.title ILIKE @q OR n.code ILIKE @q"},
    },
    Order: tabula.QueryOrderSpec{
        Default:          "rank",
        DefaultDirection: tabula.SortDesc,
        Sorts:            []tabula.QuerySort{{Key: "rank", Expr: "n.rank", Column: "rank"}},
        TieBreaker:       []tabula.QuerySortTerm{{Expr: "n.id", Column: "id"}},
    },
    MaxLimit:  100,
    MaxOffset: 1000,
    Keyset:    true,
})

var args NoteSearchArgs
if search != "" {
    pattern := "%" + search + "%"
    args.Q = &pattern
}
page, err := listNotes.Bind(sess).ListKeyset(ctx, args, tabula.QueryKeyset{Limit: 20, After: cursor})
// page.Next is automatically populated when page.HasMore is true.
```

Set `MaxOffset` to the largest offset this query should accept. Larger offsets return an error before either the count or page query runs. A zero cap allows any nonnegative offset.

Declare sort and tie-breaker expressions without bind parameters. With a fixed keyset order, set the same `Direction` on the primary sort and each tie-breaker. Both `ORDER BY` and the `After` comparison use that direction even if the request asks for the opposite order. Leave every term at `SortDefault` to let the caller choose.

## Audit handwritten SQL and login roles before narrowing grants

Run these commands in the application repository using the application’s inventory, workload, scope and expected grant files. Set `TABULA_DSN` to a disposable PostgreSQL installation.

```sh
tabula check-login-role --role scope_login --member-of scope_reader,scope_writer --schemas public
tabula inventory --config inventory.json --bindings bindings.json --snapshot statements.sql > workload.json
tabula verify-roles --config workload.json
tabula grants --config privileges.json
tabula minimize --config trials.json
tabula check-coverage --config workload.json
tabula test-rls --config behavior.json
```

Generate `statements.sql` from the tables and views used by the assigned roles. A missing descriptor or aggregate makes `inventory` exit with the affected site ID. Review each unregistered dynamic site and each extra grant before changing the application's grant declarations. [Full JSON examples and interpretation](AUTHORIZATION.md)

## Physical sources with column grants

Typed query and write plan builders live in `github.com/0xJean/tabula/plan` (`package plan`). This declaration permits a plan to update `rank` when it finds a matching key. A role with schema usage, `SELECT(id)` and `UPDATE(rank)` can execute it.

```go
type Item struct {
	ID   int64 `db:"id,key"`
	Rank int32 `db:"rank"`
}
items := tabula.DefinePlanSource(reg, tabula.TableSpec[Item, int64]{
	Name: "public.items", RelationScope: tabula.Global(),
	WriteMode: tabula.WriteUpdateOnly, UpdateColumns: []string{"rank"},
})
src := plan.MapTable(items).As("i")
i := src.Rel()
id, rank := plan.FieldOf(i, "id", plan.Int8()), plan.FieldOf(i, "rank", plan.Int4())
key, value := plan.Input("id", plan.Int8()), plan.Input("value", plan.Int4())
change := plan.DefineWrite(src, "change", plan.UpdateOf(src).
	Where(plan.Eq(id.Expr(), key.Expr())).
	Sets(plan.RowSet{Name: "rank", Assignments: []plan.RowAssignment{plan.Assign(rank, value.Expr())}}))
n, err := change.Bind(session).ExecFor(ctx, plan.WriteChoice{Set: "rank"}, plan.BindValue(key, 1), plan.BindValue(value, 5))
```

## Registered single-table reads and writes

Declare a physical table and an output view at startup. This example uses
`public.items(id bigint PRIMARY KEY, rank integer NOT NULL)` and a view with
one Go field, `ID int64` tagged `db:"id"`.

```go
src := plan.MapTable(items).As("i")
rel := src.Rel()
id := plan.FieldOf(rel, "id", plan.Int8())
rank := plan.FieldOf(rel, "rank", plan.Int4())
minimum := plan.Input("minimum", plan.Int4())
byRank := plan.Ge(rank.Expr(), minimum.Expr())

find := plan.DefineRead(out, "search", plan.Select(
    plan.Project(plan.Output(out, "id", plan.Int8()), id.Expr()),
).From(src).WithList(plan.ReadListSpec{
    Optional:   []plan.RowPredicate{{Name: "minimum", When: byRank}},
    Orders:     []plan.RowOrder{{Name: "by_id", Terms: []plan.RowTerm{plan.Asc(id)}}},
    Pages:      plan.RowPages{Offset: true, Keyset: true, MaxLimit: 50, MaxOffset: 500},
    ExactCount: true,
    WithExists: true,
}))

// Inside a callback with an authorized session.
choice := plan.RowChoice{
    Filters: []string{"minimum"}, Order: "by_id", Page: plan.FirstPage, Limit: 10,
}
bound := find.Bind(session)
rows, total, err := bound.List(ctx, choice, plan.BindValue(minimum, 3))
// For a boolean answer, select the predicates without a page or count.
present, err := bound.Exists(ctx, choice.Filters, plan.BindValue(minimum, 3))
```

`Page` executes the selected list page statement (`Find` executes the fixed
unpaged query). `Count` counts the unpaged result for the selected predicates.
`List` validates the bindings for both statements, then runs the count and the
page. Use a repeatable-read transaction when both must see the same database
snapshot. For a subsequent keyset page, call
`find.Cursor("by_id", plan.At(id, last.ID))` (or `find.CursorFrom("by_id", last)`)
with the last result. Set `choice.Page` to `AfterPage` and `choice.After` to that
cursor. Each keyset order projects its terms and ends in the complete table key
or grouping key. Mixed directions and nullable terms use the same NULL ordering
for comparisons and sorting. Use `NullAt(field)` for a NULL cursor component.

With `ReadListSpec.WithExists`, each filter and scope choice has one registered
`SELECT EXISTS`. It reads only the live-row and predicate columns, stops at
the first match, and needs no bindings from the projection, sort or page.
`IsNotDistinct` and `IsDistinct` compare nullable values and always return a
boolean, including when both values are NULL.

Use `And`, `Or` and `Not` to combine PostgreSQL boolean expressions.
A predicate declared with a custom Go codec still requires the catalog type
`pg_catalog.bool`. Nullable predicates follow PostgreSQL three-valued logic.

Project `CountAll`, `CountOf`, `MinOf`, `MaxOf`, `SumOf` or `AvgOf` to read
aggregate results through the view. Supply the PostgreSQL result type to
`SumOf` and `AvgOf`, for example `SumOf(rank.Expr(), Int8())` for an integer field.
A non-count aggregate needs a nullable destination. Put each free projected
field or computed group key in `ReadSelect.GroupBy` when projecting an aggregate.
An ungrouped scalar aggregate has one result row even on an empty input. Grouped
counts count groups before the page bounds.

```go
next := plan.Input("new_rank", plan.Int4())
change := plan.DefineWrite(src, "change_rank", plan.UpdateOf(src).
    Where(byRank).
    Sets(plan.RowSet{
        Name: "rank", Assignments: []plan.RowAssignment{plan.Assign(rank, next.Expr())},
    }))
affected, err := change.Bind(session).ExecFor(ctx, plan.WriteChoice{Set: "rank"},
    plan.BindValue(minimum, 3), plan.BindValue(next, 7))
```

Every mutation requires a fixed typed predicate (or `.AllRows()`). `.Optional(...)`
predicates narrow it. `Assign` also accepts composed scalar values such as
`Case(When(IsNull(source.Expr()), next.Expr())).Else(source.Expr())`,
`Plus(source.Expr(), delta.Expr())`, JSONB edits, array removal, `Now()` and
`GenRandomUUID()`. The target requires UPDATE; only fields actually read by the
value or predicates require SELECT. [Scalar expressions](EXPRESSIONS.md)

For a versioned table, supply `.Version(ExpectVersion(revision, expected))`.
Updates compare and advance the version, and deletes compare it. A stale version
can therefore yield zero affected rows. The assignments may include the
descriptor's soft-delete marker. Subsequent reads and mutations exclude those
deleted rows. Physical `DeleteFrom` requires `TableSpec.AllowDelete`.

The default budget is 256 statements per plan. It includes the declared
scopes and independent predicate choices, each order and allowed page form,
and one count per scope and predicate combination when `ExactCount` is enabled.
Enabling `WithExists` adds one existence check per combination. Each update
assignment set contributes its own shape. `TryDefineRead`, `TryDefineTableRead`,
`TryDefineWrite`, `TryDefineReturning` and `TryDefineTableReturning` return
declaration errors before publishing the family.

### Mapped table reads

Use `DefineTableRead(src, "labels", SelectColumns(label.Column()), Select().OrderBy(Asc(label)))` to apply explicit SELECT clauses to the table's Go type. The source supplies FROM and the selected column decoders in projection order.

Map the physical descriptor once, then name an occurrence for each operand. A field resolves against the same table registration each time. Declare a shared catalog default for a named Go type or override a single column when constructing the layout.

```go
type GroupID string
type Item struct {
    ID    int64   `db:"id,key"`
    Group GroupID `db:"group_id"`
    Note  *string `db:"note"`
}

reg := q.NewRegistry(q.RegistryConfig[struct{}]{
    Deny: q.DenyLegacySQL,
    DefaultTypes: []q.TypeDefault{q.TypeMapping(pg.UUID[GroupID]())},
})
items := q.DefinePlanSource(reg, q.TableSpec[Item, int64]{Name: "public.items", RelationScope: q.ByRLS()})
layout := plan.MapTable(items)
src := layout.As("i")
group := plan.MappedColumn[GroupID](layout, "group_id")
key := group.Input("group")
where := plan.Eq(group.On(src.Rel()).Expr(), key.Expr())

byGroup := plan.DefineTableRead(src, "items_by_group", plan.SelectAll(), plan.Select().Where(where))
exists := plan.DefineExists(src, "has_group", plan.RowFilter{Where: where})
value := plan.BindValue(key, groupID)
rows, err := byGroup.Bind(session).Find(ctx, value)
if err != nil {
    return err
}
found, err := exists.Bind(session).Exists(ctx, nil, value)
```

Here `q` denotes the root package, `plan` denotes `github.com/0xJean/tabula/plan`, and `pg` denotes `github.com/0xJean/tabula/pgtype`. Supply the request's `groupID` and handle each call's error before continuing. `SelectAll()` expands the table's declared fields. For a narrow read, pass `SelectColumns(field.On(src.Rel()).Column(), ...)`. The result has type `Item`, with unselected fields left at their Go zero values. A field requested by a predicate or an order still contributes its physical read grant. A self-join uses a second `layout.As("peer")` and the same field declarations on that occurrence.

| Read method | Empty result | Multiple matches |
| --- | --- | --- |
| `One` | `ErrNotFound`, which matches `sql.ErrNoRows` | `ErrMultipleRows` |
| `MaybeOne` | Zero value, false, nil | `ErrMultipleRows` |
| `First` | `ErrNotFound` | First row under the declared ordering policy |
| `MaybeFirst` | Zero value, false, nil | Same first row, true, nil |

Use `ReadForms{Exact: true, First: OrderedFirst}` with a declared order to bound the read on the server. Exact calls take up to two rows to detect duplicates. First calls take one. With both enabled, the methods share one registered shape per filter, order and scope. Supply the order name in `RowChoice` and omit pagination fields. To take any row of an unordered read, explicitly declare `UnorderedFirst`. Joined reads opt in with `ReadSelect.WithForms` and their bound methods use the statement's fixed order.

An unlocked, unpaged read can also call `One` or `MaybeOne` on its existing statement. It stops visiting rows at the second match. If PostgreSQL reports an error while the cursor closes, both drivers return that error with its SQLSTATE.

### PostgreSQL types and binding values

A layout first applies an explicit `ColumnType`, then checks for an exact registered Go type and finally uses a conventional built-in mapping. A nullable pointer may use its element's mapping. Declare named scalars, JSON, SQL arrays, enums and domains explicitly when the physical type is ambiguous. A table override can select `pg.Varchar(n)` to verify a length, or `pg.Varchar()` to check only the type OID. Select integer widths explicitly and use `pg.Numeric[string]()` to bind decimal text with its original precision.

Use `pg.JSONB[V]()` or `pg.JSON[V]()` for JSON input. A Go string encodes as a JSON string. To supply serialized JSON, use `json.RawMessage`. A nil raw message binds SQL NULL and a raw message containing `null` binds JSON null. `pg.Bytea()` handles binary data. `pg.ArrayOf(element)` declares a PostgreSQL array and selects the configured driver array adapter.

`BindValue` applies the slot's encoder once. Reuse the resulting binding for the data page, count, existence check or another session using the same slot. Built-in arrays and bytes preserve their input buffers. A custom `WithEncoder` function owns the stability of the value it returns. Keep its result independent of later changes to the caller's objects.

A column mapping selects its PostgreSQL type and input encoder. Results use the table field's scan target. For a `time` or `timetz` result, a field scanner can accept `time.Time` from lib/pq and clock text from pgx, including PostgreSQL's `24:00` boundary. An interval field can use `sql.NullString` to receive interval text with either driver.

## Computed groups and aggregate inputs

Use the same expression for a projected group key and its grouping declaration.
`ReadSelect.GroupBy` accepts fields (`col.Column()`) and expressions directly.
Expressions built from group keys are also legal; a field inside a computed key
is not independently grouped.

```go
missing := plan.IsNull(label.Expr())
hits := plan.FilterWhere(plan.CountDistinct(id.Expr()),
    plan.Ge(rank.Expr(), floor.Expr()))
query := plan.Select(
    plan.Project(outMissing, missing),
    plan.Project(outCount, hits),
).From(source).GroupBy(missing).OrderBy(plan.AscExpr(missing))
report := plan.DefineRead(summary, "counts", query)
rows, err := report.Bind(session).Find(ctx, plan.BindValue(floor, int32(3)))
```

The `missing` predicate projects directly into a Go `bool`. For a comparison that can yield SQL UNKNOWN, use a nullable output such as `*bool`. PostgreSQL requires `SELECT` on the columns read by either predicate.

`AscExpr` and `DescExpr` accept computed expressions in fixed and list orders. Call
`NullsFirst` or `NullsLast` on a term to override PostgreSQL's direction-dependent
default. An ordered aggregate consumes its own terms independently of the result
order:

```go
names := plan.AggregateOrder(
    plan.StringAgg(label.Expr(), separator.Expr()),
    plan.Desc(rank).NullsLast(), plan.Asc(id),
)
matchingNames := plan.FilterWhere(names, plan.Ge(rank.Expr(), floor.Expr()))
```

`DistinctInputs` removes duplicate argument tuples. When combined with an input
order, every order expression must match an aggregate argument. `CountDistinct`
ignores NULL. `BoolOr` and `BoolAnd` ignore NULL inputs and return NULL if none
remain. String aggregation skips NULL values; JSON aggregation retains them as
JSON null. `JSONAgg(result,value)` selects json or jsonb from the declared result
type; `JSONBAgg` specifically requires jsonb. All non-count aggregates return SQL
NULL on empty input. Use nullable destinations accordingly.

`ArrayAgg` requires a supported scalar input and array codec. If the input can be
NULL, including through a left join, use `ArrayAggAs` with a declared array type
whose element representation preserves SQL NULL. A NULL aggregate result and an
array containing a NULL element are different values. A filter does not change
the declared element nullability.

`ReadSelect.Distinct()` removes duplicate complete projections; its order terms
must be projected. `DistinctOn(key,...)` chooses one representative per key tuple.
Its fixed `OrderBy` starts with those keys and includes a complete, repeatable
winner key. For joined rows include the keys of every occurrence, including both
aliases of a self join. Neither distinct form accepts row locks.

On a `ReadPlan` with `WithList`, call `CursorFrom(order, lastRow)` to encode the ordering values
from a decoded result. It respects reordered and partial table projections.
`AtExpr(expression, value)` and `NullAtExpr(expression)` supply manual boundaries.
Every keyset term must be projected and repeatable; clocks or volatile values
cannot determine a stable page boundary. Computed group seeks apply to the grouped
result, after aggregate evaluation.

## Explicit joins

Suppose `groups` and `jobs` are scoped table descriptors with bigint keys, and `out` is a view with `GroupID int64` and `JobID *int64`. Each call to `MapTable(...).As(...)` or `FromTable` creates a distinct occurrence. A self-join uses two occurrences of the same descriptor. Here the scope uses the named Go type `ScopeID` and the PostgreSQL type `bigint`.

```go
scope := q.CatalogType[ScopeID]("pg_catalog", "int8", nil)
left := plan.MapTable(groups, plan.ColumnType("scope_id", scope)).As("g")
right := plan.MapTable(jobs, plan.ColumnType("scope_id", scope)).As("j")
g, j := left.Rel(), right.Rel()
groupID := plan.FieldOf(g, "id", plan.Int8())
jobID := plan.FieldOf(j, "id", plan.Int8())
jobGroup := plan.FieldOf(j, "group_id", plan.Int8())
keys := plan.Input("keys", plan.ArrayOf(plan.Int8()))

groupJobs := plan.DefineRead(out, "group_jobs", plan.Select(
    plan.Project(plan.Output(out, "group_id", plan.Int8()), groupID.Expr()),
    plan.Project(plan.Output(out, "job_id", plan.Int8()), jobID.Expr()),
).From(left).LeftJoin(right, plan.Eq(groupID.Expr(), jobGroup.Expr())).
    Where(plan.Any(groupID.Expr(), keys.Expr())).
    OrderBy(plan.Asc(groupID), plan.Asc(jobID)))

rows, err := groupJobs.Bind(session).Find(ctx, plan.BindValue(keys, []int64{1, 2}))
```

The right occurrence's scope and soft-delete conditions belong in `ON`. A group with only hidden jobs still produces one row with a nil job ID. A `Where` condition on the right occurrence filters the joined result after matching. To count visible jobs, project `CountOf(jobID.Expr())` and group by `groupID.Expr()`. Configure `RegistryConfig.ArrayArg` with `pqdriver.Array` for lib/pq, or use native slice encoding with pgx. An empty array matches zero rows.

Column-scoped occurrences in a join share one scope parameter. Use the same PostgreSQL scope type throughout the query. If it has a custom encoder, reuse the same type declaration across occurrences or set `RegistryConfig.ScopeID` for the registry.

## Registered locks and functions

These examples use `q` for the root package, `plan` for `github.com/0xJean/tabula/plan`, a global `public.items` table and a one-column view named `entries` with an `int64` field tagged `db:"id"`. Configure the session adapter with the registry's `SQLAuthority()`. Execute locking reads inside a writable transaction.

```go
src := plan.MapTable(items).As("i")
i := src.Rel()
id := plan.FieldOf(i, "id", plan.Int8())
key := plan.Input("key", plan.Int8())
locked := plan.DefineRead(entries, "lock_item", plan.Select(
    plan.Project(plan.Output(entries, "id", plan.Int8()), id.Expr()),
).From(src).Where(plan.Ge(id.Expr(), key.Expr())).
    Lock(plan.ForRows(plan.ForNoKeyUpdate, i, plan.SkipLocked)).
    WithList(plan.ReadListSpec{
        Orders: []plan.RowOrder{{Name: "by_id", Terms: []plan.RowTerm{plan.Asc(id)}}},
        Pages:  plan.RowPages{Keyset: true, MaxLimit: 1},
    }))
choice := plan.RowChoice{Order: "by_id", Page: plan.FirstPage, Limit: 1}
rows, err := locked.Bind(session).Page(ctx, choice, plan.BindValue(key, int64(7)))
```

This reads the first visible, available row at or above the bound key. `SkipLocked` moves past conflicting rows in the declared order. `NoWait` returns SQLSTATE `55P03` on conflict. `Wait` waits for acquisition. For a single locking read, declare `OrderedFirst` to lock at most one row or `Exact` to check up to two matches. Grouped or aggregate projections and `WithExists` fail at declaration. `Count`, `List` and `Exists` return `ErrOperationDenied` before executing a statement.

Column-scoped, RLS-enforced and soft-deleting tables use the same `MapTable(...).As(...)` declaration for locking and ordinary reads. Pass `ColumnType(...)` for a nonstandard scope or status type. Configured status values bind internally and are redacted. Boolean and timestamp markers use `OPERATOR(pg_catalog.=) FALSE` and `IS NULL`.

For a transaction advisory lock, declare a one-boolean view. Each key binds separately. The two-integer key space is independent of the bigint key space.

```go
first, second := plan.Input("first", plan.Int4()), plan.Input("second", plan.Int4())
pair := plan.AdvisoryXactLockPair(plan.Shared, plan.Try, first.Expr(), second.Expr())
lock := plan.DefineAdvisoryLock(flags, "group_lock", pair)
held, err := lock.Bind(session).Acquire(ctx, plan.BindValue(first, int32(1)), plan.BindValue(second, int32(7)))
```

`Try` reports contention as `false, nil`. `Wait` reports successful acquisition as `true, nil`. Both commit and rollback release the lock. An explicit read-only transaction can acquire a transaction advisory lock. Direct accepts only reads without lock effects.

To call a scalar function, declare its signature and assign a typed expression to each formal. Reusing an input slot reuses its bind position. The function's declaration order determines the SQL argument order.

```go
find := plan.DeclareRoutine(plan.RoutineSpec[int64]{
    Schema: "public", Name: "lookup", Result: plan.Int8(),
    Cardinality: plan.RoutineOne, ReadOnly: true,
}, plan.Parameter("id", plan.Int8()))
lookup := plan.DefineRoutine(entries, "lookup_item", find,
    plan.Arg(plan.FormalOf(find, "id", plan.Int8()), key.Expr()))
row, err := lookup.Bind(session).One(ctx, plan.BindValue(key, int64(7)))
```

Use `RoutineSet` and `All` for a set of values. Declare `Nullable` and a nullable view column for results that can be SQL NULL. The default function effect requires write authorization. A write call returning one or many results runs under the session's `Returning` policy. A command allowlist for writes rejects its outer `SELECT` unless `StatementPolicy.AllowAuthorizedWriteRoutine` explicitly admits the signed call. Direct SQL retains the command restriction, and read-only sessions still reject the write. Verify each overload under its executing role. [Role readiness](AUTHORIZATION.md#check-a-role-at-startup)

## Finite lists on explicit reads

Add `WithList` to a `ReadSelect` used by `DefineRead` or `DefineTableRead`.
The existing fixed query and bounded helpers retain their own keys. For the
explicit join above, declare both occurrence keys in the list order:

```go
query := plan.Select(
    plan.Project(plan.Output(out, "group_id", plan.Int8()), groupID.Expr()),
    plan.Project(plan.Output(out, "job_id", plan.Int8()), jobID.Expr()),
).From(left).LeftJoin(right, plan.Eq(jobGroup.Expr(), groupID.Expr())).
    WithList(plan.ReadListSpec{
        Optional: []plan.RowPredicate{{Name: "selected", When: plan.Any(groupID.Expr(), keys.Expr())}},
        Orders: []plan.RowOrder{{Name: "ids", Terms: []plan.RowTerm{
            plan.Asc(groupID), plan.Asc(jobID).NullsLast(),
        }}},
        Pages: plan.RowPages{Offset: true, Keyset: true, MaxLimit: 50, MaxOffset: 500},
        ExactCount: true,
    })
listPlan := plan.DefineRead(out, "group_job_pages", query)
choice := plan.RowChoice{Order: "ids", Filters: []string{"selected"}, Page: plan.FirstPage, Limit: 20}
page, total, err := listPlan.Bind(session).List(ctx, choice, plan.BindValue(keys, []int64{1, 3}))
if err != nil {
    return err
}
if len(page) != 0 {
    cursor, err := listPlan.CursorFrom("ids", page[len(page)-1])
    if err != nil {
        return err
    }
    choice.Page, choice.After = plan.AfterPage, cursor
}
_ = total
```

`Page` executes only the data statement. `Count` executes the exact unpaged
summary and requires only its retained bindings. `List` validates both shapes,
including original binding identities, before I/O; each driver adapter receives
its own canonical values. An error returns no partial page or total. The two
queries and successive pages share a snapshot only when the caller selects an
appropriate transaction isolation level. Keep scope, filters and bound values
consistent while traversing a cursor.

A plain joined count omits projection-only expressions. Grouped counts preserve
GROUP BY and HAVING, and a scalar aggregate still has one result on empty input.
Whole-result DISTINCT retains the projected values; DISTINCT ON counts all key
groups, including NULL, without needing the winner's presentation columns.
Counts omit presentation order, cursor and bounds. An optional predicate on the
right side remains a WHERE filter and may deliberately remove unmatched rows;
intrinsic scope and live-row conditions stay inside the left join's ON clause.

Keyset terms must be projected, comparable and repeatable. A bag join needs all
occurrence keys, a grouped result needs its whole group tuple, and a DISTINCT
result needs the entire comparable projection. DISTINCT ON uses its group keys
only after a deterministic winner order has been established. The generated
seek is outside grouping and distinct selection. Scalar aggregates have no
keyset continuation. Order-sensitive aggregate cursor expressions must order
every varying input value, including a varying string delimiter; unresolved
ties and inexact floating SUM/AVG results cannot establish a boundary. MIN/MAX
and array aggregates also reject varying inputs whose equal values can retain
different observable representations, such as numeric scales and floating
signed zero. These restrictions apply to cursor and winner proofs, including
nested expressions; ordinary aggregate projections remain legal. Mixed
directions and explicit NULL placement work for both manual `Cursor` components
and `CursorFrom`, including partial table projections.

PostgreSQL groups `1.0::numeric` and `1.00::numeric` together. Either scale
can appear in the output. A cursor ordered by the numeric group key treats
both values equally. To order distinct spellings across pages, include the
text conversion itself in the group key.

Offset pages require a named order but do not prove unique boundaries. Eligible
locking reads can use data pages; exact counts and paired lists require an
unlocked plan. Every declared key counts toward the plan's budget, including its
fixed data and bounded forms. Two optional filters, two orders, three page modes
and an exact count require 28 list shapes per scope plus the fixed forms.

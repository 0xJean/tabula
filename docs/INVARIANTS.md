# Tabula Implicit Invariants: Formal Proofs and Counterexamples

This document catalogs the implicit safety, correctness, memory-safety, and isolation invariants across `github.com/0xJean/tabula` and its subpackages (`tabula/plan`, `tabula/stdsql`, `tabula/pgxdriver`, `tabula/sqlcheck`, `tabula/internal/pgstmt`, `tabula/internal/planrt`). For every invariant, we provide either a formal proof (by structural induction, state-machine analysis, or Go type/visibility capability analysis) or a concrete counterexample discovered during audit—together with its resolution or exact domain precondition.

---

## Part I: Formally Proved Invariants

### I1. Static Offset Field Accessor Memory Safety (`values.go`, `descriptor.go`)

**Statement.** For every compiled descriptor over Go struct type `T`, every column `c` produced by `walkFields` and `fieldAccessor[T](rt, idx)` satisfies:

1. `offset(idx) >= 0` and `offset(idx) + sizeof(fieldType(idx)) <= sizeof(T)`.
2. For every non-nil `row *T`, `unsafe.Add(unsafe.Pointer(row), offset(idx))` points to a valid, properly aligned live Go object of exact type `fieldType(idx)` within the allocation of `*row`.

**Proof (Structural Induction on Field Index Depth `|idx|`).**

- *Precondition.* `Define`, `DefineView`, `compileSQLRow`, and `compileSQLArgs` all verify `rt.Kind() == reflect.Struct` before invoking `walkFields(rt, nil, ...)`.
- *Inductive hypothesis.* At recursive call `walkFields(cur, prefixIdx, ...)`, `cur.Kind() == reflect.Struct` and `offset(prefixIdx)` is the sum of `f.Offset` along an unbroken chain of inline value struct fields starting at `rt`, so `[offset(prefixIdx), offset(prefixIdx) + cur.Size()) ⊆ [0, rt.Size())`.
- *Inductive step.* For field `f = cur.Field(i)`:
  - By Go's struct layout specification, `0 <= f.Offset` and `f.Offset + f.Type.Size() <= cur.Size()`, and `f.Offset` is a multiple of `uintptr(f.Type.Align())`.
  - `walkFields` recurses into `f.Type` **only** when `f.Type.Kind() == reflect.Struct` (anonymous struct embedding at lines 145/153, or `nested(f.Type)` which checks `ft.Kind() == reflect.Struct`). Pointer fields (`*Embedded`) have `Kind() == reflect.Pointer != reflect.Struct` and are **never** descended into.
  - Therefore `offset(append(prefixIdx, i)) = offset(prefixIdx) + f.Offset` satisfies `offset + f.Type.Size() <= offset(prefixIdx) + cur.Size() <= rt.Size()`, and since `row` is aligned to `rt.Align() >= cur.Align() >= f.Type.Align()`, `unsafe.Add(unsafe.Pointer(row), offset)` is validly aligned and inside the same allocation as `*row`.
- *Type soundness.* `fieldAccessor` switches on the final `cur = fieldType(idx)` and casts `unsafe.Add(unsafe.Pointer(row), offset)` only to `*cur` (or `reflect.NewAt(cur, ptr)`), matching the exact concrete field type. ∎

---

### I2. Unforgeable `SQLAuthority` and `planrt` Seal (`typed_authority.go`, `internal/planrt/seal.go`)

**Statement.** With `DenyLegacySQL` enabled on a `Registry[S]` whose `SQLAuthority` is configured on a `Runner` or `Direct` pool, no caller outside `github.com/0xJean/tabula` and `github.com/0xJean/tabula/plan` can construct an `AuthorizedStatement` that passes `SQLAuthority.Open(owner, method, call)` for arbitrary SQL text, without hidden global state.

**Proof (Go Module Visibility + Pointer Identity).**

1. `AuthorizedStatement` has exclusively unexported fields (`method`, `shape *planrt.CompiledShape`, `owner any`, `args`, `secret`, `quiet`, `allSecret`). External packages cannot populate `shape` or `owner`.
2. `planrt` resides under `internal/planrt`, so Go's toolchain forbids any package outside module `github.com/0xJean/tabula` (including `pgxdriver`, `oteltabula`, and all user code) from importing `planrt` or constructing `*planrt.CompiledShape` or `*planrt.Issuer`.
3. `NewRegistry` allocates a fresh heap object `statementIssuer: new(planrt.Issuer)` (a non-zero-sized struct with a `byte` field so Go guarantees distinct heap addresses per `NewRegistry` call). `SQLAuthority` holds that exact `*planrt.Issuer` pointer.
4. `SQLAuthority.Open(owner, method, call)` verifies:
   - `a.issuer != nil && call.shape != nil && call.shape.Authority == a.issuer` (pointer identity prevents cross-registry replay and zero-value forgery),
   - `call.owner == owner` and `eligibleOwner(owner)` (pointer identity prevents cross-session replay across transactions or `Shared` handles),
   - `call.method == method` and `call.shape.PermitsMethod(uint8(method))` (prevents invoking a read shape via `Exec` or a write shape via `Scan`).
5. Therefore only shapes compiled by the owning `Registry` (or `plan` via `planrt.Key()`) can pass `Open`, with zero package-level mutable state. ∎

---

### I3. `SessionKey` / `SessionProof` Instance Binding (`seal.go`)

**Statement.** On a sealed `Registry[S]` (`RequireSealed: true` or `SessionKey` configured), a `SessionProof` obtained from one session instance `s1` cannot authenticate a different session instance `s2` (including a shallow copy of `s1` or a struct embedding `s1`).

**Proof.**

1. `NewSessionKey()` allocates a fresh heap token `id: new(sessionKeyID)` (distinct pointer address per call).
2. `(SessionKey).Sign(owner)` records both `k.id` and the exact interface value `owner` (for pointer receivers `*Session[S]`, the exact pointer address of that handle).
3. `Registry.checkSession(s)` requires `s` to implement `interface{ SessionProof() SessionProof }`, checks `eligibleOwner(s)` (pointer type, non-nil), and checks `proof.key == r.sessionKey.id && proof.owner == s`.
4. Copying `*s1` to a new `&s2` changes the pointer address (`&s2 != s1`), failing `proof.owner == s`; embedding `*s1` in a wrapper `&wrapper{s1}` changes the dynamic type and address, also failing `proof.owner == s`. ∎

---

### I4. `pgstmt.SingleDML` Lexical Totality and Single-Statement Soundness (`internal/pgstmt/lex.go`)

**Statement.** If `SingleDML(q)` returns `(tokens, true)`, then:
1. `q` is valid UTF-8 with no NUL (`0x00`) bytes.
2. Every quote (`'...'`, `"..."`, `E'...'`, `$tag$...$tag$`) and nested block comment (`/* ... */`) in `q` is properly terminated.
3. No ordinary single-quoted string contains an odd run of backslashes immediately before `'` (guaranteeing identical lexical boundaries regardless of PostgreSQL's `standard_conforming_strings` setting).
4. Parentheses are strictly balanced (`depth >= 0` everywhere, `depth == 0` at end).
5. `q` contains at most one `;`, permitted only as the final non-comment token, and its first non-`(` token is one of `{select, values, table, insert, update, delete, merge, with}`.

**Proof (Finite-State Machine Analysis).**

- Step 1 is checked directly before scanning (`strings.IndexByte(q, 0) >= 0 || !utf8.ValidString(q)`).
- Each lexical state (`--`, `/*...*/`, `'...'`, `"..."`, `E'...'`, `$tag$...$tag$`) strictly advances `i` on every iteration (termination is guaranteed by finite `len(q)`), sets `complete = false` if EOF is reached before the closing delimiter, and in `portable` mode rejects any odd `\'` sequence inside non-`E` strings immediately.
- After trimming at most one trailing `;`, the final pass rejects any remaining `;` at any nesting depth, enforces `depth >= 0` on every `)` and `depth == 0` at EOF, and validates `tokens[head]` is an unquoted `Word` in the 8-verb DML set. ∎

---

### I5. `OperationSession` Savepoint Stack, Mutual Exclusion, and `ErrUnobservedWrite` Atomicity (`stdsql/operation.go`, `pgxdriver/operation.go`)

**Statement.** For every transaction managed by `stdsql.Runner` or `pgxdriver.Runner`:
1. At most one statement or savepoint boundary executes on the underlying database transaction at any instant (`ErrSessionBusy` on concurrent/overlapping calls).
2. While `WithinOperation` is active with lease `L`, only the child session owning `L` can execute statements (`s.mu.operation == s.operation`).
3. If a returning write iterator stops early and draining reveals an error (`ErrUnobservedWrite`), or if `WithinOperation` fails/panics/loses context, the savepoint is rolled back, `failOperation` poisons the transaction lock atomically, all subsequent statements fail closed, and the enclosing runner never commits.

**Proof (State-Machine Transition Invariant).**

- All state transitions on `(closed, cursor, operation)` occur while holding `s.mu` (`sync.Mutex`) or via atomic load/CAS (`closed`, `operationFailure`).
- `tryLock()` acquires `s.mu` non-blockingly (`TryLock`), rejects closed/denied/failed state, and requires `s.mu.cursor == nil && s.mu.operation == s.operation`. Thus a parent handle cannot execute while a child lease `L` is active (`nil != L`), and no sibling handle can overlap an open cursor.
- `WithinOperation` pushes `lease.parent = s.operation; s.mu.operation = lease` before unlocking, and unconditionally restores `s.mu.operation = lease.parent` inside `finishOperation`'s `defer` after setting `lease.closed.Store(true)` and recording `s.mu.failOperation(errors.Join(fatal, err))` whenever `fatal != nil` (including `ErrUnobservedWrite` and post-callback `ctx.Err()`) or cleanup fails.
- Both `runTx` and `WithinSharedOptions` close the session and evaluate `errors.Join(callbackErr, mu.operationError())` and `ctx.Err()` **before** invoking `tx.Commit()`. If any term is non-nil, `Commit` is skipped and the deferred `Rollback` runs. ∎

---

### I6. `ReadOnly` / `Direct` Fail-Closed Lattice (`guard.go`, `stdsql/direct.go`, `pgxdriver/direct.go`, `internal/direct/`)

**Statement.** On `Direct` pools and `WithinReadOnly` transactions:
1. Every connection initializes PostgreSQL `default_transaction_read_only=on` (`Direct`) or executes `SET LOCAL transaction_read_only = on` taking the first snapshot (`WithinReadOnly`) before any user callback runs.
2. Client-side guards reject writes, row locks (`EffectRowLock`), transaction-control changes (`SET TRANSACTION`, `SET SESSION CHARACTERISTICS AS TRANSACTION READ WRITE`, `SET default_transaction_read_only`, `SET transaction_read_only`), and session-escape commands before database I/O with `ErrReadOnly`.
3. Any server-side read-only rejection (SQLSTATE `25006`) is wrapped with `errors.Join(tabula.ErrReadOnly, err)`, preserving both `errors.Is(err, tabula.ErrReadOnly)` and `tabula.SQLState(err) == "25006"`. ∎

---

### I7. `plan` Keyset & Set-Operation Result Proof Soundness (`plan/read_proof.go`, `plan/query_result_proof.go`, `plan/query_set.go`)

**Statement.** A `plan` query supports keyset pagination (`List`/`Page`) or `DISTINCT ON` winner repeatability only when every ordering term is provably repeatable (`expressionImmutable`, comparable, deterministic collation requirement recorded, and exact representative when consumed by equality-sensitive expressions) and the ordering includes a complete unique result key.

**Proof Sketch (Structural Induction over Relational Operators).**
- *Base relation*: `src.keys` (primary/unique key verified by `sqlcheck` via `KeyRequirement`) uniquely identifies every row of `src`.
- *Inner / Cross / Left Join*: Cartesian product of keys across all joined occurrences uniquely identifies joined rows; for `LEFT JOIN`, each unmatched left row produces at most one `(left_key, NULL)` tuple, handled with explicit `NULLS FIRST/LAST` keyset comparison predicates.
- *Grouping / `DISTINCT` / `DISTINCT ON`*: Output rows are uniquely keyed by the `GROUP BY` tuple, full projected tuple (`DISTINCT`), or `DISTINCT ON` tuple respectively; non-grouped outputs require exact equality-class determinism (`readOrderDeterminesValue`).
- *Set operations*:
  - `UNION` / `INTERSECT` / `EXCEPT` deduplicate results, so the full projected tuple is a key.
  - `INTERSECT ALL` / `EXCEPT ALL` satisfy `mult(out) <= mult(arm_0)`, preserving `arm_0`'s keys.
  - `UNION ALL` preserves keys only when every arm has a key and declaration-time constant discriminators (`NULL` / `IS NULL` / `NOT`) partition arms pairwise disjointly (`seen[token]` check).
- *Bounded `LIMIT`*: `queryLimitValueProof` strips `LIMIT` and requires a total deterministic order over the unbounded result before proving repeatability of the truncated subset.
- *Counterexample found & fixed*: See C9 below (`citext` and `timetz` in `readOrderDeterminesValue`). ∎

---

### I8. `sqlcheck.MinimizeGrants` Inclusion-Minimality & Zero-Mutation Invariant (`sqlcheck/minimize.go`)

**Statement.** `MinimizeGrants` leaves the database ACL completely unchanged on both success and error, and for every returned `g ∈ Kept` that is plan-checked or runtime-witnessed and not in `Keep`, revoking `g` alone from `Kept` causes at least one workload statement or runtime probe to fail with `42501` or `2BP01`.

**Proof.**
- All trials run inside a single `RepeatableRead` transaction with `defer tx.Rollback()` and an explicit `tx.Rollback()` before returning; `Commit` is never called.
- Each trial wraps its candidate revocation in `SAVEPOINT tabula_acl_trial`. If revoking `g` succeeds and passes `cfg.verify(ctx, tx)`, `g` is permanently removed from `kept`; otherwise `ROLLBACK TO SAVEPOINT tabula_acl_trial` restores `kept` exactly before the next trial. Because PostgreSQL grant sufficiency is monotone (removing more grants cannot make a previously failing `42501` check pass), any grant retained in `Kept` remains necessary in the final set. ∎

---

## Part II: Counterexamples Discovered and Resolved

Every counterexample below violated an implicit invariant in `v0.6.1` and has been verified and fixed (with regression and property tests), except C10 and C11 which document explicit PostgreSQL/audit domain boundaries.

| ID | Subsystem | Violated Implicit Invariant | Concrete Counterexample in `v0.6.1` | Resolution |
|---|---|---|---|---|
| **C1** | `session_guard.go` | `ForbidVariableReads` blocks all SQL paths that read protected GUC namespaces. | `SELECT name, setting FROM pg_catalog.pg_show_all_settings()` (executable by `PUBLIC`; underlies `pg_settings`) and `pg_show_all_file_settings()` / `pg_file_settings` bypassed `ForbidVariableReads: true`. | Blocked `pg_show_all_settings(`, `pg_show_all_file_settings(`, and `pg_file_settings` under `ForbidVariableReads`; added fuzz seeds and bypass tests. |
| **C2** | `table.go`, `view.go`, `sql_compile.go`, `sql_list_spec.go`, `composed_compile.go` | Nullable Go column types (`sql.Null*`, `sql.Null[T]`) are marked `Nullable: true` and rejected as keyset sort columns so `(col, id) > (NULL, $2)` never silently truncates pagination. | `table.go:328`, `view.go:136`, and `sql_compile.go:110` omitted `strings.HasPrefix(ft.Name(), "Null")` (unlike `descriptor.go:196`), marking `sql.NullInt64` / `sql.NullString` / `sql.Null[T]` as `Nullable: false` and admitting them in `DefineSQLList(..., Keyset: true)` and `View.DefineQuery(..., Keyset: true)`. | Unified nullability detection in `isNullableGoType(ft)` across `descriptor.go`, `table.go`, `view.go`, and `sql_compile.go`. |
| **C3** | `stdsql/policy.go`, `pgxdriver/policy.go` | `ScopePolicy.ManagedVars` are distinct PostgreSQL GUCs; `ContextVars` cannot silently overwrite a GUC set by `ScopeVars`. | `ManagedVars: []string{"demo.scope", "DEMO.scope"}` passed `compilePolicy` (case-sensitive map check). `ScopeVars` returning `demo.scope=a` and `ContextVars` returning `DEMO.scope=b` passed `seenSource` and emitted two `set_config` calls where PostgreSQL's case-insensitive GUC folding overwrote `demo.scope` with `b`. | Case-insensitive deduplication (`strings.ToLower`) in `compilePolicy` across both `stdsql` and `pgxdriver`. |
| **C4** | `order.go` | `MustOrderSpec` returns an immutable whitelist whose `Resolve` output contains only valid `ORDER BY` terms. | (1) `MustOrderSpec(OrderSpec{DefaultColumn: "id ASC UNION SELECT 1"})` succeeded because `safeOrderExpr` only checked `[a-zA-Z0-9_., ]`. (2) Mutating `spec.Columns["k"] = "1; DROP TABLE items"` after `MustOrderSpec` altered subsequent `spec.Resolve` output. | Replaced `safeOrderExpr` with a strict `<ident>[.<ident>] [ASC\|DESC] [NULLS FIRST\|LAST]` grammar validator and stored precompiled immutable strings inside `OrderSpec`. |
| **C5** | `rows.go` | `bindSingleKeys` converts any comparable key slice to an array parameter without panicking. | `K = sql.NullString` with `[{String:"a", Valid:true}, {Valid:false}]`: `vals[0]` matched `case string:`, causing `v.(string)` to panic on `vals[1] == nil`. | Added checked type assertions (`s, ok := v.(string)` / `n, ok := v.(int64)`) with safe fallback to `r.t.reg.arrayArg(keys)`. |
| **C6** | `observe_ctx.go` | `SQLAction` identifies the outer DML verb of a `WITH` query regardless of outer parentheses. | `SQLAction("((WITH cte AS (SELECT 1) SELECT * FROM cte))")` started scanning at `toks[1:]` (which began with `(`), keeping `depth >= 1` and returning `"with"` instead of `"select"`. | Scan from `toks[idx+1:]` where `idx` is the actual position of `WITH`. |
| **C7** | `sql_classify.go` | `hasRowLock` detects PostgreSQL row-locking clauses without false positives on scalar expressions. | `SELECT substring(name FROM 1 FOR share) FROM items` (valid read-only SQL where `share` is an unreserved column name) was misclassified as `EffectRowLock` and rejected on `Direct` / `WithinReadOnly`. | Track subquery vs expression parenthesis contexts in `hasRowLock` so `FOR UPDATE`/`SHARE` inside CTEs and subqueries still registers `EffectRowLock` while `substring(... FOR share)` does not. |
| **C8** | `sqlcheck/policy_coverage.go` | `inferAccess` infers RLS policies without false positives on column names or PostgreSQL multi-word casts. | (1) `INSERT INTO items (id, conflict, update) VALUES ($1, $2, $3)` falsely matched `pos("conflict")` and `pos("update")`, demanding `SELECT` and `UPDATE` RLS policies. (2) `UPDATE items SET price = $1::double precision` falsely treated `precision` as a column read, and `::timestamp with time zone` triggered `case "with"` (`declare Access for complex SQL`). | Require top-level `ON CONFLICT` / `DO UPDATE` in `inferAccess`, allow `time[stamp] with time zone` in the `with` check, and skip multi-word cast types (`double precision`, `character varying`, `bit varying`, `time[stamp] with[out] time zone`) in `readsColumn`. |
| **C9** | `plan/read_proof.go` | `readOrderDeterminesValue` returns `true` only for types whose PostgreSQL `=` determines a unique observable representation. | `timetz` (in `resultComparable` — `'12:00+00' = '13:00+01'` compare equal yet carry distinct time-zone offsets) and `citext` (`'a' = 'A'`) were not excluded from `readOrderDeterminesValue`. | Added `"citext"` and `"timetz"` to the exclusion list in `readOrderDeterminesValue`. |
| **C10** | `sql_type_family.go` (Documented Boundary) | Input integer families widen losslessly and result integer families prevent scan overflow. | Because PostgreSQL has no unsigned or 1-byte integer catalog type: (a) `uint16` (`[0, 65535]`) as input admits `smallint` (`max 32767`); `uint32` admits `smallint`/`integer`; `uint64` admits `bigint` (`max 2^63-1`); (b) `int8`/`uint8`/`uint16`/`uint32`/`uint64` as result admit wider signed PG integers, and `float32` admits `double precision`. | **Precondition (intentional PG compatibility boundary)**: Signed Go integers `int16`/`int32`/`int64` satisfy strict lossless input widening (`int16 ⊆ {int2,int4,int8}`, `int32 ⊆ {int4,int8}`, `int64 ⊆ {int8}`) and strict overflow-free result scanning (`int16 ← {int2}`, `int32 ← {int2,int4}`, `int64 ← {int2,int4,int8}`). Unsigned and `int8`/`float32` bindings rely on application value-range checks (`0 <= x <= MaxInt16/32/64`, `-128 <= x <= 127`) because PostgreSQL lacks native `int1` and unsigned integer types. |
| **C11** | `sqlcheck/login_role.go` (Documented Scope Boundary) | `CheckLoginRole` audits direct privilege hygiene on a login role. | `CheckLoginRole` checks `pg_class` relations (`r,p,v,m,f`) and `pg_attribute` columns, plus object ownership and schema `CREATE`, but does not check direct `USAGE` on sequences (`relkind = 'S'`) or direct `EXECUTE` on user routines (`pg_proc`), nor PG 16+ `pg_auth_members.set_option = true` on `MemberOf`. | Documented as explicit audit scope; pair `CheckLoginRole` with `ReadCatalog` / `CheckGrantManifest` for sequence and function grants and `CheckReadiness` for runtime role switch verification. |

# Security Policy

## Reporting a Vulnerability

Report SQL injection in `DefineSQL*` or `plan`, session guard bypasses, sensitive
value leakage in `LogConfig` redaction, and other security findings privately.
Send the following details to the maintainers. [Report a vulnerability](https://github.com/0xJean/tabula/security/advisories/new)

- A clear description of the issue and affected package(s).
- Minimal reproduction steps or a failing Go test.
- Any suggested remediation if known.

## Registered statements

`DenyLegacySQL` rejects SQL text and raw transaction entry on a runner carrying the registry's credential. A statement must originate from a registered shape and match the driver method and receiving session. Public observation metadata and SQL snapshots grant no execution authority. Configure PostgreSQL privileges and row policies for the same role. [Registered execution](docs/AUTHORIZATION.md#registered-execution)

Explicit joined reads apply each occurrence's declared scope and live-row policy. A column-scoped right operand of a left join receives its scope predicate in `ON`. Each `ByRLS` source contributes its physical relation to the role's ENABLE/FORCE checks. An unscoped form of a column-scoped query requires an explicit declaration and an unscoped session.

## Security Design Guarantees

Tables declared with `DefinePlanSource` contribute only the privileges of their typed plans. Select narrow projections and bind the relevant read and mutation shapes to each PostgreSQL role. A mapped field retains its table registration and its occurrence in the query. Registry defaults select column types at declaration and grant no execution rights. [Physical sources and minimum grants](docs/AUTHORIZATION.md#physical-sources-for-typed-plans)

- Registered physical row locks require writable transactions. Advisory locks require explicit transactions. Direct rejects both lock effects and function calls declared writable. Read declarations require a reviewed function body and a matching catalog contract. The executing role, server transaction mode and session guards apply to the call. [Role verification](docs/AUTHORIZATION.md#check-a-role-at-startup)

- **Identifiers never come from untrusted input**: table, column, and sort identifiers are
  validated at definition time (`Define` / `DefineSQL*` / `plan.Define*`). Dynamic
  values always bind via numbered PostgreSQL placeholders (`$1..$n`). Named-parameter SQL
  rewriting and declaration validation are lexically checked and fuzzed (`FuzzRewriteNamedSQL`,
  `FuzzDefineSQL`), and all deterministic variants are registered for PostgreSQL
  `PREPARE`/`EXPLAIN` verification.
- A typed row plan selects an immutable registered statement for an authorized session. It checks optional predicates, page bounds, cursor provenance, write permissions and binding identities before execution. [Registered reads and mutations](docs/COOKBOOK.md#registered-single-table-reads-and-writes)
- Role workload verification matches registered statements to their owning descriptor
  and query. Missing registrations and unreviewed skips fail the inventory check.
  [Authorization guide](docs/AUTHORIZATION.md)
- **Session provenance and capability limits**: registries configured with `SessionKey` or
  `RequireSealed` + `Registry.Seal(key)` reject foreign, copied, wrapped or unsealed sessions
  with `ErrForeignSession` before I/O. `RegistryConfig.Deny` enforces `DenyDelete`,
  `DenyUpsert`, `DenyUnscopedWrites` and `DenyCopy` across derived writes and `CopyFrom`.
- Explicit table write modes check each bound operation before driver I/O, including empty batches and pgx COPY. Hand-written SQL on a restricted Rows handle returns `ErrOperationDenied`. Configure the corresponding PostgreSQL role to enforce access across every session handle. [Table write modes](docs/AUTHORIZATION.md#table-write-modes)
- **Role-bound runners and no default raw `Tx()` escape**: `stdsql.Runner` and
  `pgxdriver.Runner` bind the configured PostgreSQL roles and timeout policy at construction, validate
  declared `ManagedVars` and auto-guard them, reject nested runner calls (`ErrNested`), close
  handles on callback return (`ErrSessionClosed`), and require explicit `ExposeTx: true` for
  `WithinRaw` / `RawSession.Tx()`. `sqlcheck.CheckLoginRole` and `tabula check-login-role`
  audit login-role hygiene (`LOGIN NOINHERIT`, memberships, direct grants, ownership, `CREATE`).
- In a read-write shared transaction, opt-in `UnscopedReadRole` selects a dedicated reader role before unscoped queries. Its PostgreSQL privileges and RLS policies enforce access inside queries and functions. Provision this role with read grants and reviewed function privileges. The handle accepts reads through `Scan` and `Each` and rejects derived writes, `Exec`, `Returning` and pgx COPY. [Reader role setup](docs/AUTHORIZATION.md#using-a-reader-role-in-a-shared-transaction)
- For application-owned UTF-8 SQL, both runners can check statement boundaries before driver I/O with `SingleStatement`. Use positional bind values. The guard accepts one data command with an optional trailing semicolon and rejects ambiguous ordinary-string quote escapes. Use explicit PostgreSQL escape strings or bind the value. `Statements` also checks the outer command, data-modifying CTEs on read methods, and the outer `RETURNING` clause when required. Method policies reject unsupported CTE syntax such as recursive `SEARCH` and `CYCLE` clauses. The database role, RLS and function privileges govern what an accepted query can do. Native pgx runners with these options reject query rewriters in bind arguments. Driver hooks and explicit access to the raw transaction are trusted application code.
- Both runners set `transaction_read_only` in their setup query when a transaction requests read-only access. PostgreSQL takes the first snapshot before any callback and enforces read-only mode for the lifetime of that transaction. The guarded session rejects `SET TRANSACTION` and changes to `transaction_read_only` or `default_transaction_read_only`. A `set_config` call requires a literal unprotected key. Direct calls through `RawSession.Tx()` bypass client-side SQL guards and return native driver errors. Applications supply trusted SQL and the runner owns commit and rollback. [PostgreSQL transaction modes](https://www.postgresql.org/docs/17/sql-set-transaction.html)
- **Sensitive data is never logged by default**: `LogConfig.Values` defaults to
  `ValuesNever`. Columns tagged `db:"...,secret"` and statements registered with
  `tabula.Secret()` are redacted as `"[redacted]"` even when `ValuesAllowed` is enabled.
- Database errors can echo input values. By default, both drivers and descriptor registries export the class and SQLSTATE to tracers and statement logs. Enabling `RawErrorDiagnostics` permits a tracer to record driver text. OpenTelemetry then includes it in exception events and span status descriptions. SQLSTATE 22P02 and 22003 can quote the offending argument even with `ValuesNever` or a log sanitizer. Metrics record the class. An application that supplies log text through `Sanitize` owns the content of that field. [Telemetry fields](docs/LOGGING.md)
- Enable `RequireCallbackContext` to bind session calls to the current runner callback and its derived contexts. Registries can independently require a signed session. Explicit raw driver access is trusted application code.
- **Client-side SQL guards are defense-in-depth, not a standalone security boundary**: `GuardNoSessionEscape`, `NewSessionGuard`, `GuardReadOnly`, `GuardReadOnlyTransaction`, and `SingleStatement` reduce blast radius and block known session-escape idioms before I/O, but PostgreSQL executes arbitrary SQL inside database functions, `SECURITY DEFINER` routines, views, rules, triggers, and extensions. The authoritative security boundary in production is PostgreSQL's own privilege and RLS layer—`LOGIN NOINHERIT`, minimal grants, revoking `EXECUTE` on built-in dynamic-SQL functions (`pg_catalog.query_to_xml`, `query_to_xmlschema`, `query_to_xml_and_xmlschema`, `cursor_to_xml`, `cursor_to_xmlschema`, and any `dblink*` functions) from `PUBLIC` (audited by `sqlcheck.CheckLoginRole` / `tabula check-login-role`), read-only database roles for `Direct`, `ENABLE` + `FORCE ROW LEVEL SECURITY`—paired with `DenyLegacySQL: true` and `SQLAuthority`.
- `tabula.GuardNoSessionEscape` blocks role and session-authorization changes, `standard_conforming_strings` and `backslash_quote` changes, ambiguous `\'` escapes in ordinary string literals, `E'...'` newline-continued escape strings, `RESET ALL`, `DISCARD ALL`, transaction-ending commands (`COMMIT`, `END`, `ABORT`, non-savepoint `ROLLBACK`, `PREPARE TRANSACTION`), calls to `set_config` and built-in dynamic-SQL / XML-dump / `dblink` functions (`query_to_xml*`, `cursor_to_xml*`, `table_to_xml*`, `schema_to_xml*`, `database_to_xml*`, `dblink*`), DDL (`CREATE`, `ALTER`, `DROP`, `GRANT`, `REVOKE`, `TRUNCATE`, `LOAD`), `CALL`, `EXECUTE`, and `UPDATE [ONLY] [[db.]pg_catalog.]pg_settings`. It rejects Unicode-escaped identifiers and handles PostgreSQL numeric literals (including trailing decimals such as `1.` and PostgreSQL 16+ underscores/bases) as whole tokens. `tabula.GuardReadOnly` applies the same session checks to a single `SELECT` or `WITH` statement. Both Direct adapters enforce `default_transaction_read_only=on`, reject raw query rewriters, execute every Direct read inside an explicit `BEGIN READ ONLY` transaction, and run `RESET ALL` before returning connections to the pool (closing connections that fail to reset). Use a read-only database role for Direct pools.

- The built-in session guard and any configured `NewSessionGuard` with an active restriction reject anonymous `DO` blocks, including after a statement separator. PostgreSQL executes the body as procedural code, so the guard rejects the whole command. Ordinary upserts can use `ON CONFLICT … DO NOTHING` and `DO UPDATE`. [PostgreSQL DO](https://www.postgresql.org/docs/17/sql-do.html)
- The built-in session guard and any configured `NewSessionGuard` with an active restriction reject `UPDATE pg_settings` (optionally `ONLY` and `pg_catalog`-qualified, including inside a CTE), because PostgreSQL treats an update to an existing row as `SET` on that parameter, subject to the database role’s privileges. Reading `pg_settings` stays allowed unless `ForbidVariableReads` is set. [PostgreSQL pg_settings](https://www.postgresql.org/docs/17/view-pg-settings.html)
- `SessionGuardConfig.ForbidVariableReads` (requires `VariablePrefixes`) also rejects reading the protected namespaces: `current_setting` with a protected or non-literal key, `SHOW` of a protected name or `SHOW ALL`, and access to the `pg_settings` view. A query may use `AS pg_settings` as a result label. Ambiguous uses of the catalog name are rejected. A literal setting name outside the protected prefixes, such as `current_setting('TimeZone')`, remains readable.
- `NewSessionGuard` can protect application-owned GUC prefixes and restrict role, session authorization and `set_config` changes in adapter SQL. Prefixes such as `session.` and `local.` match the qualified parameter name with or without a `SET LOCAL` or `SET SESSION` modifier. Run guarded SQL with PostgreSQL’s standard-conforming strings enabled. The database role remains the enforcement boundary for functions and other indirect operations.
- Disposable fixture logins have random in-memory passwords. PostgreSQL receives a salted SCRAM verifier. The lease is a dedicated maintenance session. Keep credentials out of test output, use trusted member roles, and scope database CONNECT grants to each test database. [Process login roles](docs/AUTHORIZATION.md#process-login-roles)
- Fixture login labels are visible in the PostgreSQL catalog. Choose a public identifier for the label. Automatic clone cleanup checks the catalog ownership mark, the original maintenance lease and connections from every role. Reserve the maintenance database and ownership comments for trusted administrators. [Leased clones](docs/DESIGN-v0.3.9.md)
- Grant manifests audit direct ACLs. Run trial revocations and RLS behavior probes on isolated test databases. Sequences and external function effects can outlive a transaction rollback. [Authorization verification model](docs/AUTHORIZATION.md)

Joined keyset and DISTINCT ON declarations record their result-key premises in
the statement snapshot. Run the upgraded readiness and statement verifier before
admitting these plans, and after key or collation changes. Deferrable primary keys,
unprotected inherited scans and nondeterministic ordering cannot establish a
cursor boundary. [Result key verification](docs/AUTHORIZATION.md#result-key-verification)

### Registered write policy exceptions

The optional `AllowAuthorizedWriteCTE` and `AllowAuthorizedWriteRoutine` method-policy flags apply only to opaque registered calls. Each checks the original issuer, receiving session and method, then the compiled write effects. They do not authorize SQL text or an edited SQL view. Write CTEs require every physical DML command in the write allowlist; routine calls retain their exact signature and EXECUTE requirement. Database role privileges, session-escape guards, read-only transactions and Direct restrictions still apply.
